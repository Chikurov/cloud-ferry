package jobs

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloudferry/internal/rc"
	"cloudferry/internal/store"
)

var errEngineGone = errors.New("dial unix /run/rclone/rclone.sock: connect: connection refused")

// CF-01: sync/copy may be accepted by rclone even though its answer was lost.
// The record must not look like "nothing was launched": the attempt stays
// uncertain, the key stays, and no new writer may enter the destination until
// the attempt group is confirmed stopped.
func TestLostLaunchAnswerBlocksSecondWriterUntilConfirmedStop(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	fake.errors = map[string]error{
		"sync/copy":     errEngineGone,
		"job/stopgroup": errEngineGone,
	}
	fake.responses["job/list"] = map[string]any{"executeId": "old-engine"}
	start := func(key string) (store.Job, bool, error) {
		return manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/x", "copy", key)
	}

	first, replayed, err := start("lost-answer-1")
	if err == nil || replayed {
		t.Fatalf("start: err = %v, replayed = %v, want a failed launch", err, replayed)
	}
	stored, ok := st.Job(first.ID)
	if !ok || stored.Status != store.StatusFailed {
		t.Fatalf("stored = %+v (found %v), want failed", stored, ok)
	}
	if !stored.LaunchUncertain {
		t.Fatal("a launch whose answer was lost must stay uncertain")
	}
	if stored.IdempotencyKey != "lost-answer-1" {
		t.Fatalf("key = %q, want it kept while the launch is uncertain", stored.IdempotencyKey)
	}
	if stored.ErrorDetail == "" || !strings.Contains(stored.ErrorDetail, "connection refused") {
		t.Fatalf("errorDetail = %q, want the technical launch cause", stored.ErrorDetail)
	}
	if strings.Contains(stored.Error, "dial unix") {
		t.Fatalf("job.error exposes raw engine text: %q", stored.Error)
	}

	// The same request, a new request and Resume must all refuse to start a
	// second transfer while the first launch may still be alive.
	if _, _, err := start("lost-answer-1"); !errors.Is(err, ErrLaunchUncertain) {
		t.Fatalf("retry with the same key: err = %v, want ErrLaunchUncertain", err)
	}
	if _, err := manager.Start(context.Background(), account, Source{Path: "фото"}, "/downloads/x", "copy"); !errors.Is(err, ErrLaunchUncertain) {
		t.Fatalf("start in the same dest: err = %v, want ErrLaunchUncertain", err)
	}
	if _, err := manager.Resume(context.Background(), first.ID); !errors.Is(err, ErrLaunchUncertain) {
		t.Fatalf("resume: err = %v, want ErrLaunchUncertain", err)
	}
	if calls := fake.count("sync/copy"); calls != 1 {
		t.Fatalf("sync/copy calls = %d, want 1 while the launch is uncertain", calls)
	}

	// Once the engine confirms the group is stopped, Resume may start exactly
	// one new attempt and the uncertainty is cleared.
	delete(fake.errors, "job/stopgroup")
	delete(fake.errors, "sync/copy")
	fake.responses["job/list"] = map[string]any{"executeId": "new-engine"}
	resumed, err := manager.Resume(context.Background(), first.ID)
	if err != nil {
		t.Fatalf("resume after confirmed stop: %v", err)
	}
	if resumed.Status != store.StatusRunning || resumed.LaunchUncertain {
		t.Fatalf("resumed = %+v, want running without uncertainty", resumed)
	}
	if calls := fake.count("sync/copy"); calls != 2 {
		t.Fatalf("sync/copy calls = %d, want one new attempt", calls)
	}
}

