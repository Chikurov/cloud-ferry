package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cloudferry/internal/jobs"
	"cloudferry/internal/store"
)

// POST /api/jobs must carry the preflight size into the stored job: the
// manager uses it to cap the transfer, so dropping the field on the HTTP
// boundary would silently reserve a whole disk for a small download.
func TestCreateJobPersistsExpectedBytes(t *testing.T) {
	server, st, _ := newTestServer(t)
	accountID := createTestAccount(t, server)

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs", map[string]any{
		"accountId": accountID, "destPath": testDownload("/downloads/expected-bytes"),
		"expectedBytes": 12345,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", resp.StatusCode, body)
	}
	if body["expectedBytes"] != float64(12345) {
		t.Fatalf("answer expectedBytes = %v, want 12345", body["expectedBytes"])
	}
	jobs := st.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
	if jobs[0].ExpectedBytes != 12345 {
		t.Fatalf("stored expectedBytes = %d, want 12345", jobs[0].ExpectedBytes)
	}
}

func TestCreateJobRejectsNegativeExpectedBytes(t *testing.T) {
	server, st, engine := newTestServer(t)
	accountID := createTestAccount(t, server)

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs", map[string]any{
		"accountId": accountID, "destPath": testDownload("/downloads/negative-bytes"),
		"expectedBytes": -1,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %v, want 400", resp.StatusCode, body)
	}
	if jobs := st.Jobs(); len(jobs) != 0 {
		t.Fatalf("a negative size created %d jobs", len(jobs))
	}
	if got := engine.count("sync/copy"); got != 0 {
		t.Fatalf("sync/copy calls = %d, want 0", got)
	}
}

// A partial transfer is resumable, while stopping and verifying attempts still
// own the destination and must answer 409 without launching anything.
func TestResumePartialAllowedButStoppingAndVerifyingConflict(t *testing.T) {
	t.Run("partial", func(t *testing.T) {
		server, st, engine := newTestServer(t)
		accountID := createTestAccount(t, server)
		addStatusTestJob(t, st, store.Job{
			ID: "partial", AccountID: accountID, Source: "cf_x:", Dest: testDownload("/downloads/resume-partial"),
			Mode: "copy", Status: store.StatusPartial, Group: "g-partial", CreatedAt: time.Now().UTC(),
		})

		resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/partial/resume", map[string]any{})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, body = %v, want 200", resp.StatusCode, body)
		}
		if body["status"] != store.StatusRunning {
			t.Fatalf("status = %v, want running", body["status"])
		}
		if got := engine.count("sync/copy"); got != 1 {
			t.Fatalf("sync/copy calls = %d, want 1", got)
		}
	})

	for _, status := range []string{store.StatusStopping, store.StatusVerifying} {
		t.Run(status, func(t *testing.T) {
			server, st, engine := newTestServer(t)
			accountID := createTestAccount(t, server)
			addStatusTestJob(t, st, store.Job{
				ID: status, AccountID: accountID, Source: "cf_x:", Dest: testDownload("/downloads/resume-" + status),
				Mode: "copy", Status: status, Group: "g-" + status, CreatedAt: time.Now().UTC(),
			})

			resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/"+status+"/resume", map[string]any{})
			if resp.StatusCode != http.StatusConflict {
				t.Fatalf("status = %d, body = %v, want 409", resp.StatusCode, body)
			}
			stored, _ := st.Job(status)
			if stored.Status != status {
				t.Fatalf("stored status = %q, want %q", stored.Status, status)
			}
			if got := engine.count("sync/copy"); got != 0 {
				t.Fatalf("sync/copy calls = %d, want 0", got)
			}
		})
	}
}

// A stopping or verifying attempt may still have an engine job or an unfinished
// destination check, so its account cannot be removed yet.
func TestDeleteAccountBlocksStoppingAndVerifying(t *testing.T) {
	for _, status := range []string{store.StatusStopping, store.StatusVerifying} {
		t.Run(status, func(t *testing.T) {
			server, st, engine := newTestServer(t)
			accountID := createTestAccount(t, server)
			addStatusTestJob(t, st, store.Job{
				ID: status, AccountID: accountID, Source: "cf_x:", Dest: testDownload("/downloads/delete-" + status),
				Mode: "copy", Status: status, Group: "g-" + status, CreatedAt: time.Now().UTC(),
			})

			resp, body := doJSON(t, server.Client(), http.MethodDelete, server.URL+"/api/accounts/"+accountID, nil)
			if resp.StatusCode != http.StatusConflict {
				t.Fatalf("status = %d, body = %v, want 409", resp.StatusCode, body)
			}
			if _, ok := st.Account(accountID); !ok {
				t.Fatal("the account was deleted while the job was active")
			}
			if got := engine.count("config/delete"); got != 0 {
				t.Fatalf("config/delete calls = %d, want 0", got)
			}
		})
	}
}

