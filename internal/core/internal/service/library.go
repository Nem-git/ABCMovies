package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	libraryv1 "github.com/Nem-git/ABCMovies/gen/go/abcmovies/library/v1"
	"github.com/Nem-git/ABCMovies/internal/core/internal/connector/source/jellyfin"
	"github.com/Nem-git/ABCMovies/internal/core/internal/store"
)

// maxListLimit caps page sizes on browse/search.
const maxListLimit = 200

// maxSyncDetailLength bounds safe sync-detail strings stored and displayed.
const maxSyncDetailLength = 256

// LibraryService implements libraryv1.LibraryServiceServer.
type LibraryService struct {
	libraryv1.UnimplementedLibraryServiceServer

	store      *store.Store
	fetcher    libraryFetcher
	authorizer playbackAuthorizer
	session    *SessionState

	// jobs tracks cancel functions for in-flight sync jobs, keyed by job id.
	// Registered before the runner goroutine starts; removed when it ends.
	jobsMu sync.Mutex
	jobs   map[string]context.CancelFunc
}

// libraryFetcher is the dependency used to pull a library snapshot from a
// source during sync. Tests inject a fake; production uses the Jellyfin
// connector (NewLibraryService wires it).
type libraryFetcher interface {
	// FetchLibrary pulls the source's library titles. onProgress, if non-nil,
	// receives (fetched, total) after each page; total is -1 until the first
	// page reports it (item count from the upstream TotalRecordCount).
	FetchLibrary(ctx context.Context, endpoint string, creds jellyfin.Credentials, onProgress func(fetched, total int32)) (*jellyfin.LibrarySnapshot, *jellyfin.Error)
}

// NewLibraryService returns a LibraryService backed by the store and the
// Jellyfin connector. sv is the shared in-memory session state (core wires
// one instance for all services).
func NewLibraryService(s *store.Store, sv *SessionState) *LibraryService {
	return NewLibraryServiceWithFetcher(s, jellyfin.NewClient(), sv)
}

// NewLibraryServiceWithFetcher returns a LibraryService with a chosen library
// fetcher. Tests use it to substitute a fake. sv is the shared in-memory
// session state.
func NewLibraryServiceWithFetcher(s *store.Store, fetcher libraryFetcher, sv *SessionState) *LibraryService {
	return &LibraryService{
		store:      s,
		fetcher:    fetcher,
		authorizer: jellyfin.NewClient(),
		session:    sv,
		jobs:       map[string]context.CancelFunc{},
	}
}

// registerJob parks the job's cancel function; unregisterJob removes it when
// the runner goroutine finishes. cancelJob reports whether the job was found
// in the registry (always true for a running job in this process).
func (l *LibraryService) registerJob(jobID string, cancel context.CancelFunc) {
	l.jobsMu.Lock()
	l.jobs[jobID] = cancel
	l.jobsMu.Unlock()
}

func (l *LibraryService) unregisterJob(jobID string) {
	l.jobsMu.Lock()
	delete(l.jobs, jobID)
	l.jobsMu.Unlock()
}

func (l *LibraryService) cancelJob(jobID string) bool {
	l.jobsMu.Lock()
	cancel, ok := l.jobs[jobID]
	l.jobsMu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

const cancelledSyncDetail = "the sync was cancelled before the snapshot was written; the prior library was kept"

// resolveSyncPreflight validates the request and returns everything the
// runner needs: actor, source, and resolved credentials. Any failure here
// produces no job.
func (l *LibraryService) resolveSyncPreflight(ctx context.Context, req *libraryv1.SyncSourceRequest) (string, *store.Source, jellyfin.Credentials, error) {
	actor := strings.TrimSpace(req.GetActorUserId())
	if actor == "" {
		return "", nil, jellyfin.Credentials{}, status.Errorf(codes.InvalidArgument, "actor_user_id is required")
	}
	sourceID := strings.TrimSpace(req.GetSourceId())
	if sourceID == "" {
		return "", nil, jellyfin.Credentials{}, status.Errorf(codes.InvalidArgument, "source_id is required")
	}
	src, err := l.store.GetSource(ctx, sourceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil, jellyfin.Credentials{}, status.Errorf(codes.NotFound, "source not found")
		}
		return "", nil, jellyfin.Credentials{}, status.Errorf(codes.Internal, "read source: %v", err)
	}
	if strings.TrimSpace(src.ConnectorID) == "" {
		return "", nil, jellyfin.Credentials{}, status.Errorf(codes.InvalidArgument, "source has no connector")
	}
	if src.Status == store.SourceStatusDisconnected {
		return "", nil, jellyfin.Credentials{}, status.Errorf(codes.FailedPrecondition, "source disconnected — reconnect it to sync")
	}

	// Credentials: supplied in the request (then cached in memory for the
	// session), or omitted to reuse this session's cache. Nothing is
	// persisted; if neither is available the call fails with
	// FailedPrecondition.
	creds, err := l.resolveCredsFromOneof(actor, req.GetPassword(), req.GetApiKey())
	if err != nil {
		return "", nil, jellyfin.Credentials{}, err
	}
	return actor, src, creds, nil
}

