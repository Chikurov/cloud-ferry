package store

import (
	"fmt"
	"testing"
	"time"
)

// N1: a launch-uncertain record may stand for a live engine job. Evicting it
// as old history would drop the only marker that blocks a second writer into
// its destination.
func TestPruneKeepsLaunchUncertainJob(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour).UTC()
	uncertain := Job{
		ID: "uncertain", Status: StatusFailed, LaunchUncertain: true,
		Dest: "/downloads/x", CreatedAt: old,
	}
	if err := st.AddJob(uncertain); err != nil {
		t.Fatalf("add uncertain job: %v", err)
	}
	for i := 0; i < maxJobs+5; i++ {
		if err := st.AddJob(Job{
			ID: fmt.Sprintf("done-%03d", i), Status: StatusDone,
			Dest: "/downloads/y", CreatedAt: old.Add(time.Duration(i+1) * time.Minute),
		}); err != nil {
			t.Fatalf("add done job %d: %v", i, err)
		}
	}

	if _, ok := st.Job("uncertain"); !ok {
		t.Fatal("the launch-uncertain job was evicted from the history")
	}
	jobs := st.Jobs()
	if len(jobs) != maxJobs {
		t.Fatalf("jobs = %d, want %d (uncertain + newest finished)", len(jobs), maxJobs)
	}
	if _, ok := st.Job("done-000"); ok {
		t.Fatal("the oldest finished job was not evicted")
	}
}

// N1: once the uncertainty is resolved, the record is ordinary history again
// and may be evicted.
func TestPruneEvictsResolvedUncertainJob(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour).UTC()
	if err := st.AddJob(Job{
		ID: "resolved", Status: StatusFailed, LaunchUncertain: false,
		Dest: "/downloads/x", CreatedAt: old,
	}); err != nil {
		t.Fatalf("add resolved job: %v", err)
	}
	for i := 0; i < maxJobs; i++ {
		if err := st.AddJob(Job{
			ID: fmt.Sprintf("new-%03d", i), Status: StatusDone,
			Dest: "/downloads/y", CreatedAt: old.Add(time.Duration(i+1) * time.Minute),
		}); err != nil {
			t.Fatalf("add done job %d: %v", i, err)
		}
	}
	if _, ok := st.Job("resolved"); ok {
		t.Fatal("a resolved old job should be evicted as history")
	}
}