// CF-01/33: an engine that rejects the call and confirms the group is empty
// leaves nothing to replay; a retry with the same key starts a new download.
func TestConfirmedLaunchFailureAllowsRetry(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	fake.errors = map[string]error{"sync/copy": &rc.APIError{Method: "sync/copy", Status: http.StatusInternalServerError, Body: "engine refused the transfer"}}
	start := func() (store.Job, bool, error) {
		return manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/y", "copy", "confirmed-key-1")
	}

	first, replayed, err := start()
	if err == nil || replayed {
		t.Fatalf("first start: err = %v, replayed = %v", err, replayed)
	}
	stored, _ := st.Job(first.ID)
	if stored.Status != store.StatusFailed || stored.LaunchUncertain {
		t.Fatalf("stored = %+v, want a confirmed failure", stored)
	}
	if stored.IdempotencyKey != "" {
		t.Fatalf("a confirmed failed launch kept key %q", stored.IdempotencyKey)
	}
	if fake.count("job/stopgroup") != 1 {
		t.Fatalf("job/stopgroup calls = %d, want the attempt group stopped", fake.count("job/stopgroup"))
	}

	delete(fake.errors, "sync/copy")
	second, replayed, err := start()
	if err != nil || replayed {
		t.Fatalf("retry: err = %v, replayed = %v, want a new attempt", err, replayed)
	}
	if second.ID == first.ID {
		t.Fatal("retry replayed the failed job instead of starting again")
	}
	if calls := fake.count("sync/copy"); calls != 2 {
		t.Fatalf("sync/copy calls = %d, want 2", calls)
	}
}

// CF-33: Recover must stop the attempt group of a queued record, then make it
// retryable. An interrupted record without an engine id is not a replay.
func TestRecoverStopsQueuedAttemptAndAllowsRetry(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	fake.responses["job/list"] = map[string]any{"executeId": "new-engine"}
	if err := st.AddJob(store.Job{
		ID: "stale", AccountID: account.ID, IdempotencyKey: "queued-key-1",
		Source: "cf_a1:/фото", Dest: "/downloads/x", Mode: "copy",
		Status: store.StatusQueued, Group: "migrate/stale", LaunchUncertain: true, LaunchExecuteID: "old-engine",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add job: %v", err)
	}

	if err := manager.Recover(); err != nil {
		t.Fatalf("recover: %v", err)
	}
	fake.responses["job/list"] = map[string]any{"executeId": "newer-engine"}
	_ = manager.Poll(context.Background())
	stored, _ := st.Job("stale")
	if stored.Status != store.StatusInterrupted || stored.LaunchUncertain {
		t.Fatalf("recovered = %+v, want interrupted without uncertainty", stored)
	}
	if stored.FinishedAt.IsZero() {
		t.Fatal("queued→interrupted must set finishedAt")
	}
	call := fake.inputFor(t, "job/stopgroup")
	if call["group"] != "migrate/stale" {
		t.Fatalf("stopgroup group = %v, want the attempt group", call["group"])
	}

	job, replayed, err := manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/x", "copy", "queued-key-1")
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if replayed || job.ID == "stale" {
		t.Fatalf("replayed = %v, job = %q: an attempt that never started must not be replayed", replayed, job.ID)
	}
	if calls := fake.count("sync/copy"); calls != 1 {
		t.Fatalf("sync/copy calls = %d, want a new transfer", calls)
	}
}

// CF-01/33: when the engine cannot confirm the stop, the record is terminal but
// blocks its destination; Resume resolves it once the engine is reachable.
func TestRecoverUnconfirmedStopBlocksUntilEngineReturns(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	fake.errors = map[string]error{"job/stopgroup": errEngineGone}
	fake.responses["job/list"] = map[string]any{"executeId": "old-engine"}
	if err := st.AddJob(store.Job{
		ID: "blocked", AccountID: account.ID, IdempotencyKey: "blocked-key-1",
		Source: "cf_a1:/фото", Dest: "/downloads/z", Mode: "copy",
		Status: store.StatusQueued, Group: "migrate/blocked", CreatedAt: time.Now().UTC(),
		LaunchUncertain: true, LaunchExecuteID: "old-engine",
	}); err != nil {
		t.Fatalf("add job: %v", err)
	}

	if err := manager.Recover(); err != nil {
		t.Fatalf("recover: %v", err)
	}
	stored, _ := st.Job("blocked")
	if stored.Status != store.StatusInterrupted || !stored.LaunchUncertain {
		t.Fatalf("recovered = %+v, want interrupted and uncertain", stored)
	}
	if stored.FinishedAt.IsZero() {
		t.Fatal("finishedAt is not set")
	}

	if _, _, err := manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/z", "copy", "blocked-key-1"); !errors.Is(err, ErrLaunchUncertain) {
		t.Fatalf("retry: err = %v, want ErrLaunchUncertain", err)
	}
	if _, err := manager.Start(context.Background(), account, Source{Path: "фото"}, "/downloads/z", "copy"); !errors.Is(err, ErrLaunchUncertain) {
		t.Fatalf("start: err = %v, want ErrLaunchUncertain", err)
	}
	if calls := fake.count("sync/copy"); calls != 0 {
		t.Fatalf("sync/copy calls = %d, want 0 while the stop is unconfirmed", calls)
	}

	delete(fake.errors, "job/stopgroup")
	fake.responses["job/list"] = map[string]any{"executeId": "newer-engine"}
	if debugJob, ok := st.Job("blocked"); ok {
		t.Logf("before resume: %+v", debugJob)
	}
	resumed, err := manager.Resume(context.Background(), "blocked")
	if err != nil {
		t.Fatalf("resume after engine returns: %v", err)
	}
	if resumed.Status != store.StatusRunning || resumed.LaunchUncertain {
		t.Fatalf("resumed = %+v, want running without uncertainty", resumed)
	}
}

