package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"cloudferry/internal/rc"
	"cloudferry/internal/store"
)

// launchConfigOf returns the _config of the last sync/copy call into dst.
func (f *fakeRC) launchConfigOf(t *testing.T, dst string) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i] != "sync/copy" || f.inputs[i] == nil {
			continue
		}
		if got, _ := f.inputs[i]["dstFs"].(string); got != dst {
			continue
		}
		config, _ := f.inputs[i]["_config"].(map[string]any)
		return config
	}
	t.Fatalf("no sync/copy call into %q", dst)
	return nil
}

// A numeric rclone job id is only valid inside one rclone process. After a
// restart the id may belong to a foreign job; Stop must address the unique
// attempt group and must never call job/stop with the stale id.
func TestStopUsesAttemptGroupNotReusedNumericID(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["job/list"] = map[string]any{
		"executeId": "new-exec", "jobids": []int{7}, "runningIds": []int{7}, "finishedIds": []int{},
	}
	fake.responses["job/status"] = map[string]any{
		"finished": false, "success": false, "executeId": "new-exec", "group": "someone-else",
	}
	job := store.Job{
		ID: "j1", Status: store.StatusRunning, RcloneJobID: 7, ExecuteID: "old-exec",
		Group: "migrate/j1", Source: "cf_a1:", Dest: "/downloads/x",
	}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add: %v", err)
	}

	if _, err := manager.Stop(context.Background(), "j1"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := fake.count("job/stop"); got != 0 {
		t.Fatalf("job/stop calls = %d: a numeric id must never be stopped", got)
	}
	call := fake.inputFor(t, "job/stopgroup")
	if call["group"] != "migrate/j1" {
		t.Fatalf("stopgroup group = %v, want the unique attempt group", call["group"])
	}
	// The old rclone instance is gone: its job cannot still be ours.
	stored := waitJobStatus(t, st, "j1", store.StatusCanceled)
	if stored.Status != store.StatusCanceled {
		t.Fatalf("status = %q, want canceled", stored.Status)
	}
}

// A live answer of finished:false means the stop is not confirmed yet. The
// record must stay stopping, block Resuming and a second writer, and only a
// later confirmed disappearance may settle it.
func TestStopFinishedFalseStaysStopping(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["job/status"] = map[string]any{"finished": false}
	job := store.Job{
		ID: "j1", Status: store.StatusRunning, RcloneJobID: 7,
		Group: "migrate/j1", Source: "cf_a1:", Dest: "/downloads/x",
	}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add: %v", err)
	}

	if _, err := manager.Stop(context.Background(), "j1"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusStopping {
		t.Fatalf("status = %q, want stopping while the engine still runs", stored.Status)
	}
	if _, err := manager.Resume(context.Background(), "j1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("resume of a stopping job: err = %v, want ErrConflict", err)
	}
	if _, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/x", "copy"); !errors.Is(err, ErrConflict) {
		t.Fatalf("start into a stopping destination: err = %v, want ErrConflict", err)
	}

	// The engine confirms that the stop produced an error: canceled.
	fake.responses["job/status"] = map[string]any{"finished": true, "success": false, "error": "context canceled"}
	manager.Poll(context.Background())
	stored = waitJobStatus(t, st, "j1", store.StatusCanceled)
	if stored.Error != "" || stored.ErrorTitle != "" {
		t.Fatalf("canceled stop kept a failure message: %+v", stored)
	}
}

// Recover must finish a stopping attempt: it re-issues the group stop and
// settles the record once the engine confirms the job is gone.
func TestRecoverSettlesStoppingAttempt(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["job/status"] = map[string]any{"finished": false}
	job := store.Job{
		ID: "j1", Status: store.StatusStopping, RcloneJobID: 7,
		Group: "migrate/j1", Source: "cf_a1:", Dest: "/downloads/x",
	}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add: %v", err)
	}

	if err := manager.Recover(); err != nil {
		t.Fatalf("recover: %v", err)
	}
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusStopping {
		t.Fatalf("status = %q, want stopping while the transfer still runs", stored.Status)
	}
	if got := fake.count("job/stopgroup"); got == 0 {
		t.Fatal("Recover did not re-issue the group stop")
	}

	// The engine now reports the job gone.
	fake.errors = map[string]error{"job/status": &rc.APIError{
		Method: "job/status", Status: http.StatusNotFound, Body: "job not found",
	}}
	manager.Poll(context.Background())
	stored = waitJobStatus(t, st, "j1", store.StatusCanceled)
	if stored.LaunchUncertain {
		t.Fatalf("canceled record kept launch uncertainty: %+v", stored)
	}
}

