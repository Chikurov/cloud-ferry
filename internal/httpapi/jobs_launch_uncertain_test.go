package httpapi

import (
	"errors"
	"net/http"
	"testing"

	"cloudferry/internal/store"
)

// CF-01/33: when sync/copy may have reached the engine but the answer was lost,
// a retry with the same key must not answer 200 and must not start a second
// transfer. The attempt stays blocked until Resume confirms the stop.
func TestCreateJobUncertainLaunchIsConflict(t *testing.T) {
	server, st, engine := newTestServer(t)
	accountID := createTestAccount(t, server)
	engine.setError("sync/copy", errors.New("read tcp: connection reset by peer"))
	engine.setError("job/stopgroup", errors.New("rclone is down"))
	body := map[string]any{
		"accountId": accountID, "sourcePath": "Фото", "destPath": testDownload("/downloads/uncertain"), "mode": "copy",
	}

	status, header, first := postCreateJob(t, server.Client(), server.URL, body, idempotencyHeader("uncertain-key-1"))
	if status != http.StatusBadGateway {
		t.Fatalf("first status = %d, want 502, body = %v", status, first)
	}
	if header.Get("Idempotent-Replay") != "" {
		t.Fatalf("uncertain launch was marked as a replay: %q", header.Get("Idempotent-Replay"))
	}
	jobs := st.Jobs()
	if len(jobs) != 1 || !jobs[0].LaunchUncertain || jobs[0].IdempotencyKey == "" {
		t.Fatalf("jobs = %+v, want one uncertain attempt with its key", jobs)
	}
	jobID := jobs[0].ID

	status, header, second := postCreateJob(t, server.Client(), server.URL, body, idempotencyHeader("uncertain-key-1"))
	if status != http.StatusConflict {
		t.Fatalf("retry status = %d, want 409, body = %v", status, second)
	}
	if header.Get("Idempotent-Replay") != "" {
		t.Fatalf("retry answered as a replay: %q", header.Get("Idempotent-Replay"))
	}
	if calls := engine.count("sync/copy"); calls != 1 {
		t.Fatalf("sync/copy calls = %d, want 1 while the launch is uncertain", calls)
	}

	// Resume is the confirmed way to resolve the unconfirmed attempt: prove
	// that the rclone instance that received the launch is gone.
	fakeSetLaunchExecute(t, st, jobID, "old-engine")
	engine.setResponse("job/list", map[string]any{"executeId": "new-engine"})
	engine.setError("job/stopgroup", nil)
	engine.setError("sync/copy", nil)
	resp, resumed := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/"+jobID+"/resume", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume status = %d, body = %v", resp.StatusCode, resumed)
	}
	if resumed["status"] != store.StatusRunning {
		t.Fatalf("resumed status = %v, want running", resumed["status"])
	}
	stored, _ := st.Job(jobID)
	if stored.LaunchUncertain {
		t.Fatal("resume did not clear the launch uncertainty")
	}
	if calls := engine.count("sync/copy"); calls != 2 {
		t.Fatalf("sync/copy calls = %d, want one new attempt", calls)
	}
}

func fakeSetLaunchExecute(t *testing.T, st *store.Store, jobID, executeID string) {
	t.Helper()
	if err := st.UpdateJob(jobID, func(job *store.Job) bool {
		job.LaunchExecuteID = executeID
		return true
	}); err != nil {
		t.Fatalf("set launch execute id: %v", err)
	}
}