type syncResult struct {
	resp *libraryv1.SyncSourceResponse
	err  error
}

// startSyncJob records the running job and launches the detached runner,
// returning the job. The runner outlives the calling RPC: a client that
// goes away mid-sync does not stop the sync (same semantics as A for the
// blocking path). One running sync per source; a second attempt is refused.
func (l *LibraryService) startSyncJob(actor string, src *store.Source, creds jellyfin.Credentials) (*store.Job, <-chan syncResult, error) {
	job, err := l.store.CreateJobUnlessRunning(context.Background(), store.JobKindSync, actor, src.SourceID)
	if err != nil {
		if errors.Is(err, store.ErrSyncInFlight) {
			return nil, nil, status.Errorf(codes.FailedPrecondition, "a sync is already running for this source — wait for it to finish or cancel it")
		}
		return nil, nil, status.Errorf(codes.Internal, "record sync job: %v", err)
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	l.registerJob(job.JobID, cancel)
	done := make(chan syncResult, 1)
	go l.runSyncJob(jobCtx, cancel, job, src, creds, done)
	return job, done, nil
}

// runSyncJob performs the fetch and snapshot write. It reports progress via
// the jobs table; cancellation is observed between fetch pages (the connector
// honors context cancellation) and before the snapshot write. Once the
// storing phase begins, the write is allowed to complete.
func (l *LibraryService) runSyncJob(jobCtx context.Context, cancel context.CancelFunc, job *store.Job, src *store.Source, creds jellyfin.Credentials, done chan<- syncResult) {
	// A panic in the runner must not wedge a blocking SyncSource caller or
	// strand the job in `running`; convert it to a recorded failure.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("sync runner panic", "job_id", job.JobID, "panic", r)
			_ = l.store.CompleteJob(context.Background(), job.JobID, store.JobStateFailed, "the sync crashed before it could finish")
			select {
			case done <- syncResult{err: status.Errorf(codes.Internal, "the sync crashed before it could finish")}:
			default:
			}
		}
	}()
	defer cancel()
	defer l.unregisterJob(job.JobID)
	sourceID := job.SourceID

	if err := l.store.UpdateJobProgress(context.Background(), job.JobID, store.JobPhaseConnecting, 0, -1); err != nil {
		slog.Debug("update job progress", "job_id", job.JobID, "phase", "connecting", "err", err)
	}
	onProgress := func(fetched, total int32) {
		if err := l.store.UpdateJobProgress(jobCtx, job.JobID, store.JobPhaseFetching, fetched, total); err != nil {
			slog.Debug("update job progress", "job_id", job.JobID, "phase", "fetching", "err", err)
		}
	}

	now := time.Now().UTC()
	snapshot, fetchErr := l.fetcher.FetchLibrary(jobCtx, src.Endpoint, creds, onProgress)
	if fetchErr != nil {
		// A cancelled fetch surfaces as a transport error ("unreachable"), not
		// as context.Canceled — detect the cancellation from the context, not
		// the error. The prior snapshot is retained in this path.
		if errors.Is(jobCtx.Err(), context.Canceled) {
			l.finishCancelledSync(job, sourceID)
			done <- syncResult{err: status.Errorf(codes.FailedPrecondition, cancelledSyncDetail)}
			return
		}
		detail := safeSyncDetail(fetchErr.Message)
		bg := context.Background()
		if _, e := l.store.ReplaceSourceSnapshot(bg, sourceID, store.LibraryOutcomeFailed, &now, detail, nil); e != nil {
			slog.Error("record failed snapshot", "source_id", sourceID, "err", e)
		}
		if e := l.store.CompleteJob(bg, job.JobID, store.JobStateFailed, detail); e != nil {
			slog.Error("complete sync job (failed)", "source_id", sourceID, "job_id", job.JobID, "err", e)
		}
		done <- syncResult{err: mapVerifyError(fetchErr)}
		return
	}

	// Auth/fetch succeeded: cache the credentials for this session.
	if snapshot == nil {
		// A fetcher that returns no snapshot and no error is a contract bug;
		// record a failure instead of panicking.
		slog.Error("fetch returned no snapshot", "job_id", job.JobID)
		bg := context.Background()
		if _, e := l.store.ReplaceSourceSnapshot(bg, sourceID, store.LibraryOutcomeFailed, &now, "the sync could not read the library", nil); e != nil {
			slog.Error("record failed snapshot", "source_id", sourceID, "err", e)
		}
		if e := l.store.CompleteJob(bg, job.JobID, store.JobStateFailed, "the sync could not read the library"); e != nil {
			slog.Error("complete sync job (failed)", "source_id", sourceID, "job_id", job.JobID, "err", e)
		}
		done <- syncResult{err: status.Errorf(codes.Internal, "the sync could not read the library")}
		return
	}
	l.session.creds.Put(job.UserID, creds)

	// A cancel that arrived during the fetch window (before the first page or
	// between pages) leaves no snapshot write: keep the prior one.
	if errors.Is(jobCtx.Err(), context.Canceled) {
		l.finishCancelledSync(job, sourceID)
		done <- syncResult{err: status.Errorf(codes.FailedPrecondition, cancelledSyncDetail)}
		return
	}

	fetched := int32(len(snapshot.Items) + snapshot.Skipped)
	if err := l.store.UpdateJobProgress(context.Background(), job.JobID, store.JobPhaseStoring, fetched, fetched); err != nil {
		slog.Debug("update job progress", "job_id", job.JobID, "phase", "storing", "err", err)
	}

	items := make([]store.LibraryTitleInput, 0, len(snapshot.Items))
	for _, item := range snapshot.Items {
		items = append(items, store.LibraryTitleInput{
			ExternalID: item.ExternalID,
			Name:       item.Name,
			Kind:       titleKindFromString(item.Kind),
			Year:       item.Year,
			Overview:   item.Overview,
		})
	}

	outcome := store.LibraryOutcomeSuccess
	detail := ""
	if snapshot.Skipped > 0 {
		outcome = store.LibraryOutcomePartial
		detail = safeSyncDetail(fmt.Sprintf("skipped %d titles because of unusable upstream data; partial results shown", snapshot.Skipped))
	}
	// The detached context: once storing starts it is not cancellable.
	bg := context.Background()
	syncState, err := l.store.ReplaceSourceSnapshot(bg, sourceID, outcome, &now, detail, items)
	if err != nil {
		slog.Error("apply snapshot", "source_id", sourceID, "err", err)
		if e := l.store.CompleteJob(bg, job.JobID, store.JobStateFailed, "saving the synced snapshot failed"); e != nil {
			slog.Error("complete sync job (failed)", "source_id", sourceID, "job_id", job.JobID, "err", e)
		}
		done <- syncResult{err: status.Errorf(codes.Internal, "apply snapshot: %v", err)}
		return
	}
	// The job is complete by this point; the snapshot's in_flight was computed
	// before the job closed, so report it as false in the response.
	jobState := store.JobStateSucceeded
	if outcome == store.LibraryOutcomePartial {
		jobState = store.JobStatePartial
	}
	if e := l.store.CompleteJob(bg, job.JobID, jobState, detail); e != nil {
		slog.Error("complete sync job", "source_id", sourceID, "job_id", job.JobID, "err", e)
	}
	syncState.InFlight = false
	done <- syncResult{resp: &libraryv1.SyncSourceResponse{
		SourceId: sourceID,
		Outcome:  syncOutcomeToProto(outcome),
		State:    syncStateToProto(syncState),
	}}
}