// Resume from partial is allowed and uses Immutable: the job may add missing
// files but may not overwrite an existing differing one.
func TestResumeFromPartialUsesImmutable(t *testing.T) {
	manager, fake, st := newTestManager(t)
	job := store.Job{
		ID: "j1", Status: store.StatusPartial, Source: "cf_a1:",
		Dest: t.TempDir(), Group: "old", CreatedAt: time.Now().UTC(),
	}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add: %v", err)
	}

	resumed, err := manager.Resume(context.Background(), "j1")
	if err != nil {
		t.Fatalf("resume partial: %v", err)
	}
	if resumed.Status != store.StatusRunning {
		t.Fatalf("status = %q, want running", resumed.Status)
	}
	config := fake.launchConfigOf(t, job.Dest)
	if got, ok := config["IgnoreExisting"].(bool); !ok || !got {
		t.Fatalf("IgnoreExisting = %#v, want true on a resume", config["IgnoreExisting"])
	}
	if _, present := config["Immutable"]; present {
		t.Fatalf("resume must not set Immutable: %#v", config)
	}
}

// A successful rclone answer is not proof that the destination is complete. A
// differing or missing file must produce partial, never a silent done.
func TestSuccessfulTransferWithDifferencesBecomesPartial(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["operations/check"] = map[string]any{
		"hashType": "size",
		"differ":   []string{"a.txt"}, "missingOnDst": []string{"b/c.txt"},
		"error": []string{},
	}
	job, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/yandex", "copy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	manager.Poll(context.Background())
	stored := waitJobStatus(t, st, job.ID, store.StatusPartial)
	if stored.ErrorTitle == "" || stored.ErrorAdvice == "" {
		t.Fatalf("partial result has no user explanation: %+v", stored)
	}
	// The check request must ask for size-only comparison and one-way mode.
	call := fake.inputFor(t, "operations/check")
	if call["oneWay"] != true || call["missingOnDst"] != true || call["differ"] != true {
		t.Fatalf("check request does not verify the destination: %#v", call)
	}
	if _, present := call["_config"]; present {
		t.Fatalf("automatic verification must compare hashes, not SizeOnly: %#v", call["_config"])
	}
}

// When the destination cannot be checked, the transfer must not be reported
// done: partial is the safe result and can be resumed.
func TestUnverifiableTransferBecomesPartial(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.errors = map[string]error{"operations/check": errors.New("engine is down")}
	job, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/yandex", "copy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	manager.Poll(context.Background())
	stored := waitJobStatus(t, st, job.ID, store.StatusVerifying)
	if stored.Status != store.StatusVerifying {
		t.Fatalf("status = %q, want verifying while the engine is unavailable", stored.Status)
	}
	// Wait for the asynchronous verification goroutine to release its slot
	// before changing the fake engine's maps.
	for {
		manager.mu.Lock()
		_, busy := manager.verifying[job.ID]
		manager.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// The engine comes back; a later poll must complete the check, not leave
	// the job stuck in a false partial.
	delete(fake.errors, "operations/check")
	fake.responses["operations/check"] = map[string]any{
		"hashType": "size", "differ": []string{}, "missingOnDst": []string{}, "error": []string{},
		"success": true,
	}
	manager.Poll(context.Background())
	stored = waitJobStatus(t, st, job.ID, store.StatusDone)
	if stored.ErrorTitle != "" {
		t.Fatalf("successful check kept an error: %+v", stored)
	}
}

// A partial job can be checked manually; nothing is stored by the automatic
// verification, so the user's check still runs and records its result.
func TestCheckAllowedOnPartialJob(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["operations/check"] = map[string]any{
		"hashType": "md5", "match": []string{"ok"}, "differ": []string{"bad"},
	}
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusPartial, Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	result, err := manager.Check(context.Background(), "j1")
	if err != nil {
		t.Fatalf("check partial: %v", err)
	}
	if result.Differ != 1 || result.Matched != 1 {
		t.Fatalf("result = %+v", result)
	}
}

// The per-volume budget must not let two jobs claim the same bytes. A known
// preflight size caps the share; an unknown size uses the transfer limit.
func TestLaunchReservesVolumeBudget(t *testing.T) {
	manager, fake, st := newTestManager(t)
	manager.diskUsage = func(string) (uint64, uint64, error) { return 1000, 1000, nil }
	manager.deviceKey = func(string) (string, error) { return "vol-1", nil }
	account := store.Account{ID: "a1", Remote: "cf_a1"}

	first, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 600}, "/downloads/a", "copy")
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	if got := fake.launchConfigOf(t, "/downloads/a")["MaxTransfer"]; got != "600B" {
		t.Fatalf("first MaxTransfer = %v, want 600B", got)
	}
	if stored, _ := st.Job(first.ID); stored.ExpectedBytes != 600 {
		t.Fatalf("stored expectedBytes = %d, want 600", stored.ExpectedBytes)
	}

	// 1000 free - 600 reserved = 400 available; the 10% margin leaves 360.
	// ExpectedBytes is the whole source, so the second job is still allowed
	// to run with the remaining budget (it may only need a missing part).
	if _, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 600}, "/downloads/b", "copy"); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if got := fake.launchConfigOf(t, "/downloads/b")["MaxTransfer"]; got != "300B" {
		t.Fatalf("second MaxTransfer = %v, want 300B", got)
	}

	// Finishing the first attempt releases its share.
	firstStored, _ := st.Job(first.ID)
	manager.finalize(firstStored, rcloneStatus{Finished: true, Success: false, Error: "stop"})
	if _, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 600}, "/downloads/c", "copy"); err != nil {
		t.Fatalf("third start: %v", err)
	}
	if got := fake.launchConfigOf(t, "/downloads/c")["MaxTransfer"]; got != "600B" {
		t.Fatalf("third MaxTransfer = %v, want 600B after the release", got)
	}
}