// CF-02: a transient engine error at startup is not proof that the transfer is
// gone. Recover leaves it running; only a confirmed stop may interrupt it.
func TestRecoverLeavesRunningJobOnTransientStatusError(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.errors = map[string]error{"job/status": &rc.APIError{
		Method: "job/status", Status: http.StatusInternalServerError, Body: "internal error",
	}}
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusRunning, RcloneJobID: 7, Group: "migrate/j1",
		Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}

	if err := manager.Recover(); err != nil {
		t.Fatalf("recover: %v", err)
	}
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusRunning {
		t.Fatalf("status = %q, want running after a transient status error", stored.Status)
	}
	if calls := fake.count("job/stop"); calls != 0 {
		t.Fatalf("job/stop calls = %d, want 0 without confirmation", calls)
	}
}

// CF-02: after the grace period Poll may only interrupt when job/stop is
// confirmed. A failed stop keeps the job running and its destination blocked.
func TestPollInterruptsOnlyAfterConfirmedStop(t *testing.T) {
	manager, fake, st := newTestManager(t)
	manager.opts.StatusErrorGrace = 0
	statusErr := &rc.APIError{Method: "job/status", Status: http.StatusInternalServerError, Body: "internal error"}
	stopErr := &rc.APIError{Method: "job/stopgroup", Status: http.StatusInternalServerError, Body: "internal error"}
	fake.errors = map[string]error{"job/status": statusErr, "job/stopgroup": stopErr}
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusRunning, RcloneJobID: 7, Group: "migrate/j1",
		Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}

	// First poll starts the grace timer, the next ones try to stop the engine.
	manager.Poll(context.Background())
	manager.Poll(context.Background())
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusRunning {
		t.Fatalf("status = %q, want running while job/stopgroup fails", stored.Status)
	}
	if _, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/yandex", "copy"); !errors.Is(err, ErrConflict) {
		t.Fatalf("start into a blocked dest: err = %v, want ErrConflict", err)
	}

	delete(fake.errors, "job/stopgroup")
	delete(fake.errors, "job/status")
	// The engine now confirms that the attempt is gone; only then may the
	// record be interrupted and its destination released.
	fake.errors["job/status"] = &rc.APIError{Method: "job/status", Status: http.StatusNotFound, Body: "job not found"}
	fake.responses["job/list"] = map[string]any{"executeId": "", "jobids": []int{}}
	for i := 0; i < maxStatusFailures; i++ {
		manager.Poll(context.Background())
	}
	stored, _ = st.Job("j1")
	if stored.Status != store.StatusInterrupted {
		t.Fatalf("status = %q, want interrupted after a confirmed stop", stored.Status)
	}
}

