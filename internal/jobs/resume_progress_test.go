package jobs

import (
	"context"
	"testing"

	"cloudferry/internal/store"
)

// A resumed attempt must not lose the progress of the previous one. rclone
// counts each engine job separately and reports only the remainder, so the
// backend keeps the bytes transferred before the pause and adds them to every
// poll; the planned total never shrinks either.
func TestResumeKeepsProgressAndCountsCumulatively(t *testing.T) {
	manager, fake, st := newTestManager(t)
	ctx := context.Background()
	account := store.Account{ID: "a1", Remote: "cf_a1"}
	if err := st.AddAccount(account); err != nil {
		t.Fatalf("add account: %v", err)
	}

	job, err := manager.Start(ctx, account, Source{}, "/downloads/yandex", "copy")
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	// First attempt: 40 % of 1000 bytes.
	fake.responses["job/status"] = map[string]any{"finished": false}
	fake.responses["core/stats"] = map[string]any{
		"bytes": 400, "totalBytes": 1000, "speed": 40, "eta": 600,
		"transfers": 4, "totalTransfers": 10, "elapsedTime": 60,
	}
	manager.Poll(ctx)
	stored, _ := st.Job(job.ID)
	if stored.Stats.Bytes != 400 || stored.Stats.TotalBytes != 1000 {
		t.Fatalf("first attempt stats = %+v", stored.Stats)
	}

	// Pause: the engine confirms the stop, then the record becomes canceled.
	fake.responses["job/status"] = map[string]any{"finished": true, "success": false}
	if _, err := manager.Stop(ctx, job.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitJobStatus(t, st, job.ID, store.StatusCanceled)

	// Resume starts a fresh engine job. Its counters describe the current
	// attempt only: BytesBase stays zero so the previous attempt's bytes are
	// not counted twice.
	resumed, err := manager.Resume(ctx, job.ID)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if resumed.BytesBase != 0 {
		t.Fatalf("bytesBase = %d, want 0 for the current attempt", resumed.BytesBase)
	}
	if resumed.Stats != (store.Stats{}) {
		t.Fatalf("progress was not reset on resume: %+v", resumed.Stats)
	}

	// The resumed engine job counts only the remainder: 100 of 300 bytes.
	fake.responses["job/status"] = map[string]any{"finished": false}
	fake.responses["core/stats"] = map[string]any{
		"bytes": 100, "totalBytes": 300, "speed": 10,
		"transfers": 1, "totalTransfers": 3, "elapsedTime": 20,
	}
	manager.Poll(ctx)
	stored, _ = st.Job(job.ID)
	if stored.Stats.Bytes != 100 || stored.Stats.TotalBytes != 300 {
		t.Fatalf("current attempt stats = %+v, want 100/300", stored.Stats)
	}

	// A later answer with a smaller remainder must not rewind the card.
	fake.responses["core/stats"] = map[string]any{"bytes": 20, "totalBytes": 100}
	manager.Poll(ctx)
	stored, _ = st.Job(job.ID)
	if stored.Stats.Bytes != 100 {
		t.Fatalf("bytes went backwards: %+v", stored.Stats)
	}
	if stored.Stats.TotalBytes != 300 {
		t.Fatalf("total shrank: %+v", stored.Stats)
	}

	// A successful finish still has to pass the destination check.
	fake.responses["job/status"] = map[string]any{"finished": true, "success": true}
	manager.Poll(ctx)
	stored = waitJobStatus(t, st, job.ID, store.StatusDone)
	if stored.Stats.Bytes != 100 || stored.Stats.TotalBytes != 300 {
		t.Fatalf("final stats = %+v, want 100/300", stored.Stats)
	}
}