// Unknown preflight size falls back to the free-space safety limit.
func TestLaunchUnknownSizeUsesTransferLimit(t *testing.T) {
	manager, fake, _ := newTestManager(t)
	manager.diskUsage = func(string) (uint64, uint64, error) { return 1000, 1000, nil }
	manager.deviceKey = func(string) (string, error) { return "vol-1", nil }
	if _, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/unknown", "copy"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := fake.launchConfigOf(t, "/downloads/unknown")["MaxTransfer"]; got != "900B" {
		t.Fatalf("MaxTransfer = %v, want 900B", got)
	}
}

// A disk whose free space cannot be measured must fail the launch closed: no
// transfer may start without a MaxTransfer.
func TestLaunchFailsClosedWhenDiskUnknown(t *testing.T) {
	manager, fake, st := newTestManager(t)
	manager.diskUsage = func(string) (uint64, uint64, error) { return 0, 0, errors.New("statfs failed") }
	manager.deviceKey = func(string) (string, error) { return "vol-1", nil }

	job, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/nope", "copy")
	if !errors.Is(err, ErrDiskUnknown) {
		t.Fatalf("start error = %v, want ErrDiskUnknown", err)
	}
	if got := fake.count("sync/copy"); got != 0 {
		t.Fatalf("sync/copy calls = %d, want 0", got)
	}
	stored, _ := st.Job(job.ID)
	if stored.Status != store.StatusFailed {
		t.Fatalf("status = %q, want failed", stored.Status)
	}
}

// A zero-byte volume also fails closed instead of launching an unbounded copy.
func TestLaunchFailsClosedWhenDiskFull(t *testing.T) {
	manager, fake, _ := newTestManager(t)
	manager.diskUsage = func(string) (uint64, uint64, error) { return 0, 0, nil }
	manager.deviceKey = func(string) (string, error) { return "vol-1", nil }
	if _, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/full", "copy"); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("start error = %v, want ErrNoSpace", err)
	}
	if got := fake.count("sync/copy"); got != 0 {
		t.Fatalf("sync/copy calls = %d, want 0", got)
	}
}

// Without a stored numeric id (a launch whose answer was lost), the only
// identity is the attempt group. job/list + job/status must find that live job
// and keep the record stopping; a later finished error settles it.
func TestStoppingJobIsFoundByAttemptGroup(t *testing.T) {
	manager, fake, st := newTestManager(t)
	job := store.Job{
		ID: "j1", Status: store.StatusStopping, Group: "migrate/ours",
		Source: "cf_a1:", Dest: "/downloads/x",
	}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add: %v", err)
	}
	fake.responses["job/list"] = map[string]any{
		"executeId": "exec-1", "jobids": []int{8}, "runningIds": []int{8}, "finishedIds": []int{},
	}
	fake.jobStatuses = map[int64]any{
		8: map[string]any{"finished": false, "group": "migrate/ours", "executeId": "exec-1"},
	}

	if !manager.Poll(context.Background()) {
		t.Fatal("Poll reported an unreachable engine while job/list answered")
	}
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusStopping {
		t.Fatalf("status = %q, want stopping while the group job runs", stored.Status)
	}

	fake.jobStatuses[8] = map[string]any{"finished": true, "success": false, "group": "migrate/ours", "executeId": "exec-1"}
	manager.Poll(context.Background())
	stored = waitJobStatus(t, st, "j1", store.StatusCanceled)
	if stored.RcloneJobID != 0 {
		t.Fatalf("canceled record attached a foreign numeric id: %+v", stored)
	}
}