// finishCancelledSync records the cancellation outcome: no snapshot is
// written, the prior one stays authoritative, freshness says failed with the
// cancel detail, and the job is recorded cancelled.
func (l *LibraryService) finishCancelledSync(job *store.Job, sourceID string) {
	bg := context.Background()
	now := time.Now().UTC()
	detail := cancelledSyncDetail
	if _, e := l.store.ReplaceSourceSnapshot(bg, sourceID, store.LibraryOutcomeFailed, &now, detail, nil); e != nil {
		slog.Error("record cancelled snapshot", "source_id", sourceID, "err", e)
	}
	if e := l.store.CompleteJob(bg, job.JobID, store.JobStateCancelled, detail); e != nil {
		slog.Error("complete sync job (cancelled)", "source_id", sourceID, "job_id", job.JobID, "err", e)
	}
}

// SyncSource refreshes a source's library snapshot using transient credentials.
// It starts the job and blocks until it finishes; use StartSync for a
// background job plus GetSyncJob/CancelSyncJob to poll and stop it.
func (l *LibraryService) SyncSource(ctx context.Context, req *libraryv1.SyncSourceRequest) (*libraryv1.SyncSourceResponse, error) {
	actor, src, creds, err := l.resolveSyncPreflight(ctx, req)
	if err != nil {
		return nil, err
	}
	_, done, err := l.startSyncJob(actor, src, creds)
	if err != nil {
		return nil, err
	}
	res := <-done
	return res.resp, res.err
}