// CF-34: rclone answers job/stop with success for an already finished job. The
// status is re-read, so a completed download stays "done", not "canceled".
func TestStopAfterFinishedKeepsDone(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.setResponse("job/status", map[string]any{"finished": true, "success": true})
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusRunning, RcloneJobID: 7, Group: "migrate/j1",
		Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}

	if _, err := manager.Stop(context.Background(), "j1"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	stored := waitJobStatus(t, st, "j1", store.StatusDone)
	if stored.Status != store.StatusDone {
		t.Fatalf("status = %q, want done", stored.Status)
	}
}

// CF-34: when finalize wins the race with Stop, the stop is still successful
// (the transfer is over) and the real result stays.
func TestStopLosingFinalizeRaceReturnsSuccess(t *testing.T) {
	manager, fake, st := newTestManager(t)
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusRunning, RcloneJobID: 7, Group: "migrate/j1",
		Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	fake.onCall = func(method string) {
		if method != "job/stopgroup" {
			return
		}
		// Poll finalises the job while the engine answers the stop request.
		if err := st.UpdateJob("j1", func(j *store.Job) bool {
			j.Status = store.StatusDone
			j.RcloneJobID = 7
			j.FinishedAt = time.Now().UTC()
			return true
		}); err != nil {
			t.Errorf("finalize in stop hook: %v", err)
		}
	}

	if _, err := manager.Stop(context.Background(), "j1"); err != nil {
		t.Fatalf("stop after losing the race: %v", err)
	}
	stored := waitJobStatus(t, st, "j1", store.StatusDone)
	if stored.Status != store.StatusDone {
		t.Fatalf("status = %q, want done", stored.Status)
	}
}