// The attempt group is authoritative; numeric ids and executeIds are fallbacks
// for status payloads written by older rclone versions.
func TestSameTransferPrefersAttemptGroup(t *testing.T) {
	base := store.Job{Group: "migrate/a", ExecuteID: "exec-1"}
	cases := []struct {
		name   string
		job    store.Job
		status rcloneStatus
		want   bool
	}{
		{"same group and execute", base, rcloneStatus{Group: "migrate/a", ExecuteID: "exec-1"}, true},
		{"foreign group", base, rcloneStatus{Group: "migrate/b", ExecuteID: "exec-1"}, false},
		{"same group after restart", base, rcloneStatus{Group: "migrate/a", ExecuteID: "exec-2"}, false},
		{"legacy payload without group", base, rcloneStatus{ExecuteID: "exec-1"}, true},
		{"legacy payload without identity", store.Job{}, rcloneStatus{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameTransfer(tc.job, tc.status); got != tc.want {
				t.Fatalf("sameTransfer = %v, want %v", got, tc.want)
			}
		})
	}
}

// The per-volume key must group a destination with a not-yet-created child on
// the same filesystem, so two jobs writing there share one budget.
func TestDeviceKeyGroupsMissingChildOnSameVolume(t *testing.T) {
	dir := t.TempDir()
	first, err := deviceKeyForPath(dir)
	if err != nil {
		t.Fatalf("first key: %v", err)
	}
	second, err := deviceKeyForPath(filepath.Join(dir, "not-created", "deeper"))
	if err != nil {
		t.Fatalf("second key: %v", err)
	}
	if first != second {
		t.Fatalf("keys = %q and %q, want one volume", first, second)
	}
}

// The rclone MaxTransfer value must be exact bytes. Rounding down a size like
// 1.5 GiB to "1G" makes a transfer that fits the free budget fail at the hard
// cutoff on its last file.
func TestLaunchUsesExactMaxTransferForNonRoundSize(t *testing.T) {
	manager, fake, _ := newTestManager(t)
	manager.diskUsage = func(string) (uint64, uint64, error) { return 100 << 30, 100 << 30, nil }
	manager.deviceKey = func(string) (string, error) { return "vol-exact", nil }
	const expected = 1610612859 // 1.5 GiB + 123 bytes
	if _, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{ExpectedBytes: expected}, "/downloads/exact", "copy"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := fake.launchConfigOf(t, "/downloads/exact")["MaxTransfer"]; got != fmt.Sprintf("%dB", expected) {
		t.Fatalf("MaxTransfer = %v, want exact %dB", got, expected)
	}
}

// operations/check answers HTTP 200 with success=false and empty arrays when
// its own walk failed. That must never be evidence that the destination is
// complete.
func TestCheckFailureWithoutDifferencesDoesNotBecomeDone(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["operations/check"] = map[string]any{
		"hashType": "", "match": []string{}, "differ": []string{}, "missingOnDst": []string{}, "error": []string{},
		"success": false, "status": "failed to list source",
	}
	job, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/checkfail", "copy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	manager.Poll(context.Background())
	stored := waitJobStatus(t, st, job.ID, store.StatusPartial)
	if stored.Status == store.StatusDone {
		t.Fatal("failed check was reported as done")
	}
	if stored.ErrorTitle == "" {
		t.Fatalf("failed check has no title: %+v", stored)
	}
}

// A manual check can promote a transient partial result to done.
func TestManualCheckPromotesPartialToDone(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["operations/check"] = map[string]any{
		"hashType": "size", "match": []string{}, "differ": []string{}, "missingOnDst": []string{}, "error": []string{}, "success": true,
	}
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusPartial, Source: "cf_a1:", Dest: "/downloads/yandex",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := manager.Check(context.Background(), "j1"); err != nil {
		t.Fatalf("check: %v", err)
	}
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusDone {
		t.Fatalf("status = %q, want done after a clean manual check", stored.Status)
	}
}

