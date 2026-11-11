package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	libraryv1 "github.com/Nem-git/ABCMovies/gen/go/abcmovies/library/v1"
	"github.com/Nem-git/ABCMovies/internal/core/internal/connector/source/jellyfin"
	"github.com/Nem-git/ABCMovies/internal/core/internal/store"
)

// blockingFetcher blocks FetchLibrary until either release is closed or the
// context is cancelled, so tests can control timing and cancellation.
type blockingFetcher struct {
	mu      sync.Mutex
	started bool
	release chan struct{}
	snap    *jellyfin.LibrarySnapshot

	progress []progressUpdate
}

func newBlockingFetcher() *blockingFetcher { return &blockingFetcher{release: make(chan struct{})} }

func (f *blockingFetcher) FetchLibrary(ctx context.Context, _ string, _ jellyfin.Credentials, onProgress func(fetched, total int32)) (*jellyfin.LibrarySnapshot, *jellyfin.Error) {
	f.mu.Lock()
	f.started = true
	f.mu.Unlock()
	if onProgress != nil {
		for _, p := range f.progress {
			onProgress(p.fetched, p.total)
		}
	}
	select {
	case <-ctx.Done():
		return nil, &jellyfin.Error{Message: "the server could not be reached"}
	case <-f.release:
		return f.snap, nil
	}
}

func (f *blockingFetcher) wasStarted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.started
}

