package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Job kinds. Only sync exists today; downloads (Later) would add one.
const JobKindSync = "sync"

// Job states. Proto-free integers; the core maps these to SyncJobState in
// Build 1 (jobs are exposed over gRPC as of ticket B). `succeeded`,
// `partial`, and `failed` mirror LibraryOutcome*; `cancelled` is recorded
// when the user stops the job before the snapshot is written; `interrupted`
// means the instance restarted mid-job.
const (
	JobStateRunning     int32 = 1
	JobStateSucceeded   int32 = 2
	JobStatePartial     int32 = 3
	JobStateFailed      int32 = 4
	JobStateInterrupted int32 = 5
	JobStateCancelled   int32 = 6
)

// Job phases. Matches SyncJobPhase in the contract.
const (
	JobPhaseUnspecified int32 = 0
	JobPhaseConnecting  int32 = 1
	JobPhaseFetching    int32 = 2
	JobPhaseStoring     int32 = 3
	JobPhaseDone        int32 = 4
)

const jobDetailMaxLength = 256

// Job is a unit of long-running work. It never holds credentials or linked
// access secrets; Detail is user-facing copy and must be safe/actionable.
// In-flight state is durable so the store can tell, at the next startup,
// whether a job died with the previous process. Total is -1 while the
// expected item count is unknown (e.g. before the first fetch page returns).
type Job struct {
	JobID     string
	Kind      string
	UserID    string
	SourceID  string
	State     int32
	Phase     int32
	Fetched   int32 // items seen so far, including skipped
	Total     int32 // expected items; -1 while unknown
	StartedAt time.Time
	UpdatedAt time.Time
	Detail    string
}

// ErrSyncInFlight is returned by CreateJobUnlessRunning when another job of
// the kind is already running for the source.
var ErrSyncInFlight = fmt.Errorf("another sync job is already running for this source")

func newJobID() (string, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	return "job_" + hex.EncodeToString(id), nil
}

// CreateJob records a new job in state running (phase connecting). The caller
// must complete it via CompleteJob; otherwise the job is swept to interrupted
// at the next startup. Failure to create a job means the caller should not
// start the work — an untracked long-running operation is worse than a
// rejected one.
func (s *Store) CreateJob(ctx context.Context, kind, userID, sourceID string) (*Job, error) {
	return s.createJob(ctx, kind, userID, sourceID, nil)
}

// CreateJobUnlessRunning is CreateJob with a per-source exclusion guard: a
// second job of the same kind for the same source is rejected with
// ErrSyncInFlight. The check and the insert happen in one transaction.
func (s *Store) CreateJobUnlessRunning(ctx context.Context, kind, userID, sourceID string) (*Job, error) {
	return s.createJob(ctx, kind, userID, sourceID, func(tx *sql.Tx) error {
		var running int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM jobs WHERE kind = ? AND source_id = ? AND state = ?`,
			strings.TrimSpace(kind), strings.TrimSpace(sourceID), JobStateRunning).Scan(&running); err != nil {
			return fmt.Errorf("check running jobs: %w", err)
		}
		if running > 0 {
			return ErrSyncInFlight
		}
		return nil
	})
}

func (s *Store) createJob(ctx context.Context, kind, userID, sourceID string, guard func(tx *sql.Tx) error) (*Job, error) {
	kind = strings.TrimSpace(kind)
	userID = strings.TrimSpace(userID)
	sourceID = strings.TrimSpace(sourceID)
	if kind == "" || userID == "" || sourceID == "" {
		return nil, fmt.Errorf("kind, user_id and source_id are required")
	}
	if kind != JobKindSync {
		return nil, fmt.Errorf("unsupported job kind %q", kind)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("insert job: begin: %w", err)
	}
	if guard != nil {
		if err := guard(tx); err != nil {
			_ = tx.Rollback()
			if err == ErrSyncInFlight {
				return nil, err
			}
			return nil, fmt.Errorf("insert job: %w", err)
		}
	}
	now := time.Now().UTC()
	for attempts := 0; attempts < 3; attempts++ {
		id, err := newJobID()
		if err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("insert job: generate id: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO jobs (job_id, kind, user_id, source_id, state, phase, fetched, total, started_at, updated_at, detail)
			 VALUES (?, ?, ?, ?, ?, ?, 0, -1, ?, ?, '')`,
			id, kind, userID, sourceID, JobStateRunning, JobPhaseConnecting, now, now)
		if err == nil {
			if err := tx.Commit(); err != nil {
				return nil, fmt.Errorf("insert job: commit: %w", err)
			}
			return &Job{JobID: id, Kind: kind, UserID: userID, SourceID: sourceID, State: JobStateRunning, Phase: JobPhaseConnecting, Fetched: 0, Total: -1, StartedAt: now, UpdatedAt: now}, nil
		}
		if !isUniqueConstraint(err) {
			_ = tx.Rollback()
			return nil, fmt.Errorf("insert job: %w", err)
		}
	}
	_ = tx.Rollback()
	return nil, fmt.Errorf("insert job: exhausted id retries")
}

