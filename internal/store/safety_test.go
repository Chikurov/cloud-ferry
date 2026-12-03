package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// expectedBytes is a backward-compatible extension: a new job persists it and
// a state file written before the field existed still loads with zero.
func TestJobExpectedBytesRoundTripAndLegacyState(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	job := Job{
		ID: "j1", Status: StatusPartial, Source: "cf_a1:", Dest: "/downloads/x",
		ExpectedBytes: 1234, CreatedAt: time.Now().UTC(),
	}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add job: %v", err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	stored, ok := reopened.Job("j1")
	if !ok {
		t.Fatal("job not loaded")
	}
	if stored.ExpectedBytes != 1234 || stored.Status != StatusPartial {
		t.Fatalf("job = %+v, want expectedBytes 1234 and partial", stored)
	}

	legacyDir := t.TempDir()
	legacy := `{"accounts":[],"jobs":[{"id":"old","source":"cf_a1:","dest":"/downloads/old","status":"done","mode":"copy"}]}`
	if err := os.WriteFile(filepath.Join(legacyDir, "state.json"), []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	legacyStore, err := Open(legacyDir)
	if err != nil {
		t.Fatalf("open legacy state: %v", err)
	}
	old, ok := legacyStore.Job("old")
	if !ok {
		t.Fatal("legacy job not loaded")
	}
	if old.ExpectedBytes != 0 {
		t.Fatalf("legacy expectedBytes = %d, want 0", old.ExpectedBytes)
	}
}

// A stopping job is still an active writer: pruning must never drop it.
func TestPruneKeepsStoppingJob(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	now := time.Now()
	for i := 0; i < maxJobs; i++ {
		if err := st.AddJob(Job{
			ID:     "done-" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
			Status: StatusDone, CreatedAt: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("add done job: %v", err)
		}
	}
	if err := st.AddJob(Job{ID: "stopping", Status: StatusStopping, CreatedAt: now}); err != nil {
		t.Fatalf("add stopping job: %v", err)
	}
	if _, ok := st.Job("stopping"); !ok {
		t.Fatal("stopping job was pruned")
	}
	if jobs := st.Jobs(); len(jobs) != maxJobs {
		t.Fatalf("jobs = %d, want %d", len(jobs), maxJobs)
	}
}