// StartSync starts the sync as a background job and returns immediately.
func (l *LibraryService) StartSync(ctx context.Context, req *libraryv1.SyncSourceRequest) (*libraryv1.StartSyncResponse, error) {
	actor, src, creds, err := l.resolveSyncPreflight(ctx, req)
	if err != nil {
		return nil, err
	}
	job, _, err := l.startSyncJob(actor, src, creds)
	if err != nil {
		return nil, err
	}
	return &libraryv1.StartSyncResponse{Job: syncJobToProto(job)}, nil
}

// GetSyncJob reports the status of a sync job owned by the actor.
func (l *LibraryService) GetSyncJob(ctx context.Context, req *libraryv1.GetSyncJobRequest) (*libraryv1.GetSyncJobResponse, error) {
	actor := strings.TrimSpace(req.GetActorUserId())
	if actor == "" {
		return nil, status.Errorf(codes.InvalidArgument, "actor_user_id is required")
	}
	jobID := strings.TrimSpace(req.GetJobId())
	if jobID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "job_id is required")
	}
	job, err := l.store.GetJob(ctx, jobID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "job not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read job: %v", err)
	}
	if job.UserID != actor {
		return nil, status.Errorf(codes.NotFound, "job not found")
	}
	return &libraryv1.GetSyncJobResponse{Job: syncJobToProto(job)}, nil
}

// CancelSyncJob cancels a running sync job before the snapshot is written.
// The prior snapshot is retained; the job is recorded as cancelled. Fails
// with FailedPrecondition if the job is not running.
func (l *LibraryService) CancelSyncJob(ctx context.Context, req *libraryv1.CancelSyncJobRequest) (*libraryv1.CancelSyncJobResponse, error) {
	actor := strings.TrimSpace(req.GetActorUserId())
	if actor == "" {
		return nil, status.Errorf(codes.InvalidArgument, "actor_user_id is required")
	}
	jobID := strings.TrimSpace(req.GetJobId())
	if jobID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "job_id is required")
	}
	job, err := l.store.GetJob(ctx, jobID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "job not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read job: %v", err)
	}
	if job.UserID != actor {
		return nil, status.Errorf(codes.NotFound, "job not found")
	}
	if job.State != store.JobStateRunning {
		return nil, status.Errorf(codes.FailedPrecondition, "the sync is not running; it is already %s", syncJobStateString(job.State))
	}
	if !l.cancelJob(jobID) {
		// The job was running a moment ago but has no handle: re-read to give
		// an honest answer (it finished between the check and the cancel).
		latest, err := l.store.GetJob(ctx, jobID)
		if err == nil && latest.State != store.JobStateRunning {
			return nil, status.Errorf(codes.FailedPrecondition, "the sync is not running; it is already %s", syncJobStateString(latest.State))
		}
		return nil, status.Errorf(codes.Internal, "cancel sync job: no handle registered")
	}
	return &libraryv1.CancelSyncJobResponse{Job: syncJobToProto(job)}, nil
}

// ListTitles returns titles from the reachable library (browse).
func (l *LibraryService) ListTitles(ctx context.Context, req *libraryv1.ListTitlesRequest) (*libraryv1.ListTitlesResponse, error) {
	if err := actorRequired(req.GetActorUserId()); err != nil {
		return nil, err
	}
	result, err := l.store.ListTitles(ctx, clampListLimit(req.GetLimit()), clampOffset(req.GetOffset()))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list titles: %v", err)
	}
	return &libraryv1.ListTitlesResponse{
		Titles:     titlesToProto(result.Titles),
		SyncStates: syncStatesToProto(result.SyncStates),
		TotalCount: result.TotalCount,
	}, nil
}