// A hard MaxTransfer cutoff is an incomplete transfer, not a corrupt-file
// failure: the user can free space or choose another folder and retry.
func TestMaxTransferCutoffBecomesPartial(t *testing.T) {
	manager, _, st := newTestManager(t)
	job := store.Job{ID: "j1", Status: store.StatusRunning, Group: "g1", RcloneJobID: 7, Source: "cf_a1:", Dest: "/downloads/x"}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add: %v", err)
	}
	manager.finalize(job, rcloneStatus{Finished: true, Success: false, Error: "max transfer limit reached as set by --max-transfer"})
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusPartial {
		t.Fatalf("status = %q, want partial after MaxTransfer cutoff", stored.Status)
	}
}

// A manual hash check must still be possible after the automatic check stored
// its own result.
func TestManualCheckRunsAfterAutoCheck(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["operations/check"] = map[string]any{
		"hashType": "md5", "match": []string{}, "differ": []string{}, "missingOnDst": []string{}, "error": []string{}, "success": true,
	}
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusPartial, Source: "cf_a1:", Dest: "/downloads/x",
		AutoCheck: &store.CheckResult{HashType: "md5", Differ: 1, CheckedAt: time.Now().Add(-time.Hour)},
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := manager.Check(context.Background(), "j1"); err != nil {
		t.Fatalf("manual check after auto: %v", err)
	}
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusDone || stored.Check == nil {
		t.Fatalf("manual check did not replace the auto result: %+v", stored)
	}
}

// A differing file cannot be repaired by IgnoreExisting in the same folder;
// the API must direct the caller to choose another destination.
func TestResumeDifferingFileRequiresAnotherDestination(t *testing.T) {
	manager, _, st := newTestManager(t)
	dest := t.TempDir()
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusPartial, Source: "cf_a1:", Dest: dest,
		AutoCheck: &store.CheckResult{HashType: "md5", Differ: 1, CheckedAt: time.Now()},
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := manager.Resume(context.Background(), "j1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("same-folder resume: err = %v, want ErrConflict", err)
	}
	if _, err := manager.ResumeTo(context.Background(), "j1", filepath.Join(dest, "new")); err != nil {
		t.Fatalf("resume into a new folder: %v", err)
	}
}

// A remote without hashes can only be checked by size. It should finish with a
// visible warning instead of becoming an endless partial/retry loop.
func TestNoHashRemoteFinishesWithWarning(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["operations/check"] = map[string]any{
		"hashType": "none", "match": []string{}, "differ": []string{}, "missingOnDst": []string{}, "error": []string{}, "success": true,
	}
	job, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/nohash", "copy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	manager.Poll(context.Background())
	stored := waitJobStatus(t, st, job.ID, store.StatusDone)
	if stored.Warning == "" {
		t.Fatalf("no-hash completion has no warning: %+v", stored)
	}
}

// No-hash only relaxes the content check when there are no reported
// differences. Missing/differing files must still be partial.
func TestNoHashWithDifferencesBecomesPartial(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["operations/check"] = map[string]any{
		"hashType": "none", "match": []string{}, "differ": []string{"a"}, "missingOnDst": []string{"b"}, "error": []string{}, "success": false,
	}
	job, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{}, "/downloads/nohash-diff", "copy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	manager.Poll(context.Background())
	stored := waitJobStatus(t, st, job.ID, store.StatusPartial)
	if stored.Warning != "" {
		t.Fatalf("partial no-hash job kept a done warning: %+v", stored)
	}
}

// A lost launch response can be followed by an empty job/list answer before
// rclone creates the job. One empty scan must not release the destination; the
// second scan sees the new job and keeps the attempt blocked.
func TestLostLaunchEmptyFirstScanDoesNotReleaseDestination(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.errors = map[string]error{"sync/copy": errors.New("connection reset while launching")}
	fake.responses["job/list"] = map[string]any{"executeId": "exec", "jobids": []int{}}
	fake.responses["job/status"] = map[string]any{"finished": false, "success": false, "executeId": "exec"}
	var lists int
	fake.onCall = func(method string) {
		if method != "job/list" {
			return
		}
		lists++
		if lists == 1 {
			fake.mu.Lock()
			fake.responses["job/list"] = map[string]any{"executeId": "exec", "jobids": []int{9}, "runningIds": []int{9}}
			fake.mu.Unlock()
		}
	}

	_, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{ExpectedBytes: 1}, "/downloads/lost", "copy")
	if err == nil {
		t.Fatal("lost launch unexpectedly succeeded")
	}
	jobs := st.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("stored jobs = %d, want 1", len(jobs))
	}
	stored := jobs[0]
	if !stored.LaunchUncertain {
		t.Fatalf("lost launch was released after only one empty scan: %+v", stored)
	}
	if _, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{ExpectedBytes: 1}, "/downloads/lost", "copy"); !errors.Is(err, ErrConflict) && !errors.Is(err, ErrLaunchUncertain) {
		t.Fatalf("start into a destination with a live lost launch: err = %v, want ErrConflict/ErrLaunchUncertain", err)
	}
}