// CF-39: a poll that started before Stop→Resume must not touch the new
// attempt. The CAS checks Group and RcloneJobID, not only Status.
func TestStalePollAfterStopResumeKeepsNewAttempt(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	job, err := manager.Start(context.Background(), account, Source{}, "/downloads/yandex", "copy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if job.RcloneJobID != 7 {
		t.Fatalf("first engine id = %d, want 7", job.RcloneJobID)
	}

	// The stale poll has already read a "finished" status and is now blocked
	// inside the rc call.
	fake.setResponse("job/status", map[string]any{"finished": true, "success": true})
	started := make(chan struct{})
	release := make(chan struct{})
	var firstStatus atomic.Bool
	fake.onCall = func(method string) {
		if method != "job/status" {
			return
		}
		// Only the poll's first status call blocks: Stop and Resume need their
		// own status answers while it is in flight.
		if firstStatus.CompareAndSwap(false, true) {
			close(started)
			<-release
		}
	}
	pollDone := make(chan struct{})
	go func() {
		manager.pollOne(context.Background(), job)
		close(pollDone)
	}()
	<-started

	// Stop sees a live transfer and cancels the first attempt.
	fake.setResponse("job/status", map[string]any{"finished": false})
	if _, err := manager.Stop(context.Background(), job.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// The engine confirms the stop; the poll loop settles the cancellation.
	fake.setResponse("job/status", map[string]any{"finished": true, "success": false})
	manager.Poll(context.Background())
	waitJobStatus(t, st, job.ID, store.StatusCanceled)

	// Resume checks the old engine job (finished), then starts attempt two.
	fake.setResponse("sync/copy", map[string]any{"jobid": 8})
	resumed, err := manager.Resume(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if resumed.Status != store.StatusRunning || resumed.RcloneJobID != 8 {
		t.Fatalf("resumed = %+v, want running with engine id 8", resumed)
	}

	// The old status answer arrives now and must not interrupt the new attempt.
	close(release)
	<-pollDone
	stored, _ := st.Job(job.ID)
	if stored.Status != store.StatusRunning || stored.RcloneJobID != 8 || stored.Group != resumed.Group {
		t.Fatalf("stored = %+v, want the new attempt untouched", stored)
	}
	if calls := fake.count("sync/copy"); calls != 2 {
		t.Fatalf("sync/copy calls = %d, want 2 (one per attempt)", calls)
	}
}

// CF-39: the CAS itself ignores a status answer from another attempt.
func TestStaleStatusIgnoresAnotherAttempt(t *testing.T) {
	manager, _, st := newTestManager(t)
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusRunning, RcloneJobID: 8, Group: "new-attempt",
		Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	stale := store.Job{ID: "j1", Status: store.StatusRunning, RcloneJobID: 7, Group: "old-attempt"}

	manager.markInterrupted(stale, "stale poll")
	manager.finalize(stale, rcloneStatus{Finished: true, Success: true})

	stored, _ := st.Job("j1")
	if stored.Status != store.StatusRunning || stored.RcloneJobID != 8 || stored.Group != "new-attempt" {
		t.Fatalf("stored = %+v, want the new attempt untouched", stored)
	}
}

// CF-35: a failed transfer keeps only a short user phrase in Job.Error; the
// engine text is logged and kept in the non-serialised ErrorDetail.
func TestFinalizeDoesNotStoreRawEngineText(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.setResponse("job/status", map[string]any{
		"finished": true, "success": false,
		"error": "error listing: [410 - GoneError] Gone",
	})
	job, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/yandex", "copy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	manager.Poll(context.Background())

	stored, _ := st.Job(job.ID)
	if stored.Status != store.StatusFailed {
		t.Fatalf("status = %q, want failed", stored.Status)
	}
	if stored.Error != "Яндекс отключил этот способ входа" {
		t.Fatalf("error = %q, want the short user phrase", stored.Error)
	}
	if !strings.Contains(stored.ErrorDetail, "GoneError") {
		t.Fatalf("errorDetail = %q, want the technical cause", stored.ErrorDetail)
	}
}

// CF-07: Check asks for the match list but counts it while rclone streams the
// answer, so Matched is real and no huge []string is buffered.
func TestCheckStreamsAndCountsMatches(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.setResponse("operations/check", map[string]any{
		"hashType":     "md5",
		"match":        []string{"ok/1", "ok/2", "ok/3"},
		"differ":       []string{"bad/1"},
		"missingOnDst": []string{},
		"error":        []string{},
		"success":      false,
		"status":       "1 differences found",
	})
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusDone, Source: "cf_a1:",
		Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add job: %v", err)
	}

	result, err := manager.Check(context.Background(), "j1")
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if result.Matched != 3 || result.Differ != 1 {
		t.Fatalf("result = %+v, want 3 matched and 1 differ", result)
	}
	call := fake.inputFor(t, "operations/check")
	if call["match"] != true {
		t.Fatalf("operations/check must request the match list when streaming: %#v", call)
	}
}

// A Caller without streaming support keeps the old request shape: it must not
// ask for a list it cannot decode without buffering.
func TestCheckWithoutStreamingKeepsLegacyRequest(t *testing.T) {
	manager, fake, st := newTestManager(t)
	manager.rc = &plainCaller{inner: fake}
	fake.setResponse("operations/check", map[string]any{
		"hashType": "md5",
		"differ":   []string{"bad/1"},
	})
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusDone, Source: "cf_a1:",
		Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add job: %v", err)
	}

	if _, err := manager.Check(context.Background(), "j1"); err != nil {
		t.Fatalf("check: %v", err)
	}
	call := fake.inputFor(t, "operations/check")
	if _, exists := call["match"]; exists {
		t.Fatalf("a non-streaming caller must not request the match list: %#v", call)
	}
}

// plainCaller hides StreamCall from the manager on purpose.
type plainCaller struct {
	inner *fakeRC
}

func (p *plainCaller) Call(ctx context.Context, method string, in, out any) error {
	return p.inner.Call(ctx, method, in, out)
}

func (p *plainCaller) CallWithPayloadError(ctx context.Context, method string, in, out any) error {
	return p.inner.CallWithPayloadError(ctx, method, in, out)
}

