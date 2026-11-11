package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"
)

type syncJobResponse struct {
	JobID     string `json:"job_id"`
	SourceID  string `json:"source_id"`
	State     string `json:"state"`
	Phase     string `json:"phase"`
	Fetched   int    `json:"fetched"`
	Total     int    `json:"total"`
	Detail    string `json:"detail"`
	StartedAt string `json:"started_at"`
	UpdatedAt string `json:"updated_at"`
}

// pollJob GETs the job endpoint until the deadline is reached or the job
// leaves running. Fails the test on a non-2xx or an expired deadline.
func pollJob(t *testing.T, client *http.Client, base, jobID string, timeout time.Duration) syncJobResponse {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(base + "/api/library/jobs/" + jobID)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET job %q status = %d, body=%s", jobID, resp.StatusCode, body)
		}
		var job syncJobResponse
		if err := json.Unmarshal(body, &job); err != nil {
			t.Fatalf("decode job %q: %v (body=%s)", jobID, err, body)
		}
		if job.State != "running" {
			return job
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("job %q still running after %s", jobID, timeout)
	return syncJobResponse{}
}

func TestBackgroundSyncCompletesAndListsNewTitles(t *testing.T) {
	s := startStack(t)
	client := httpClient(t)
	base := "http://" + s.Web.HTTPAddr

	mock := newMockJellyfin(t, "jf-bg-sync-1", "BG Sync Server", "10.10.7")
	mock.SetItems(movieItem("jf-bg-1", "Blade Runner", "1982"), seriesItem("jf-bg-2", "Severance", "2022"))

	resp := postJSON(t, client, base+"/api/setup", map[string]string{
		"username": "admin",
		"password": "testpass1234",
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/setup status = %d, want 201", resp.StatusCode)
	}

	resp = postJSON(t, client, base+"/api/source/connect", map[string]any{
		"connector_id": "jellyfin",
		"endpoint":     mock.URL,
		"credentials":  map[string]string{"username": "admin", "password": "correct horse"},
	})
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("connect status = %d, want 201, body=%s", resp.StatusCode, body)
	}
	var connectResp map[string]any
	if err := json.Unmarshal(body, &connectResp); err != nil {
		t.Fatal(err)
	}
	src, _ := connectResp["source"].(map[string]any)
	sourceID, _ := src["source_id"].(string)

	// Start a background sync (wait=false): 202 with a running job.
	resp = postJSON(t, client, base+"/api/library/source/"+sourceID+"/sync", map[string]any{
		"credentials": map[string]string{"username": "admin", "password": "correct horse"},
		"wait":        false,
	})
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("background sync status = %d, want 202, body=%s", resp.StatusCode, body)
	}
	var job syncJobResponse
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}
	if job.JobID == "" || job.State != "running" {
		t.Fatalf("background job = %+v, want running with job_id", job)
	}

	// Job reaches a terminal state; the new snapshot is published.
	job = pollJob(t, client, base, job.JobID, 10*time.Second)
	if job.State != "succeeded" {
		t.Fatalf("job state = %q, want succeeded, detail=%q", job.State, job.Detail)
	}
	if job.Phase != "done" {
		t.Fatalf("job phase = %q, want done", job.Phase)
	}
	if job.Fetched != 2 || job.Total != 2 {
		t.Fatalf("job progress = %d/%d, want 2/2", job.Fetched, job.Total)
	}

	resp = getWithSession(t, base+"/api/library", sessionCookieValue(t, client, base))
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var list struct {
		Titles []struct {
			Name string `json:"name"`
		} `json:"titles"`
		SyncStates []struct {
			LastOutcome string `json:"last_outcome"`
			TitleCount  int    `json:"title_count"`
		} `json:"sync_states"`
		TotalCount int `json:"total_count"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if list.TotalCount != 2 {
		t.Fatalf("library TotalCount = %d, want 2, body=%s", list.TotalCount, body)
	}
	if len(list.SyncStates) != 1 || list.SyncStates[0].LastOutcome != "success" || list.SyncStates[0].TitleCount != 2 {
		t.Fatalf("sync states = %+v, want outcome success with 2 titles", list.SyncStates)
	}
}

func TestBackgroundSyncCancelKeepsPriorSnapshot(t *testing.T) {
	s := startStack(t)
	client := httpClient(t)
	base := "http://" + s.Web.HTTPAddr

	// First sync (blocking) to establish a prior snapshot with one title.
	mock := newMockJellyfin(t, "jf-bg-cancel-1", "Cancel Server", "10.10.7")
	mock.SetItems(movieItem("jf-old", "Prior Title", "1980"))

	resp := postJSON(t, client, base+"/api/setup", map[string]string{
		"username": "admin",
		"password": "testpass1234",
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/setup status = %d, want 201", resp.StatusCode)
	}

	resp = postJSON(t, client, base+"/api/source/connect", map[string]any{
		"connector_id": "jellyfin",
		"endpoint":     mock.URL,
		"credentials":  map[string]string{"username": "admin", "password": "correct horse"},
	})
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("connect status = %d, want 201, body=%s", resp.StatusCode, body)
	}
	var connectResp map[string]any
	if err := json.Unmarshal(body, &connectResp); err != nil {
		t.Fatal(err)
	}
	src, _ := connectResp["source"].(map[string]any)
	sourceID, _ := src["source_id"].(string)

	resp = postJSON(t, client, base+"/api/library/source/"+sourceID+"/sync", map[string]any{
		"credentials": map[string]string{"username": "admin", "password": "correct horse"},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("blocking sync status = %d, want 200", resp.StatusCode)
	}

	// Gate the next sync's upstream response so it sits in flight; add the new
	// title whose snapshot must NOT land if we cancel.
	gate := make(chan struct{})
	mock.hangItems = gate
	mock.SetItems(movieItem("jf-new", "New Title", "2026"), movieItem("jf-old", "Prior Title", "1980"))

	resp = postJSON(t, client, base+"/api/library/source/"+sourceID+"/sync", map[string]any{
		"credentials": map[string]string{"username": "admin", "password": "correct horse"},
		"wait":        false,
	})
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("background sync status = %d, want 202, body=%s", resp.StatusCode, body)
	}
	var job syncJobResponse
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}
	if job.JobID == "" {
		t.Fatal("background sync returned no job_id")
	}

	// Wait until the fetch is observably in progress, then cancel.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jobResp := getWithSession(t, base+"/api/library/jobs/"+job.JobID, sessionCookieValue(t, client, base))
		jobBody, _ := io.ReadAll(jobResp.Body)
		_ = jobResp.Body.Close()
		var j syncJobResponse
		if err := json.Unmarshal(jobBody, &j); err == nil && j.Phase == "fetching" {
			job = j
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if job.Phase != "fetching" {
		t.Fatalf("job never reached fetching phase, last=%+v", job)
	}

	resp = postJSON(t, client, base+"/api/library/jobs/"+job.JobID+"/cancel", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200", resp.StatusCode)
	}

	job = pollJob(t, client, base, job.JobID, 10*time.Second)
	if job.State != "cancelled" {
		t.Fatalf("job state = %q, want cancelled (detail=%q)", job.State, job.Detail)
	}
	if job.Detail == "" {
		t.Fatal("cancelled job detail must disclose the kept snapshot")
	}

	// The prior snapshot is intact: exactly the prior title, never the new one.
	resp = getWithSession(t, base+"/api/library", sessionCookieValue(t, client, base))
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var list struct {
		Titles []struct {
			Name string `json:"name"`
		} `json:"titles"`
		SyncStates []struct {
			LastOutcome string `json:"last_outcome"`
		} `json:"sync_states"`
		TotalCount int `json:"total_count"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if list.TotalCount != 1 {
		t.Fatalf("library TotalCount = %d, want 1 (prior snapshot kept), body=%s", list.TotalCount, body)
	}
	for _, title := range list.Titles {
		if title.Name == "New Title" {
			t.Fatalf("cancelled sync published the new snapshot: %+v", list)
		}
	}
}