// CompleteJob records the terminal state of a job and moves it to phase done.
// detail is trimmed and hard-truncated (it is user-facing copy; callers pass
// already-safe strings).
func (s *Store) CompleteJob(ctx context.Context, jobID string, state int32, detail string) error {
	switch state {
	case JobStateSucceeded, JobStatePartial, JobStateFailed, JobStateInterrupted, JobStateCancelled:
	default:
		return fmt.Errorf("invalid terminal job state %d", state)
	}
	detail = strings.TrimSpace(detail)
	if len(detail) > jobDetailMaxLength {
		detail = detail[:jobDetailMaxLength]
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET state = ?, phase = ?, updated_at = ?, detail = ? WHERE job_id = ?`,
		state, JobPhaseDone, time.Now().UTC(), detail, jobID)
	if err != nil {
		return fmt.Errorf("complete job: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetJob returns a job by id, or ErrNotFound.
func (s *Store) GetJob(ctx context.Context, jobID string) (*Job, error) {
	j := &Job{}
	var err error
	if err = s.db.QueryRowContext(ctx,
		`SELECT job_id, kind, user_id, source_id, state, phase, fetched, total, started_at, updated_at, detail
		   FROM jobs WHERE job_id = ?`, strings.TrimSpace(jobID)).
		Scan(&j.JobID, &j.Kind, &j.UserID, &j.SourceID, &j.State, &j.Phase, &j.Fetched, &j.Total, &j.StartedAt, &j.UpdatedAt, &j.Detail); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get job: %w", err)
	}
	return j, nil
}

// UpdateJobProgress records an in-flight phase/count. It does nothing for
// jobs that already reached a terminal state (a late progress update from a
// racing fetch must not resurrect or muddle a finished job).
func (s *Store) UpdateJobProgress(ctx context.Context, jobID string, phase, fetched, total int32) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET phase = ?, fetched = ?, total = ?, updated_at = ? WHERE job_id = ? AND state = ?`,
		phase, fetched, total, time.Now().UTC(), jobID, JobStateRunning)
	if err != nil {
		return fmt.Errorf("update job progress: %w", err)
	}
	return nil
}

// LatestSyncJob returns the most recent sync job for a source, or ErrNotFound
// if none exists. Used by tests and the status surface for ticket B.
func (s *Store) LatestSyncJob(ctx context.Context, sourceID string) (*Job, error) {
	j := &Job{}
	var err error
	if err = s.db.QueryRowContext(ctx,
		`SELECT job_id, kind, user_id, source_id, state, phase, fetched, total, started_at, updated_at, detail
		   FROM jobs
		  WHERE kind = ? AND source_id = ?
		  ORDER BY started_at DESC, job_id DESC
		  LIMIT 1`, JobKindSync, strings.TrimSpace(sourceID)).
		Scan(&j.JobID, &j.Kind, &j.UserID, &j.SourceID, &j.State, &j.Phase, &j.Fetched, &j.Total, &j.StartedAt, &j.UpdatedAt, &j.Detail); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("latest sync job: %w", err)
	}
	return j, nil
}