// A queued record whose fresh engine job was stopped before markRunning could
// attach it must not stay queued: an idempotent retry would replay a download
// that can never run. With a confirmed stop it becomes failed and retryable.
func TestAbandonedLaunchWindowMarksFailedAndRetryStarts(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	if err := st.AddJob(store.Job{
		ID: "lost", AccountID: account.ID, IdempotencyKey: "lost-window-key",
		Source: "cf_a1:/фото", Dest: "/downloads/w", Mode: "copy",
		Status: store.StatusQueued, Group: "migrate/lost", LaunchUncertain: true,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add job: %v", err)
	}

	manager.abandonLaunchWindow("lost", "migrate/lost", errors.New("store refused to mark the job running"), true)

	stored, _ := st.Job("lost")
	if stored.Status != store.StatusFailed || stored.LaunchUncertain {
		t.Fatalf("stored = %+v, want failed without uncertainty", stored)
	}
	if stored.IdempotencyKey != "" {
		t.Fatalf("key = %q, want it cleared after a confirmed stopped launch", stored.IdempotencyKey)
	}

	job, replayed, err := manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/w", "copy", "lost-window-key")
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if replayed || job.ID == "lost" {
		t.Fatalf("replayed = %v, job = %q: retry must start a fresh download", replayed, job.ID)
	}
	if calls := fake.count("sync/copy"); calls != 1 {
		t.Fatalf("sync/copy calls = %d, want 1", calls)
	}
}

// When the fresh engine job cannot be confirmed stopped, the abandoned launch
// window becomes uncertain-failed and keeps blocking the destination.
func TestAbandonedLaunchWindowKeepsUncertainWhenStopFails(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	if err := st.AddJob(store.Job{
		ID: "lost", AccountID: account.ID, IdempotencyKey: "lost-window-key-2",
		Source: "cf_a1:/фото", Dest: "/downloads/w2", Mode: "copy",
		Status: store.StatusQueued, Group: "migrate/lost2", LaunchUncertain: true,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add job: %v", err)
	}

	manager.abandonLaunchWindow("lost", "migrate/lost2", errors.New("store refused to mark the job running"), false)

	stored, _ := st.Job("lost")
	if stored.Status != store.StatusFailed || !stored.LaunchUncertain {
		t.Fatalf("stored = %+v, want uncertain failed", stored)
	}
	if stored.IdempotencyKey == "" {
		t.Fatal("an uncertain failed launch must keep its key")
	}
	if _, _, err := manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/w2", "copy", "lost-window-key-2"); !errors.Is(err, ErrLaunchUncertain) {
		t.Fatalf("retry: err = %v, want ErrLaunchUncertain", err)
	}
	if calls := fake.count("sync/copy"); calls != 0 {
		t.Fatalf("sync/copy calls = %d, want 0", calls)
	}
}

// The full launch path: Stop cancels the queued record while sync/copy is in
// flight, markRunning loses the window, the fresh engine job is stopped, and a
// retry with the same key starts a new download instead of replaying.
func TestRetryAfterLostLaunchWindowStartsNewDownload(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	fake.responses["job/list"] = map[string]any{"executeId": "old-engine"}
	var stopped atomic.Bool
	fake.onCall = func(method string) {
		if method != "sync/copy" || !stopped.CompareAndSwap(false, true) {
			return
		}
		jobs := st.Jobs()
		if len(jobs) != 1 {
			t.Errorf("jobs at launch = %d, want 1", len(jobs))
			return
		}
		if _, err := manager.Stop(context.Background(), jobs[0].ID); err != nil {
			t.Errorf("stop during launch: %v", err)
		}
	}

	_, _, err := manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/w3", "copy", "lost-window-key-3")
	if !errors.Is(err, errLaunchWindowLost) {
		t.Fatalf("start error = %v, want errLaunchWindowLost", err)
	}
	jobs := st.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
	// The record is stopping until the poll loop confirms the orphan is gone.
	if jobs[0].Status != store.StatusStopping && jobs[0].Status != store.StatusCanceled {
		t.Fatalf("stored = %+v, want stopping or canceled", jobs[0])
	}
	fake.responses["job/list"] = map[string]any{"executeId": "new-engine"}
	_ = manager.Poll(context.Background())
	fake.responses["job/list"] = map[string]any{"executeId": "newer-engine"}
	if !manager.Poll(context.Background()) {
		t.Fatal("Poll reported an unreachable engine while it answered the stop")
	}
	stored := waitJobStatus(t, st, jobs[0].ID, store.StatusCanceled)
	if stored.LaunchUncertain {
		t.Fatalf("stored = %+v, want canceled without uncertainty", stored)
	}
	if got := fake.count("job/stop"); got != 0 {
		t.Fatalf("job/stop calls = %d: numeric ids must not be stopped", got)
	}
	if got := fake.count("job/stopgroup"); got == 0 {
		t.Fatal("the orphan attempt group was not stopped")
	}

	second, replayed, err := manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/w3", "copy", "lost-window-key-3")
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if replayed || second.ID == stored.ID {
		t.Fatalf("replayed = %v, id = %q: retry must not replay the lost attempt", replayed, second.ID)
	}
	if second.Status != store.StatusRunning {
		t.Fatalf("retry status = %q, want running", second.Status)
	}
	if calls := fake.count("sync/copy"); calls != 2 {
		t.Fatalf("sync/copy calls = %d, want 2", calls)
	}
}

// A store that refuses the markRunning write leaves the record queued with the
// uncertainty marker. A retry must not replay it; after the store recovers,
// Recover settles the attempt and a retry starts a new download.
func TestStoreFailureDuringMarkRunningDoesNotReplay(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	fake := &fakeRC{responses: map[string]any{
		"sync/copy": map[string]any{"jobid": 7},
	}}
	manager := NewManager(st, fake, Options{})
	account := store.Account{ID: "a1", Remote: "cf_a1"}

	tmp := filepath.Join(dir, "state.json.tmp")
	var broke atomic.Bool
	fake.onCall = func(method string) {
		if method != "sync/copy" || !broke.CompareAndSwap(false, true) {
			return
		}
		if err := os.Mkdir(tmp, 0o700); err != nil {
			t.Errorf("break state writes: %v", err)
		}
	}

	fake.responses["job/list"] = map[string]any{"executeId": "old-engine"}
	_, _, err = manager.StartIdempotent(context.Background(), account, Source{}, "/downloads/w4", "copy", "store-fail-key")
	if !errors.Is(err, errLaunchWindowLost) {
		t.Fatalf("start error = %v, want errLaunchWindowLost", err)
	}
	jobs := st.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
	if jobs[0].Status != store.StatusQueued || !jobs[0].LaunchUncertain {
		t.Fatalf("stored = %+v, want queued and uncertain after a failed write", jobs[0])
	}
	if _, _, err := manager.StartIdempotent(context.Background(), account, Source{}, "/downloads/w4", "copy", "store-fail-key"); !errors.Is(err, ErrLaunchUncertain) {
		t.Fatalf("retry while the store is broken: err = %v, want ErrLaunchUncertain", err)
	}
	if calls := fake.count("sync/copy"); calls != 1 {
		t.Fatalf("sync/copy calls = %d, want 1 (no replay, no second copy)", calls)
	}

	if err := os.RemoveAll(tmp); err != nil {
		t.Fatalf("restore state writes: %v", err)
	}
	// The store failure prevented persisting a confirmed anchor. The attempt
	// must stay blocked rather than infer a restart from an old pre-launch ID.
	fake.responses["job/list"] = map[string]any{"executeId": "new-engine"}
	_ = manager.Poll(context.Background())
	stored, _ := st.Job(jobs[0].ID)
	if !stored.LaunchUncertain {
		t.Fatalf("after poll = %+v, want the launch to stay uncertain", stored)
	}
	// A baseline was persisted during the first poll; a later instance change
	// is now safe to release.
	fake.responses["job/list"] = map[string]any{"executeId": "newer-engine"}
	_ = manager.Poll(context.Background())
	stored, _ = st.Job(jobs[0].ID)
	if stored.LaunchUncertain {
		t.Fatalf("after a second instance change = %+v, want uncertainty cleared", stored)
	}
	if calls := fake.count("sync/copy"); calls != 1 {
		t.Fatalf("sync/copy calls = %d, want no replay while uncertain", calls)
	}
	job, replayed, err := manager.StartIdempotent(context.Background(), account, Source{}, "/downloads/w4", "copy", "store-fail-key")
	if err != nil {
		t.Fatalf("retry after recover: %v", err)
	}
	if replayed || job.ID == jobs[0].ID {
		t.Fatalf("replayed = %v, id = %q: retry must start a new download", replayed, job.ID)
	}
	if calls := fake.count("sync/copy"); calls != 2 {
		t.Fatalf("sync/copy calls = %d, want 2", calls)
	}
}

// N2: a finished-with-error answer to a user's Stop is a cancellation, not a
// failed transfer. Only a successful finish keeps "done".
func TestStopFinishedWithErrorBecomesCanceled(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.setResponse("job/status", map[string]any{
		"finished": true, "success": false, "error": "context canceled",
	})
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusRunning, RcloneJobID: 7, Group: "migrate/j1",
		Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}

	if _, err := manager.Stop(context.Background(), "j1"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusCanceled {
		t.Fatalf("status = %q, want canceled", stored.Status)
	}
	if stored.Error != "" || stored.ErrorTitle != "" {
		t.Fatalf("canceled job kept a failure message: %+v", stored)
	}
}

// N3: a duplicate request that arrives while the first sync/copy call is in
// flight must replay the active attempt, not treat it as an abandoned launcher.
func TestConcurrentSameKeyWhileLaunchInFlightReplays(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	fake.onCall = func(method string) {
		if method != "sync/copy" {
			return
		}
		once.Do(func() { close(entered) })
		<-release
	}

	type result struct {
		job      store.Job
		replayed bool
		err      error
	}
	first := make(chan result, 1)
	go func() {
		job, replayed, err := manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/dup", "copy", "dup-key")
		first <- result{job: job, replayed: replayed, err: err}
	}()
	<-entered

	duplicate, replayed, err := manager.StartIdempotent(context.Background(), account, Source{Path: "фото"}, "/downloads/dup", "copy", "dup-key")
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	if !replayed {
		t.Fatal("a duplicate while sync/copy is in flight must be reported as a replay")
	}
	if duplicate.Status != store.StatusQueued && duplicate.Status != store.StatusRunning {
		t.Fatalf("duplicate status = %q, want the active attempt", duplicate.Status)
	}

	close(release)
	created := <-first
	if created.err != nil {
		t.Fatalf("first start: %v", created.err)
	}
	if created.job.ID != duplicate.ID {
		t.Fatalf("jobs = %q and %q, want one attempt", created.job.ID, duplicate.ID)
	}
	if calls := fake.count("sync/copy"); calls != 1 {
		t.Fatalf("sync/copy calls = %d, want 1", calls)
	}
	if jobs := st.Jobs(); len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
}

// N4: an uncertain failed launch without a known hint still gets a short user
// title and advice, so publicJob does not replace the special text with a
// generic one.
func TestUncertainFailureGetsUserTitleAndAdvice(t *testing.T) {
	manager, _, st := newTestManager(t)
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusQueued, Group: "migrate/j1",
		Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	manager.markUncertainFailed("j1", "migrate/j1", errors.New("write state: disk full"))

	stored, _ := st.Job("j1")
	if !stored.LaunchUncertain || stored.Status != store.StatusFailed {
		t.Fatalf("stored = %+v, want uncertain failed", stored)
	}
	if stored.ErrorTitle == "" || stored.ErrorAdvice == "" {
		t.Fatalf("uncertain failure has no user title/advice: %+v", stored)
	}
	if stored.ErrorTitle != "Скачивание не подтверждено" {
		t.Fatalf("errorTitle = %q", stored.ErrorTitle)
	}
}