func waitForJobTerminal(t *testing.T, svc *LibraryService, actor, jobID string) *libraryv1.SyncJob {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := svc.GetSyncJob(ctx, &libraryv1.GetSyncJobRequest{ActorUserId: actor, JobId: jobID})
		if err != nil {
			t.Fatalf("GetSyncJob: %v", err)
		}
		if resp.GetJob().GetState() != libraryv1.SyncJobState_SYNC_JOB_STATE_RUNNING {
			return resp.GetJob()
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job did not reach a terminal state in 3s")
	return nil
}

func TestStartSyncReturnsImmediatelyAndCompletes(t *testing.T) {
	svc, st := newTestLibraryService(t)
	req := mustConnectForSync(t, st)
	src := mustCreateSourceByID(t, st, req.GetSourceId())

	fetcher := newBlockingFetcher()
	fetcher.snap = &jellyfin.LibrarySnapshot{Items: []jellyfin.LibraryItem{
		{ExternalID: "jf-1", Name: "Blade Runner", Kind: "movie", Year: 1982},
		{ExternalID: "jf-2", Name: "Severance", Kind: "series"},
	}}
	fetcher.progress = []progressUpdate{{fetched: 2, total: 2}}
	svc.fetcher = fetcher

	ctx := context.Background()
	started, err := svc.StartSync(ctx, &libraryv1.SyncSourceRequest{
		ActorUserId: "usr_admin",
		SourceId:    src.SourceID,
		Credentials: &libraryv1.SyncSourceRequest_Password{Password: &libraryv1.PasswordCredentials{Username: "admin", Password: "correct horse"}},
	})
	if err != nil {
		t.Fatalf("StartSync: %v", err)
	}
	if started.GetJob().GetState() != libraryv1.SyncJobState_SYNC_JOB_STATE_RUNNING {
		t.Fatalf("job state = %s, want running", started.GetJob().GetState())
	}
	deadline := time.Now().Add(2 * time.Second)
	for !fetcher.wasStarted() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(fetcher.release)

	job := waitForJobTerminal(t, svc, "usr_admin", started.GetJob().GetJobId())
	if job.GetState() != libraryv1.SyncJobState_SYNC_JOB_STATE_SUCCEEDED {
		t.Fatalf("job state = %s, want succeeded", job.GetState())
	}
	if job.GetPhase() != libraryv1.SyncJobPhase_SYNC_JOB_PHASE_DONE {
		t.Fatalf("job phase = %s, want done", job.GetPhase())
	}
	if job.GetFetched() != 2 || job.GetTotal() != 2 {
		t.Fatalf("job progress = %d/%d, want 2/2", job.GetFetched(), job.GetTotal())
	}
}

func TestStartSyncRejectsConcurrentSync(t *testing.T) {
	svc, st := newTestLibraryService(t)
	req := mustConnectForSync(t, st)
	src := mustCreateSourceByID(t, st, req.GetSourceId())

	fetcher := newBlockingFetcher()
	svc.fetcher = fetcher

	ctx := context.Background()
	a := &libraryv1.SyncSourceRequest{
		ActorUserId: "usr_admin",
		SourceId:    src.SourceID,
		Credentials: &libraryv1.SyncSourceRequest_Password{Password: &libraryv1.PasswordCredentials{Username: "admin", Password: "correct horse"}},
	}
	if _, err := svc.StartSync(ctx, a); err != nil {
		t.Fatalf("first StartSync: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !fetcher.wasStarted() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	_, err := svc.StartSync(ctx, a)
	code := status.Code(err)
	if code != codes.FailedPrecondition {
		t.Fatalf("second StartSync code = %v, want FailedPrecondition (err=%v)", code, err)
	}
	close(fetcher.release)
}

func TestCancelSyncKeepsPriorSnapshot(t *testing.T) {
	svc, st := newTestLibraryService(t)
	req := mustConnectForSync(t, st)
	src := mustCreateSourceByID(t, st, req.GetSourceId())

	// Plant a prior snapshot the cancel must not overwrite.
	now := time.Now().UTC()
	syncedAt := now.Add(-time.Hour)
	if _, err := st.ReplaceSourceSnapshot(context.Background(), src.SourceID, store.LibraryOutcomeSuccess, &syncedAt, "", []store.LibraryTitleInput{
		{ExternalID: "jf-old", Name: "Blade Runner", Kind: store.LibraryTitleKindMovie, Year: 1982},
	}); err != nil {
		t.Fatal(err)
	}

	fetcher := newBlockingFetcher()
	// Two items would arrive if the fetch completed — it never may.
	fetcher.snap = &jellyfin.LibrarySnapshot{Items: []jellyfin.LibraryItem{
		{ExternalID: "jf-new", Name: "New Title", Kind: "movie", Year: 2026},
	}}
	svc.fetcher = fetcher

	ctx := context.Background()
	started, err := svc.StartSync(ctx, &libraryv1.SyncSourceRequest{
		ActorUserId: "usr_admin",
		SourceId:    src.SourceID,
		Credentials: &libraryv1.SyncSourceRequest_Password{Password: &libraryv1.PasswordCredentials{Username: "admin", Password: "correct horse"}},
	})
	if err != nil {
		t.Fatalf("StartSync: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !fetcher.wasStarted() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancelled, err := svc.CancelSyncJob(ctx, &libraryv1.CancelSyncJobRequest{ActorUserId: "usr_admin", JobId: started.GetJob().GetJobId()})
	if err != nil {
		t.Fatalf("CancelSyncJob: %v", err)
	}
	if cancelled.GetJob().GetJobId() != started.GetJob().GetJobId() {
		t.Fatalf("cancel response job = %+v", cancelled.GetJob())
	}

	job := waitForJobTerminal(t, svc, "usr_admin", started.GetJob().GetJobId())
	if job.GetState() != libraryv1.SyncJobState_SYNC_JOB_STATE_CANCELLED {
		t.Fatalf("job state = %s, want cancelled", job.GetState())
	}
	if !strings.Contains(job.GetDetail(), "prior library was kept") {
		t.Fatalf("job detail = %q, want the cancel disclosure", job.GetDetail())
	}
	// The prior snapshot is untouched and still browsable.
	list, err := st.ListTitles(context.Background(), 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if list.TotalCount != 1 || list.Titles[0].ExternalID != "jf-old" {
		t.Fatalf("snapshot after cancel = %+v, want the prior snapshot only", list.Titles)
	}
	if len(list.SyncStates) != 1 || list.SyncStates[0].LastOutcome != store.LibraryOutcomeFailed {
		t.Fatalf("sync state after cancel = %+v, want outcome failed (cancel disclosure)", list.SyncStates)
	}
}

func TestGetSyncJobNotFoundForForeignActor(t *testing.T) {
	svc, st := newTestLibraryService(t)
	req := mustConnectForSync(t, st)
	src := mustCreateSourceByID(t, st, req.GetSourceId())
	ctx := context.Background()
	started, err := svc.StartSync(ctx, &libraryv1.SyncSourceRequest{
		ActorUserId: "usr_admin",
		SourceId:    src.SourceID,
		Credentials: &libraryv1.SyncSourceRequest_Password{Password: &libraryv1.PasswordCredentials{Username: "admin", Password: "correct horse"}},
	})
	if err != nil {
		t.Fatalf("StartSync: %v", err)
	}
	_, err = svc.GetSyncJob(ctx, &libraryv1.GetSyncJobRequest{ActorUserId: "usr_someone_else", JobId: started.GetJob().GetJobId()})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("foreign GetSyncJob code = %v, want NotFound", status.Code(err))
	}
}

func TestCancelSyncJobOnFinishedJobFailsPrecondition(t *testing.T) {
	svc, st := newTestLibraryService(t)
	req := mustConnectForSync(t, st)
	ctx := context.Background()

	job, err := st.CreateJob(ctx, store.JobKindSync, "usr_admin", req.GetSourceId())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteJob(ctx, job.JobID, store.JobStateSucceeded, ""); err != nil {
		t.Fatal(err)
	}
	_, err = svc.CancelSyncJob(ctx, &libraryv1.CancelSyncJobRequest{ActorUserId: "usr_admin", JobId: job.JobID})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("cancel finished job code = %v, want FailedPrecondition (err=%v)", status.Code(err), err)
	}
}

func mustCreateSourceByID(t *testing.T, st *store.Store, sourceID string) *store.Source {
	t.Helper()
	src, err := st.GetSource(context.Background(), sourceID)
	if err != nil {
		t.Fatalf("GetSource: %v", err)
	}
	return src
}

func TestSyncSourceRecordsJobSucceeded(t *testing.T) {
	svc, st := newTestLibraryService(t)
	req := mustConnectForSync(t, st)
	svc.fetcher = fakeFetcher{
		snapshot: &jellyfin.LibrarySnapshot{Items: []jellyfin.LibraryItem{
			{ExternalID: "jf-1", Name: "Blade Runner", Kind: "movie", Year: 1982},
		}},
	}
	ctx := context.Background()
	resp, err := svc.SyncSource(ctx, req)
	if err != nil {
		t.Fatalf("SyncSource: %v", err)
	}
	if resp.GetState().GetInFlight() {
		t.Fatal("response in_flight = true after completed sync")
	}
	job, err := st.LatestSyncJob(ctx, req.GetSourceId())
	if err != nil {
		t.Fatal(err)
	}
	if job.State != store.JobStateSucceeded {
		t.Fatalf("job state = %d, want succeeded", job.State)
	}
	if job.UserID != req.GetActorUserId() {
		t.Fatalf("job user = %q, want %q", job.UserID, req.GetActorUserId())
	}
}

func TestSyncSourceRecordsJobFailed(t *testing.T) {
	svc, st := newTestLibraryService(t)
	req := mustConnectForSync(t, st)
	svc.fetcher = fakeFetcher{err: &jellyfin.Error{Message: "the source rejected the credentials (401)"}}
	ctx := context.Background()
	_, err := svc.SyncSource(ctx, req)
	if err == nil {
		t.Fatal("expected sync to fail")
	}
	job, jerr := st.LatestSyncJob(ctx, req.GetSourceId())
	if jerr != nil {
		t.Fatal(jerr)
	}
	if job.State != store.JobStateFailed {
		t.Fatalf("job state = %d, want failed", job.State)
	}
	if !strings.Contains(job.Detail, "credentials") {
		t.Fatalf("job detail = %q, want the safe fetch-error message", job.Detail)
	}
}