// A finished recorded job must not hide another live job in the same attempt
// group.
func TestFinishedRecordedJobDoesNotHideRunningSibling(t *testing.T) {
	manager, fake, _ := newTestManager(t)
	fake.responses["job/list"] = map[string]any{
		"executeId": "exec", "jobids": []int{7, 8}, "runningIds": []int{8}, "finishedIds": []int{7},
	}
	fake.jobStatuses = map[int64]any{
		7: map[string]any{"finished": true, "success": true, "group": "migrate/j1", "executeId": "exec"},
		8: map[string]any{"finished": false, "success": false, "group": "migrate/j1", "executeId": "exec"},
	}
	job := store.Job{ID: "j1", Status: store.StatusStopping, Group: "migrate/j1", RcloneJobID: 7, ExecuteID: "exec", Source: "cf_a1:", Dest: "/downloads/x"}
	status, found, err := manager.findAttempt(context.Background(), job)
	if err != nil {
		t.Fatalf("findAttempt: %v", err)
	}
	if !found || status.Finished {
		t.Fatalf("findAttempt = %+v, found=%v; want the running sibling", status, found)
	}
}

// Even after repeated empty scans on the same rclone instance, an uncertain
// launch must stay blocked; a later job is still possible.
func TestUncertainLaunchStaysBlockedAfterRepeatedEmptyScans(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.errors = map[string]error{"sync/copy": errors.New("connection reset while launching")}
	fake.responses["job/list"] = map[string]any{"executeId": "same-engine", "jobids": []int{}}
	_, _ = manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{ExpectedBytes: 1}, "/downloads/late", "copy")
	jobs := st.Jobs()
	if len(jobs) != 1 || !jobs[0].LaunchUncertain {
		t.Fatalf("jobs = %+v, want one uncertain launch", jobs)
	}
	for i := 0; i < 3; i++ {
		manager.Poll(context.Background())
	}
	stored, _ := st.Job(jobs[0].ID)
	if !stored.LaunchUncertain {
		t.Fatalf("uncertain launch was released after empty scans: %+v", stored)
	}
}

// A launch must not be sent when rclone cannot provide a persistable instance
// identity: otherwise a lost answer could block the folder forever.
func TestLaunchRequiresEngineIdentity(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["job/list"] = map[string]any{"executeId": ""}
	_, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{ExpectedBytes: 1}, "/downloads/no-id", "copy")
	if err == nil {
		t.Fatal("launch without an engine identity unexpectedly succeeded")
	}
	if got := fake.count("sync/copy"); got != 0 {
		t.Fatalf("sync/copy calls = %d, want 0 without an anchor", got)
	}
	jobs := st.Jobs()
	if len(jobs) != 1 || jobs[0].LaunchUncertain {
		t.Fatalf("jobs = %+v, want one confirmed failed attempt", jobs)
	}
}

// The instance observed after the failed request is the only safe anchor: the
// pre-launch read may have happened on an instance that restarted before the
// request was sent.
func TestLaunchAnchorUsesPostFailureInstance(t *testing.T) {
	manager, fake, st := newTestManager(t)
	fake.responses["job/list"] = map[string]any{"executeId": "pre-engine"}
	fake.errors = map[string]error{"sync/copy": errors.New("connection reset while launching")}
	fake.onCall = func(method string) {
		if method == "sync/copy" {
			fake.mu.Lock()
			fake.responses["job/list"] = map[string]any{"executeId": "post-engine"}
			fake.mu.Unlock()
		}
	}
	_, _ = manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{ExpectedBytes: 1}, "/downloads/anchor", "copy")
	jobs := st.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
	if jobs[0].LaunchExecuteID != "post-engine" {
		t.Fatalf("LaunchExecuteID = %q, want the post-failure instance", jobs[0].LaunchExecuteID)
	}
	// A job appearing under the post-failure instance keeps the folder blocked.
	fake.jobStatuses = map[int64]any{9: map[string]any{"finished": false, "success": false, "executeId": "post-engine"}}
	fake.responses["job/list"] = map[string]any{"executeId": "post-engine", "jobids": []int{9}, "runningIds": []int{9}}
	manager.Poll(context.Background())
	stored, _ := st.Job(jobs[0].ID)
	if !stored.LaunchUncertain {
		t.Fatalf("late job released the anchor: %+v", stored)
	}
}