// SearchTitles returns titles matching a query across the reachable library.
func (l *LibraryService) SearchTitles(ctx context.Context, req *libraryv1.SearchTitlesRequest) (*libraryv1.SearchTitlesResponse, error) {
	if err := actorRequired(req.GetActorUserId()); err != nil {
		return nil, err
	}
	result, err := l.store.SearchTitles(ctx, strings.TrimSpace(req.GetQuery()), clampListLimit(req.GetLimit()), clampOffset(req.GetOffset()))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "search titles: %v", err)
	}
	return &libraryv1.SearchTitlesResponse{
		Titles:     titlesToProto(result.Titles),
		SyncStates: syncStatesToProto(result.SyncStates),
		TotalCount: result.TotalCount,
	}, nil
}

// GetTitle returns one title with detail and availability.
func (l *LibraryService) GetTitle(ctx context.Context, req *libraryv1.GetTitleRequest) (*libraryv1.GetTitleResponse, error) {
	if err := actorRequired(req.GetActorUserId()); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(req.GetTitleId())
	if id == "" {
		return nil, status.Errorf(codes.InvalidArgument, "title_id is required")
	}
	src, err := l.store.GetTitle(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "title not found")
		}
		return nil, status.Errorf(codes.Internal, "get title: %v", err)
	}
	return &libraryv1.GetTitleResponse{Title: titleToProto(src)}, nil
}

func actorRequired(actor string) error {
	if strings.TrimSpace(actor) == "" {
		return status.Errorf(codes.InvalidArgument, "actor_user_id is required")
	}
	return nil
}

func clampListLimit(limit int32) int32 {
	switch {
	case limit <= 0:
		return 50
	case limit > maxListLimit:
		return maxListLimit
	default:
		return limit
	}
}

func clampOffset(offset int32) int32 {
	if offset < 0 {
		return 0
	}
	return offset
}

func titleKindFromString(kind string) int32 {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "movie":
		return store.LibraryTitleKindMovie
	case "series":
		return store.LibraryTitleKindSeries
	default:
		return store.LibraryTitleKindOther
	}
}

func syncOutcomeToProto(outcome int32) libraryv1.SyncOutcome {
	switch outcome {
	case store.LibraryOutcomeSuccess:
		return libraryv1.SyncOutcome_SYNC_OUTCOME_SUCCESS
	case store.LibraryOutcomePartial:
		return libraryv1.SyncOutcome_SYNC_OUTCOME_PARTIAL
	case store.LibraryOutcomeFailed:
		return libraryv1.SyncOutcome_SYNC_OUTCOME_FAILED
	case store.LibraryOutcomeInterrupted:
		return libraryv1.SyncOutcome_SYNC_OUTCOME_INTERRUPTED
	default:
		return libraryv1.SyncOutcome_SYNC_OUTCOME_UNSPECIFIED
	}
}

func titleKindToProto(kind int32) libraryv1.TitleKind {
	switch kind {
	case store.LibraryTitleKindMovie:
		return libraryv1.TitleKind_TITLE_KIND_MOVIE
	case store.LibraryTitleKindSeries:
		return libraryv1.TitleKind_TITLE_KIND_SERIES
	case store.LibraryTitleKindOther:
		return libraryv1.TitleKind_TITLE_KIND_OTHER
	default:
		return libraryv1.TitleKind_TITLE_KIND_UNSPECIFIED
	}
}

func availabilityToProto(availability int32) libraryv1.AvailabilityState {
	switch availability {
	case store.LibraryAvailabilityAvailable:
		return libraryv1.AvailabilityState_AVAILABILITY_STATE_AVAILABLE
	case store.LibraryAvailabilityUnavailable:
		return libraryv1.AvailabilityState_AVAILABILITY_STATE_UNAVAILABLE
	default:
		return libraryv1.AvailabilityState_AVAILABILITY_STATE_UNSPECIFIED
	}
}

