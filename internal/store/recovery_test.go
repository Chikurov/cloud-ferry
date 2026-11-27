package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// seedStore writes two accounts through the public API. The second save rotates
// the backup, so state.json holds a1 and a2 while .bak holds only a1.
func seedStore(t *testing.T) (string, *Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for _, id := range []string{"a1", "a2"} {
		if err := st.AddAccount(Account{ID: id, Name: id, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatalf("add %s: %v", id, err)
		}
	}
	return dir, st
}

func primaryPath(dir string) string { return filepath.Join(dir, "state.json") }
func backupPath(dir string) string  { return filepath.Join(dir, "state.json.bak") }

func writeRaw(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readRaw(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func accountIDs(st *Store) []string {
	accounts := st.Accounts()
	ids := make([]string, len(accounts))
	for i, account := range accounts {
		ids[i] = account.ID
	}
	return ids
}

func wantIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestOpenRecoversFromEmptyPrimary covers the P1 case: an empty state.json used
// to load as a valid empty store, so the first stats poll replaced the last
// good .bak with an empty file.
func TestOpenRecoversFromEmptyPrimary(t *testing.T) {
	dir, _ := seedStore(t)
	writeRaw(t, primaryPath(dir), "")

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := accountIDs(reopened); !wantIDs(got, "a1") {
		t.Fatalf("accounts = %v, want the backup [a1]", got)
	}
	if raw := readRaw(t, primaryPath(dir)); !json.Valid([]byte(raw)) {
		t.Fatalf("primary was not repaired: %q", raw)
	}
	backup := readRaw(t, backupPath(dir))
	if !json.Valid([]byte(backup)) || !strings.Contains(backup, `"id": "a1"`) {
		t.Fatalf("good backup was destroyed by recovery: %q", backup)
	}

	// A later save must keep the backup usable as well.
	if err := reopened.AddAccount(Account{ID: "a3", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("add a3: %v", err)
	}
	backup = readRaw(t, backupPath(dir))
	if !json.Valid([]byte(backup)) || !strings.Contains(backup, `"id": "a1"`) || strings.Contains(backup, `"id": "a3"`) {
		t.Fatalf("backup after next save = %q, want the previous state", backup)
	}
}

// TestOpenRecoversWhenPrimaryIsMissing: a .bak means the app had state before,
// so a deleted primary must not silently start an empty store.
func TestOpenRecoversWhenPrimaryIsMissing(t *testing.T) {
	dir, _ := seedStore(t)
	if err := os.Remove(primaryPath(dir)); err != nil {
		t.Fatalf("remove primary: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := accountIDs(reopened); !wantIDs(got, "a1") {
		t.Fatalf("accounts = %v, want the backup [a1]", got)
	}
	primary := readRaw(t, primaryPath(dir))
	if !json.Valid([]byte(primary)) || !strings.Contains(primary, `"id": "a1"`) {
		t.Fatalf("primary was not recovered: %q", primary)
	}
	if backup := readRaw(t, backupPath(dir)); !json.Valid([]byte(backup)) {
		t.Fatalf("backup was damaged: %q", backup)
	}
}

// TestOpenTreatsZeroedPrimaryAsCorrupt: "{}" and "null" decode successfully into
// a zero state, which is indistinguishable from a truncated write. With a good
// backup present they must be treated as corrupt.
func TestOpenTreatsZeroedPrimaryAsCorrupt(t *testing.T) {
	cases := []struct{ name, body string }{
		{"empty object", "{}"},
		{"null", "null"},
		{"whitespace", " \n\t "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := seedStore(t)
			writeRaw(t, primaryPath(dir), tc.body)

			reopened, err := Open(dir)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if got := accountIDs(reopened); !wantIDs(got, "a1") {
				t.Fatalf("accounts = %v, want [a1] from the backup", got)
			}
		})
	}
}

// TestCorruptPrimaryDoesNotLeakGhostAccounts uses syntactically valid JSON with
// a type error after the accounts array. Decoding straight into the live state
// kept the already decoded account and, when .bak was empty, saved it as
// recovered state.
func TestCorruptPrimaryDoesNotLeakGhostAccounts(t *testing.T) {
	const primary = `{"accounts":[{"id":"ghost","name":"ghost","createdAt":"2026-11-13T20:00:00Z"}],"jobs":{}}`

	cases := []struct {
		name      string
		backup    string
		hasBackup bool
	}{
		{"absent backup", "", false},
		{"empty backup", "", true},
		{"empty object backup", "{}", true},
		{"null backup", "null", true},
		{"partial backup", `{"accounts":[{"id":"partial"`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, primaryPath(dir), primary)
			if tc.hasBackup {
				writeRaw(t, backupPath(dir), tc.backup)
			}

			st, err := Open(dir)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if got := accountIDs(st); len(got) != 0 {
				t.Fatalf("ghost accounts survived a failed load: %v", got)
			}
			if jobs := st.Jobs(); len(jobs) != 0 {
				t.Fatalf("ghost jobs survived a failed load: %+v", jobs)
			}
		})
	}
}

// TestLoadFailureKeepsLiveState checks the commit-after-success rule directly:
// a decode error in the middle of the file must not leave earlier records in
// the state already held by the store.
func TestLoadFailureKeepsLiveState(t *testing.T) {
	dir, st := seedStore(t)
	writeRaw(t, primaryPath(dir), `{"accounts":[{"id":"ghost","createdAt":"2026-11-13T20:00:00Z"}],"jobs":{}}`)

	if err := st.load(primaryPath(dir)); err == nil {
		t.Fatal("load must reject JSON with a type error")
	}
	if got := accountIDs(st); !wantIDs(got, "a1", "a2") {
		t.Fatalf("a failed load changed the live state: %v", got)
	}
}

// TestOpenRejectsCorruptBackupWhenPrimaryIsMissing: no valid copy is left, so
// the store starts empty (as documented) but must not accept partial records
// or rewrite the corrupt backup.
func TestOpenRejectsCorruptBackupWhenPrimaryIsMissing(t *testing.T) {
	cases := []struct{ name, backup string }{
		{"empty", ""},
		{"empty object", "{}"},
		{"null", "null"},
		{"partial", `{"accounts":[{"id":"ghost"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, backupPath(dir), tc.backup)

			st, err := Open(dir)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if got := accountIDs(st); len(got) != 0 {
				t.Fatalf("partial backup was accepted: %v", got)
			}
			if backup := readRaw(t, backupPath(dir)); backup != tc.backup {
				t.Fatalf("unreadable backup was rewritten: %q", backup)
			}
		})
	}
}

// TestSaveKeepsGoodBackupWhenPrimaryIsDamaged makes sure a save triggered while
// the primary is empty or partial cannot copy that damage over the last good
// backup.
func TestSaveKeepsGoodBackupWhenPrimaryIsDamaged(t *testing.T) {
	cases := []struct{ name, body string }{
		{"empty", ""},
		{"partial", `{"accounts":[`},
		{"not json", "{not json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, st := seedStore(t)
			writeRaw(t, primaryPath(dir), tc.body)

			if err := st.AddAccount(Account{ID: "a3", CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatalf("add a3: %v", err)
			}
			backup := readRaw(t, backupPath(dir))
			if !json.Valid([]byte(backup)) || !strings.Contains(backup, `"id": "a1"`) {
				t.Fatalf("save copied the damaged primary into the backup: %q", backup)
			}
			if !strings.Contains(readRaw(t, primaryPath(dir)), `"id": "a3"`) {
				t.Fatal("new state was not written to the primary")
			}
		})
	}
}

// TestSaveRenameFailureKeepsMemoryAndBackup forces the final rename to fail by
// replacing the primary with a directory. The save must report an error, keep
// memory unchanged, clean up its temporary file and leave the backup alone.
func TestSaveRenameFailureKeepsMemoryAndBackup(t *testing.T) {
	dir, st := seedStore(t)
	if err := os.Remove(primaryPath(dir)); err != nil {
		t.Fatalf("remove primary: %v", err)
	}
	if err := os.Mkdir(primaryPath(dir), 0o700); err != nil {
		t.Fatalf("replace primary with a directory: %v", err)
	}

	if err := st.AddAccount(Account{ID: "a3", CreatedAt: time.Now().UTC()}); err == nil {
		t.Fatal("AddAccount must fail when the primary cannot be replaced")
	}
	if got := accountIDs(st); !wantIDs(got, "a1", "a2") {
		t.Fatalf("memory changed after a failed save: %v", got)
	}
	backup := readRaw(t, backupPath(dir))
	if !json.Valid([]byte(backup)) || !strings.Contains(backup, `"id": "a1"`) {
		t.Fatalf("backup was damaged by a failed save: %q", backup)
	}
	if _, err := os.Stat(primaryPath(dir) + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file was left behind: %v", err)
	}
}

// TestBackupFailureDoesNotBlockSave: the backup is a fallback, so failing to
// refresh it must not reject a change the primary can store.
func TestBackupFailureDoesNotBlockSave(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.AddAccount(Account{ID: "a1", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("add a1: %v", err)
	}
	if err := os.Mkdir(backupPath(dir), 0o700); err != nil {
		t.Fatalf("replace backup with a directory: %v", err)
	}

	if err := st.AddAccount(Account{ID: "a2", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("a failed backup must not fail the save: %v", err)
	}
	if got := accountIDs(st); !wantIDs(got, "a1", "a2") {
		t.Fatalf("accounts = %v", got)
	}
	primary := readRaw(t, primaryPath(dir))
	if !json.Valid([]byte(primary)) || !strings.Contains(primary, `"id": "a2"`) {
		t.Fatalf("primary was not written: %q", primary)
	}
	if _, err := os.Stat(backupPath(dir) + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary backup file was left behind: %v", err)
	}
}

// TestStatsOnlySaveDoesNotRefreshBackup keeps the polling path cheap: a stats
// update must not add a second fsync for a fallback that only holds counters,
// while any real change still rotates the backup.
func TestStatsOnlySaveDoesNotRefreshBackup(t *testing.T) {
	dir, st := seedStore(t)
	job := Job{
		ID: "j1", AccountID: "a2", Source: "cf_a2:", Dest: "/downloads/x",
		Mode: "copy", Status: StatusRunning, CreatedAt: time.Now().UTC(),
	}
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add job: %v", err)
	}
	backupBefore := readRaw(t, backupPath(dir))
	if strings.Contains(backupBefore, `"id": "j1"`) {
		t.Fatalf("test setup: backup unexpectedly holds the job: %q", backupBefore)
	}

	if err := st.UpdateJob("j1", func(j *Job) bool {
		j.Stats = Stats{Bytes: 100, TotalBytes: 1000, Speed: 10}
		return true
	}); err != nil {
		t.Fatalf("update stats: %v", err)
	}
	if backup := readRaw(t, backupPath(dir)); backup != backupBefore {
		t.Fatalf("stats-only save rewrote the backup:\nbefore: %q\nafter:  %q", backupBefore, backup)
	}
	if primary := readRaw(t, primaryPath(dir)); !strings.Contains(primary, `"bytes": 100`) {
		t.Fatalf("stats were not written to the primary: %q", primary)
	}

	// A poll that brings identical counters must not refresh the backup either.
	if err := st.UpdateJob("j1", func(*Job) bool { return true }); err != nil {
		t.Fatalf("no-op update: %v", err)
	}
	if backup := readRaw(t, backupPath(dir)); backup != backupBefore {
		t.Fatalf("no-op save rewrote the backup: %q", backup)
	}

	if err := st.UpdateJob("j1", func(j *Job) bool {
		j.Status = StatusDone
		j.Stats.Bytes = 500
		return true
	}); err != nil {
		t.Fatalf("update status: %v", err)
	}
	backup := readRaw(t, backupPath(dir))
	if !json.Valid([]byte(backup)) || !strings.Contains(backup, `"id": "j1"`) || !strings.Contains(backup, `"status": "running"`) {
		t.Fatalf("real change did not rotate the backup: %q", backup)
	}
	primary := readRaw(t, primaryPath(dir))
	if !strings.Contains(primary, `"status": "done"`) || !strings.Contains(primary, `"bytes": 500`) {
		t.Fatalf("primary does not hold the new state: %q", primary)
	}
}