// Stop records the request and answers 200 even while the record is still
// stopping; the background poll settles it once the engine confirms the stop.
func TestStopStoppingJobIsSettledByPoll(t *testing.T) {
	server, st, engine, api, _ := newTestServerWith(t, nil)
	accountID := createTestAccount(t, server)
	_, job := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs", map[string]any{
		"accountId": accountID, "destPath": testDownload("/downloads/stop-then-poll"),
	})
	jobID, _ := job["id"].(string)

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/"+jobID+"/stop", nil)
	if resp.StatusCode != http.StatusOK || body["status"] != store.StatusStopping {
		t.Fatalf("stop status = %d, body = %v, want 200 stopping", resp.StatusCode, body)
	}
	if got := engine.count("job/stopgroup"); got == 0 {
		t.Fatal("the attempt group was not asked to stop")
	}

	// The engine confirms that the attempt is gone. The poll loop writes the
	// terminal canceled status the UI polls for.
	engine.setResponse("job/status", map[string]any{"finished": true, "success": false, "error": "canceled"})
	api.cfg.Jobs.Poll(context.Background())
	stored, _ := st.Job(jobID)
	if stored.Status != store.StatusCanceled {
		t.Fatalf("status after poll = %q, want canceled", stored.Status)
	}
}

// The launch can fail because the destination volume is full or cannot be
// measured. Those are local conditions, not an engine outage: HTTP maps them
// to 507/503 instead of a generic 502.
func TestLaunchDiskErrorsMapToHTTP(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		want    int
		message string
	}{
		{"no space", fmt.Errorf("start: %w", jobs.ErrNoSpace), http.StatusInsufficientStorage, "свободного места"},
		{"disk unknown", fmt.Errorf("start: %w", jobs.ErrDiskUnknown), http.StatusServiceUnavailable, "определить свободное место"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !isLaunchDiskError(tc.err) {
				t.Fatalf("isLaunchDiskError(%v) = false", tc.err)
			}
			rec := httptest.NewRecorder()
			(&Server{}).failLaunchDisk(rec, tc.err)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if !strings.Contains(rec.Body.String(), tc.message) {
				t.Fatalf("body = %s, want it to contain %q", rec.Body.String(), tc.message)
			}
		})
	}
	if isLaunchDiskError(errors.New("rclone is down")) {
		t.Fatal("an engine error is classified as a disk condition")
	}
}

// The browser vocabulary is a contract too: every status the backend can send
// must have a label and an action bucket, otherwise the card falls into
// "unknown state" or offers Resume where the server answers 409.
func TestWebJobStatusVocabularyCoversNewContracts(t *testing.T) {
	app, err := fs.ReadFile(webAssets, "web/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	i18n, err := fs.ReadFile(webAssets, "web/i18n.js")
	if err != nil {
		t.Fatalf("read i18n.js: %v", err)
	}
	for _, want := range []string{
		"stopping: ['Останавливаем…'",
		"partial: ['Завершено с пропусками'",
		"const ACTIVE_STATUSES = ['running', 'stopping', 'verifying', 'queued'];",
		"const PAUSED_STATUSES = ['failed', 'interrupted', 'canceled', 'partial'];",
		"expectedBytes: launchExpectedBytes()",
	} {
		if !strings.Contains(string(app), want) {
			t.Fatalf("app.js does not contain %q", want)
		}
	}
	for _, want := range []string{
		"'Останавливаем…': 'Stopping…'",
		"'Завершено с пропусками': 'Completed with skips'",
	} {
		if !strings.Contains(string(i18n), want) {
			t.Fatalf("i18n.js does not contain %q", want)
		}
	}
}

func addStatusTestJob(t *testing.T, st *store.Store, job store.Job) {
	t.Helper()
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add job %q: %v", job.ID, err)
	}
}