func syncStateToProto(src *store.LibrarySyncState) *libraryv1.SourceSyncState {
	if src == nil {
		return &libraryv1.SourceSyncState{}
	}
	out := &libraryv1.SourceSyncState{
		SourceId:          src.SourceID,
		SourceDisplayName: src.SourceDisplayName,
		LastOutcome:       syncOutcomeToProto(src.LastOutcome),
		Detail:            src.Detail,
		TitleCount:        src.TitleCount,
		InFlight:          src.InFlight,
	}
	if src.LastSyncedAt != nil {
		out.LastSyncedAt = timestamppb.New(*src.LastSyncedAt)
	}
	return out
}

func syncJobStateToProto(s int32) libraryv1.SyncJobState {
	switch s {
	case store.JobStateRunning:
		return libraryv1.SyncJobState_SYNC_JOB_STATE_RUNNING
	case store.JobStateSucceeded:
		return libraryv1.SyncJobState_SYNC_JOB_STATE_SUCCEEDED
	case store.JobStatePartial:
		return libraryv1.SyncJobState_SYNC_JOB_STATE_PARTIAL
	case store.JobStateFailed:
		return libraryv1.SyncJobState_SYNC_JOB_STATE_FAILED
	case store.JobStateInterrupted:
		return libraryv1.SyncJobState_SYNC_JOB_STATE_INTERRUPTED
	case store.JobStateCancelled:
		return libraryv1.SyncJobState_SYNC_JOB_STATE_CANCELLED
	default:
		return libraryv1.SyncJobState_SYNC_JOB_STATE_UNSPECIFIED
	}
}

func syncJobPhaseToProto(p int32) libraryv1.SyncJobPhase {
	switch p {
	case store.JobPhaseConnecting:
		return libraryv1.SyncJobPhase_SYNC_JOB_PHASE_CONNECTING
	case store.JobPhaseFetching:
		return libraryv1.SyncJobPhase_SYNC_JOB_PHASE_FETCHING
	case store.JobPhaseStoring:
		return libraryv1.SyncJobPhase_SYNC_JOB_PHASE_STORING
	case store.JobPhaseDone:
		return libraryv1.SyncJobPhase_SYNC_JOB_PHASE_DONE
	default:
		return libraryv1.SyncJobPhase_SYNC_JOB_PHASE_UNSPECIFIED
	}
}

func syncJobStateString(s int32) string {
	switch s {
	case store.JobStateRunning:
		return "running"
	case store.JobStateSucceeded:
		return "succeeded"
	case store.JobStatePartial:
		return "partial"
	case store.JobStateFailed:
		return "failed"
	case store.JobStateInterrupted:
		return "interrupted"
	case store.JobStateCancelled:
		return "cancelled"
	default:
		return "unknown"
	}
}

func syncJobToProto(j *store.Job) *libraryv1.SyncJob {
	out := &libraryv1.SyncJob{
		JobId:     j.JobID,
		SourceId:  j.SourceID,
		State:     syncJobStateToProto(j.State),
		Phase:     syncJobPhaseToProto(j.Phase),
		Fetched:   j.Fetched,
		Total:     j.Total,
		Detail:    j.Detail,
		StartedAt: timestamppb.New(j.StartedAt),
		UpdatedAt: timestamppb.New(j.UpdatedAt),
	}
	return out
}

func syncStatesToProto(srcs []*store.LibrarySyncState) []*libraryv1.SourceSyncState {
	out := make([]*libraryv1.SourceSyncState, 0, len(srcs))
	for _, src := range srcs {
		out = append(out, syncStateToProto(src))
	}
	return out
}

func titleToProto(src *store.LibraryTitle) *libraryv1.Title {
	if src == nil {
		return &libraryv1.Title{}
	}
	kind := titleKindToProto(src.Kind)
	availability := availabilityToProto(src.Availability)
	return &libraryv1.Title{
		TitleId:            src.TitleID,
		SourceId:           src.SourceID,
		SourceDisplayName:  src.SourceDisplayName,
		ExternalId:         src.ExternalID,
		Name:               src.Name,
		Kind:               kind,
		Year:               src.Year,
		Overview:           src.Overview,
		Availability:       availability,
		AvailabilityDetail: src.AvailabilityDetail,
	}
}

func titlesToProto(srcs []*store.LibraryTitle) []*libraryv1.Title {
	out := make([]*libraryv1.Title, 0, len(srcs))
	for _, src := range srcs {
		out = append(out, titleToProto(src))
	}
	return out
}

func safeSyncDetail(message string) string {
	msg := strings.TrimSpace(message)
	if len(msg) > maxSyncDetailLength {
		msg = msg[:maxSyncDetailLength]
	}
	return msg
}