// ensureJobsColumns adds columns to the jobs table that were introduced
// after it was created. Idempotent: PRAGMA table_info tells us what exists,
// only missing columns are added. (No migrate-on-upgrade in Build 1, so this
// is the whole migration story for existing databases.)
func ensureJobsColumns(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(jobs)`)
	if err != nil {
		return fmt.Errorf("inspect jobs table: %w", err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("inspect jobs column: %w", err)
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect jobs table: %w", err)
	}
	_ = rows.Close()
	add := []struct{ name, ddl string }{
		{"phase", `ALTER TABLE jobs ADD COLUMN phase INTEGER NOT NULL DEFAULT 0`},
		{"fetched", `ALTER TABLE jobs ADD COLUMN fetched INTEGER NOT NULL DEFAULT 0`},
		{"total", `ALTER TABLE jobs ADD COLUMN total INTEGER NOT NULL DEFAULT -1`},
	}
	for _, c := range add {
		if have[c.name] {
			continue
		}
		if _, err := db.ExecContext(ctx, c.ddl); err != nil {
			return fmt.Errorf("migrate jobs column %q: %w", c.name, err)
		}
	}
	return nil
}

// interruptOrphanedDetail is the safe, actionable copy recorded on jobs swept
// at startup. The prior library snapshot is retained in every interruption
// path (ADR 0004), so the disclose note is always true in Build 1.
const interruptOrphanedDetail = "the instance restarted before this job finished; the prior library snapshot was kept"

// InterruptOrphanedJobs sweeps jobs left in state running to interrupted.
// Jobs run in-process, so every running job at startup is an orphan by
// definition, for any kind of job. In the same transaction it moves each
// affected source's sync state to outcome interrupted — a sync that never
// finished must not leave a fresh "up to date" freshness signal (title
// count and last_synced_at are preserved). Sources whose jobs were orphaned
// keep their titles; nothing is deleted.
//
// Best-effort, like the expired-session cleanup in Open: the instance still
// starts if the sweep fails.
func (s *Store) InterruptOrphanedJobs(ctx context.Context, detail string) (int64, error) {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		detail = interruptOrphanedDetail
	}
	if len(detail) > jobDetailMaxLength {
		detail = detail[:jobDetailMaxLength]
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("interrupt orphaned jobs: begin: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT job_id, kind, user_id, source_id FROM jobs WHERE state = ?`, JobStateRunning)
	if err != nil {
		_ = tx.Rollback()
		return 0, fmt.Errorf("interrupt orphaned jobs: read: %w", err)
	}
	orphans := []*Job{}
	for rows.Next() {
		j := &Job{}
		if err := rows.Scan(&j.JobID, &j.Kind, &j.UserID, &j.SourceID); err != nil {
			_ = rows.Close()
			_ = tx.Rollback()
			return 0, fmt.Errorf("interrupt orphaned jobs: scan: %w", err)
		}
		orphans = append(orphans, j)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		_ = tx.Rollback()
		return 0, fmt.Errorf("interrupt orphaned jobs: rows: %w", err)
	}
	if len(orphans) == 0 {
		return 0, tx.Commit()
	}
	now := time.Now().UTC()
	for _, j := range orphans {
		if _, err := tx.ExecContext(ctx,
			`UPDATE jobs SET state = ?, updated_at = ?, detail = ? WHERE job_id = ?`,
			JobStateInterrupted, now, detail, j.JobID); err != nil {
			_ = tx.Rollback()
			return 0, fmt.Errorf("interrupt orphaned jobs: mark %q: %w", j.JobID, err)
		}
		if j.Kind != JobKindSync {
			continue
		}
		// Upsert keeps title_count and last_synced_at on conflict; a never-synced
		// source gets an honest interrupted marker with 0 titles.
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO source_library_sync_states (source_id, last_outcome, last_synced_at, detail, title_count)
			     SELECT source_id, ?, NULL, ?, 0 FROM sources WHERE source_id = ?
			       ON CONFLICT(source_id) DO UPDATE SET last_outcome = excluded.last_outcome, detail = excluded.detail`,
			LibraryOutcomeInterrupted, detail, j.SourceID); err != nil {
			_ = tx.Rollback()
			return 0, fmt.Errorf("interrupt orphaned jobs: mark sync state for %q: %w", j.SourceID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("interrupt orphaned jobs: commit: %w", err)
	}
	return int64(len(orphans)), nil
}