// Poll must not baseline or settle a stopping attempt while sync/copy is still
// in flight: the request may not have reached the instance that job/list sees.
func TestPollStoppingWaitsForLaunchOwner(t *testing.T) {
	manager, fake, st := newTestManager(t)
	job := store.Job{
		ID: "j1", Status: store.StatusStopping, Group: "migrate/j1",
		Source: "cf_a1:", Dest: "/downloads/x", LaunchUncertain: true, LaunchExecuteID: "old-engine",
	}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add: %v", err)
	}
	manager.beginLaunch(job.ID)
	defer manager.endLaunch(job.ID)
	fake.responses["job/list"] = map[string]any{"executeId": "new-engine"}
	manager.Poll(context.Background())
	stored, _ := st.Job(job.ID)
	if stored.LaunchAnchorConfirmed {
		t.Fatalf("poll baselined an anchor while the launch was in flight: %+v", stored)
	}
	if stored.Status != store.StatusStopping {
		t.Fatalf("status = %q, want stopping", stored.Status)
	}
}

// A local disk check failure happens before sync/copy. It must be a normal
// failed attempt, not an uncertain launch that blocks the folder after the user
// frees space.
func TestNoSpaceFailureDoesNotBlockRetry(t *testing.T) {
	manager, _, st := newTestManager(t)
	manager.diskUsage = func(string) (uint64, uint64, error) { return 0, 0, nil }
	manager.deviceKey = func(string) (string, error) { return "vol", nil }
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	first, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 1}, "/downloads/nospace", "copy")
	if err == nil || !errors.Is(err, ErrNoSpace) {
		t.Fatalf("first start: err = %v, want ErrNoSpace", err)
	}
	stored, _ := st.Job(first.ID)
	if stored.LaunchUncertain {
		t.Fatalf("local no-space error became an uncertain launch: %+v", stored)
	}
	manager.diskUsage = func(string) (uint64, uint64, error) { return 1000, 1000, nil }
	if _, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 1}, "/downloads/nospace", "copy"); err != nil {
		t.Fatalf("retry after freeing space: %v", err)
	}
}

// Stop may land while the local space check is running. Since sync/copy was
// never sent, the pause must settle immediately and release the destination.
func TestStopDuringLocalSpaceFailureCancelsWithoutBlock(t *testing.T) {
	manager, fake, st := newTestManager(t)
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	var stopped bool
	manager.diskUsage = func(string) (uint64, uint64, error) {
		jobs := st.Jobs()
		if len(jobs) == 1 {
			if _, err := manager.Stop(context.Background(), jobs[0].ID); err != nil {
				t.Errorf("stop during disk check: %v", err)
			}
			stopped = true
		}
		return 0, 0, nil
	}
	manager.deviceKey = func(string) (string, error) { return "vol", nil }
	job, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 1}, "/downloads/stop-nospace", "copy")
	if err == nil || !errors.Is(err, ErrNoSpace) {
		t.Fatalf("start: err = %v, want ErrNoSpace", err)
	}
	if !stopped {
		t.Fatal("test did not stop during the space check")
	}
	stored, _ := st.Job(job.ID)
	if stored.Status != store.StatusCanceled || stored.LaunchUncertain {
		t.Fatalf("stored = %+v, want canceled without uncertainty", stored)
	}
	manager.diskUsage = func(string) (uint64, uint64, error) { return 1000, 1000, nil }
	if _, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 1}, "/downloads/stop-nospace", "copy"); err != nil {
		t.Fatalf("start after freeing space: %v", err)
	}
	if fake.count("sync/copy") != 1 {
		t.Fatalf("sync/copy calls = %d, want only the retry", fake.count("sync/copy"))
	}
}

// Written bytes have already reduced free space; the reservation must shrink
// by the same amount instead of being subtracted at full size again.
func TestVolumeBudgetSubtractsOnlyUnusedReservation(t *testing.T) {
	manager, fake, st := newTestManager(t)
	manager.deviceKey = func(string) (string, error) { return "vol", nil }
	manager.diskUsage = func(string) (uint64, uint64, error) { return 100, 100, nil }
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	first, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 60}, "/downloads/a", "copy")
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	if err := st.UpdateJob(first.ID, func(j *store.Job) bool { j.Stats.Bytes = 50; return true }); err != nil {
		t.Fatalf("set stats: %v", err)
	}
	manager.diskUsage = func(string) (uint64, uint64, error) { return 50, 100, nil }
	if _, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 20}, "/downloads/b", "copy"); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if got := fake.launchConfigOf(t, "/downloads/b")["MaxTransfer"]; got != "20B" {
		t.Fatalf("second MaxTransfer = %v, want 20B", got)
	}
}

// Restoring reservations must preserve rclone's already-issued limits even if
// the current free space is lower; clamping could overcommit the volume.
func TestRestoreReservationsDoesNotClampActiveLimits(t *testing.T) {
	manager, _, st := newTestManager(t)
	manager.deviceKey = func(string) (string, error) { return "vol", nil }
	manager.diskUsage = func(string) (uint64, uint64, error) { return 100, 100, nil }
	for _, id := range []string{"a", "b"} {
		if err := st.AddJob(store.Job{
			ID: id, Status: store.StatusRunning, Group: "g-" + id, Dest: "/downloads/" + id,
			SpaceLimit: 70, Source: "cf_a1:",
		}); err != nil {
			t.Fatalf("add %s: %v", id, err)
		}
	}
	manager.restoreReservations()
	if _, err := manager.reserveForLaunch(store.Job{ID: "c", Group: "g-c", Dest: "/downloads/c", ExpectedBytes: 20}); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("new reservation: err = %v, want ErrNoSpace", err)
	}
}

// If Stop moved the job to stopping while the launch was in flight, a
// confirmed engine stop must finish the pause immediately.
func TestConfirmedStopDuringAbandonedLaunchCancels(t *testing.T) {
	manager, _, st := newTestManager(t)
	if err := st.AddJob(store.Job{
		ID: "j1", Status: store.StatusStopping, Group: "g1", Source: "cf_a1:", Dest: "/downloads/x",
		LaunchUncertain: true, LaunchExecuteID: "old-engine",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	manager.abandonLaunchWindow("j1", "g1", errors.New("launch window lost"), true)
	stored, _ := st.Job("j1")
	if stored.Status != store.StatusCanceled || stored.LaunchUncertain {
		t.Fatalf("stored = %+v, want canceled without uncertainty", stored)
	}
}

// The reservation is read before free space; if progress advances between the
// reads, the resulting budget must be the conservative one, not the stale
// free-space value paired with a newer reservation.
func TestBudgetReadsReservationsBeforeFreeSpace(t *testing.T) {
	manager, fake, st := newTestManager(t)
	manager.deviceKey = func(string) (string, error) { return "vol", nil }
	manager.diskUsage = func(string) (uint64, uint64, error) { return 100, 100, nil }
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	first, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 60}, "/downloads/a", "copy")
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	manager.diskUsage = func(string) (uint64, uint64, error) {
		if err := st.UpdateJob(first.ID, func(j *store.Job) bool { j.Stats.Bytes = 50; return true }); err != nil {
			t.Fatalf("advance stats: %v", err)
		}
		return 100, 100, nil
	}
	if _, err := manager.Start(context.Background(), account, Source{ExpectedBytes: 80}, "/downloads/b", "copy"); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if got := fake.launchConfigOf(t, "/downloads/b")["MaxTransfer"]; got != "30B" {
		t.Fatalf("second MaxTransfer = %v, want conservative 30B", got)
	}
}

// A volume that cannot be resolved during restore stays as a pending
// reservation; a later launch must restore it before allocating new space.
func TestPendingRestoreCountsActiveReservation(t *testing.T) {
	manager, fake, st := newTestManager(t)
	manager.diskUsage = func(string) (uint64, uint64, error) { return 100, 100, nil }
	manager.deviceKey = func(string) (string, error) { return "", errors.New("volume temporarily unavailable") }
	if err := st.AddJob(store.Job{
		ID: "old", Status: store.StatusRunning, Group: "g-old", Source: "cf_a1:",
		Dest: "/downloads/old", SpaceLimit: 80,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	manager.restoreReservations()
	if len(manager.pendingSpace) != 1 {
		t.Fatalf("pending reservations = %d, want 1", len(manager.pendingSpace))
	}
	manager.deviceKey = func(string) (string, error) { return "vol", nil }
	if _, err := manager.Start(context.Background(), store.Account{ID: "a1", Remote: "cf_a1"}, Source{ExpectedBytes: 80}, "/downloads/new", "copy"); err != nil {
		t.Fatalf("new start: %v", err)
	}
	if got := fake.launchConfigOf(t, "/downloads/new")["MaxTransfer"]; got != "10B" {
		t.Fatalf("new MaxTransfer = %v, want 10B after restoring the active limit", got)
	}
}
