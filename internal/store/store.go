// Package store keeps the app's own state: connected accounts and migration
// jobs. Credentials are not stored here: they live in rclone.conf, which is
// the engine's single source of truth.
package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"time"
)

// Job states.
const (
	StatusQueued  = "queued"
	StatusRunning = "running"
	// StatusStopping is a running or queued attempt whose stop was requested
	// but not yet confirmed by the engine. It still owns its destination:
	// the transfer may be writing until stop is confirmed.
	StatusStopping = "stopping"
	// StatusVerifying is a successfully finished transfer whose destination is
	// being compared with the source before the result may become done/partial.
	StatusVerifying = "verifying"
	StatusDone      = "done"
	// StatusPartial means the engine finished, but the destination check found
	// files that are missing or differ. It can be resumed.
	StatusPartial     = "partial"
	StatusFailed      = "failed"
	StatusInterrupted = "interrupted"
	StatusCanceled    = "canceled"
)

// Account statuses.
const (
	AccountStatusUnknown = "unknown"
	AccountStatusOK      = "ok"
	AccountStatusAuth    = "needs-auth"
)

// Account is a configured cloud remote.
type Account struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
	// Login is the provider login shown to the user, e.g. the WebDAV user
	// name. It is empty for providers that expose no login and is simply
	// absent in state files written by older versions.
	Login      string    `json:"login,omitempty"`
	Remote     string    `json:"remote"`
	CreatedAt  time.Time `json:"createdAt"`
	Status     string    `json:"status,omitempty"`
	StatusNote string    `json:"statusNote,omitempty"`
	CheckedAt  time.Time `json:"checkedAt,omitempty"`
}

// Stats mirrors the parts of rclone's core/stats the UI shows.
type Stats struct {
	Bytes          int64   `json:"bytes"`
	TotalBytes     int64   `json:"totalBytes"`
	Speed          float64 `json:"speed"`
	ETA            int64   `json:"eta"`
	Transfers      int64   `json:"transfers"`
	TotalTransfers int64   `json:"totalTransfers"`
	Errors         int64   `json:"errors"`
	ElapsedTime    float64 `json:"elapsedTime"`
}

// CheckResult is a compact summary of operations/check.
type CheckResult struct {
	HashType     string    `json:"hashType"`
	Matched      int       `json:"matched"`
	Differ       int       `json:"differ"`
	MissingOnDst int       `json:"missingOnDst"`
	Broken       int       `json:"broken"`
	CheckedAt    time.Time `json:"checkedAt"`
}

// Job is one migration run.
type Job struct {
	ID        string `json:"id"`
	AccountID string `json:"accountId"`
	// IdempotencyKey is the client key that created this job; empty when the
	// request had none. A retry with the same key returns this job instead of
	// starting a second transfer. The field is absent in state files written
	// by older builds and is not written while empty.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// Source is the rclone srcFs recorded at start: "<remote>:" for the whole
	// disk and for a multi-folder selection, "<remote>:/<path>" for a legacy
	// single folder.
	Source string `json:"source"`
	// SourcePaths lists the cloud folders the user picked, relative to the
	// cloud root and normalised. When it is not empty, selected folders keep
	// their structure inside Dest and Source is "<remote>:". Empty means the
	// legacy behaviour: copy what Source points at.
	SourcePaths []string `json:"sourcePaths,omitempty"`
	// SourceFiles lists individual cloud files the user picked, relative to
	// the cloud root and normalised. Together with SourcePaths it makes Source
	// "<remote>:"; the selected files keep their structure inside Dest.
	SourceFiles     []string `json:"sourceFiles,omitempty"`
	ExcludedFolders []string `json:"excludedFolders,omitempty"`
	Dest            string   `json:"dest"`
	InitialDest     string   `json:"initialDest,omitempty"`
	Mode            string   `json:"mode"`
	// ExpectedBytes is the source volume measured by preflight before the job
	// started. It caps MaxTransfer so one job cannot claim more than it needs;
	// zero (also in state files written by older builds) means "unknown".
	ExpectedBytes int64 `json:"expectedBytes,omitempty"`
	// SpaceLimit is the exact MaxTransfer value given to rclone for this
	// attempt. It is persisted so a restart can restore the remaining write
	// budget without guessing or clamping the engine's existing limit.
	SpaceLimit  int64  `json:"spaceLimit,omitempty"`
	Status      string `json:"status"`
	Group       string `json:"group"`
	RcloneJobID int64  `json:"rcloneJobId"`
	ExecuteID   string `json:"executeId,omitempty"`
	// LaunchUncertain marks an attempt whose engine call was never confirmed:
	// rclone may have accepted sync/copy even though no job id was recorded.
	// While it is set, the record may stand for a live engine job, so a new
	// transfer into the same destination must not start. Older state files do
	// not carry the field and read it as false.
	LaunchUncertain bool `json:"launchUncertain,omitempty"`
	// LaunchExecuteID is the rclone instance that received sync/copy. If the
	// engine later reports another instance, the old request cannot still
	// create a job, so an uncertain launch can be released safely.
	LaunchExecuteID string `json:"launchExecuteId,omitempty"`
	// LaunchAnchorConfirmed is true only after the instance observed *after* a
	// failed launch was persisted. A pre-launch identity is not sufficient to
	// release an uncertain attempt.
	LaunchAnchorConfirmed bool   `json:"launchAnchorConfirmed,omitempty"`
	Error                 string `json:"error,omitempty"`
	ErrorTitle            string `json:"errorTitle,omitempty"`
	ErrorAdvice           string `json:"errorAdvice,omitempty"`
	// ErrorDetail keeps the technical engine reason for logs and local
	// diagnostics. It is never serialised: the API must expose only the short
	// user-facing phrase above.
	ErrorDetail string `json:"-"`
	// BytesBase is kept for reading state written by older builds. Current
	// attempts reset it to zero: progress describes the current attempt only,
	// so a restarted file is not counted twice.
	BytesBase int64 `json:"bytesBase,omitempty"`
	// Resumed stays true after a resumed attempt even though BytesBase is
	// reset to zero: the UI uses it to say "resuming", not "starting", after
	// an app restart. It is not a progress quantity.
	Resumed bool  `json:"resumed,omitempty"`
	Stats   Stats `json:"stats"`
	// Check is the result of an explicit manual check. AutoCheck is the
	// result of the automatic post-transfer check; keeping them separate lets
	// a user run the explicit hash check after an automatic one.
	Check     *CheckResult `json:"check,omitempty"`
	AutoCheck *CheckResult `json:"autoCheck,omitempty"`
	// Warning is a non-fatal result for a job that completed but could not be
	// fully verified (for example a WebDAV remote without hashes).
	Warning      string    `json:"warning,omitempty"`
	Failures     []string  `json:"failures,omitempty"`
	FailureCount int       `json:"failureCount,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	StartedAt    time.Time `json:"startedAt"`
	FinishedAt   time.Time `json:"finishedAt"`
}

type Settings struct {
	// Language is the last language chosen in the UI. It is stored so the
	// server-rendered Umbrel widget can use the same language as the app.
	Language string `json:"language,omitempty"`
}

type state struct {
	Accounts []Account `json:"accounts"`
	Jobs     []Job     `json:"jobs"`
	Settings Settings  `json:"settings,omitempty"`
}

// Store is a tiny JSON-file store guarded by a mutex. It is intentionally
// boring: the workload is a handful of records, and a single writer keeps the
// file consistent.
type Store struct {
	mu   sync.RWMutex
	path string
	st   state
}

// Open loads (or creates) the state file inside dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	s := &Store{path: filepath.Join(dir, "state.json")}
	primaryErr := s.load(s.path)
	if primaryErr == nil {
		return s, nil
	}
	if errors.Is(primaryErr, os.ErrNotExist) {
		// A .bak proves the app had state before, so a missing primary is not
		// an empty store: it may be the first sign of a lost data directory.
		if _, statErr := os.Stat(s.path + ".bak"); errors.Is(statErr, os.ErrNotExist) {
			return s, nil
		}
	}
	// A corrupt state must not brick the app: fall back to the previous good
	// copy, then to an empty state.
	log.Printf("store: state is unreadable (%v), trying backup", primaryErr)
	backupErr := s.load(s.path + ".bak")
	if backupErr != nil {
		log.Printf("store: backup is unreadable too (%v), starting empty", backupErr)
		s.st = state{}
		return s, nil
	}
	// Persist the recovered state right away, so the next start does not read
	// the corrupt file again. The backup is not refreshed from the primary: it
	// is exactly the file that failed to load.
	if saveErr := s.saveLocked(s.st, false); saveErr != nil {
		log.Printf("store: save recovered state: %v", saveErr)
	}
	return s, nil
}

func (s *Store) load(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	next, err := decodeState(raw)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	// The live state is replaced only after the whole file parsed: a failed
	// decode must not leave records half-applied in memory.
	s.st = next
	return nil
}

// decodeState parses a state file into a fresh value. A file is accepted only
// when it is a JSON object carrying at least one known top-level field. An
// empty file, "null" or "{}" is a truncated or zeroed write, not an empty
// store, so it must not be trusted as the current state.
func decodeState(raw []byte) (state, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return state{}, errors.New("state file is empty")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return state{}, err
	}
	_, hasAccounts := fields["accounts"]
	_, hasJobs := fields["jobs"]
	_, hasSettings := fields["settings"]
	if !hasAccounts && !hasJobs && !hasSettings {
		return state{}, errors.New("state file has no accounts, jobs or settings field")
	}
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return state{}, err
	}
	return st, nil
}

// Snapshot returns a copy of the whole state. Slices and pointers are copied
// too, so a caller cannot mutate the live store through the returned value.
func (s *Store) Snapshot() ([]Account, []Job) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	accounts := make([]Account, len(s.st.Accounts))
	copy(accounts, s.st.Accounts)
	jobs := make([]Job, len(s.st.Jobs))
	for i := range s.st.Jobs {
		jobs[i] = cloneJob(s.st.Jobs[i])
	}
	return accounts, jobs
}

// Language returns the saved UI language. Russian is the default for state
// written by older versions and for a fresh installation.
func (s *Store) Language() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.st.Settings.Language == "en" {
		return "en"
	}
	return "ru"
}

// SetLanguage persists the UI language used by the server-rendered widget.
func (s *Store) SetLanguage(language string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.st
	next.Settings.Language = language
	if err := s.saveLocked(next, true); err != nil {
		return err
	}
	s.st = next
	return nil
}

// cloneJob copies the reference fields of a job so the result shares no
// mutable memory with the stored record.
func cloneJob(j Job) Job {
	if j.SourcePaths != nil {
		j.SourcePaths = append([]string(nil), j.SourcePaths...)
	}
	j.ExcludedFolders = append([]string(nil), j.ExcludedFolders...)
	if j.SourceFiles != nil {
		j.SourceFiles = append([]string(nil), j.SourceFiles...)
	}
	if j.Failures != nil {
		j.Failures = append([]string(nil), j.Failures...)
	}
	if j.Check != nil {
		check := *j.Check
		j.Check = &check
	}
	if j.AutoCheck != nil {
		check := *j.AutoCheck
		j.AutoCheck = &check
	}
	return j
}

// Accounts returns all accounts sorted by creation time.
func (s *Store) Accounts() []Account {
	accounts, _ := s.Snapshot()
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].CreatedAt.Before(accounts[j].CreatedAt) })
	return accounts
}

// Account returns one account by id.
func (s *Store) Account(id string) (Account, bool) {
	accounts, _ := s.Snapshot()
	for _, a := range accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// AddAccount stores a new account. The change is built as a new state, saved,
// and only then committed to memory: a failed write leaves the store unchanged.
func (s *Store) AddAccount(a Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	accounts := make([]Account, len(s.st.Accounts)+1)
	copy(accounts, s.st.Accounts)
	accounts[len(s.st.Accounts)] = a
	next := state{Accounts: accounts, Jobs: s.st.Jobs, Settings: s.st.Settings}
	if err := s.saveLocked(next, true); err != nil {
		return err
	}
	s.st = next
	return nil
}

// UpdateAccount mutates one account and persists the change. fn works on a
// copy: when the save fails, the in-memory account keeps its old value.
func (s *Store) UpdateAccount(id string, fn func(*Account) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.st.Accounts {
		if s.st.Accounts[i].ID != id {
			continue
		}
		updated := s.st.Accounts[i]
		if !fn(&updated) {
			return nil
		}
		accounts := make([]Account, len(s.st.Accounts))
		copy(accounts, s.st.Accounts)
		accounts[i] = updated
		next := state{Accounts: accounts, Jobs: s.st.Jobs, Settings: s.st.Settings}
		if err := s.saveLocked(next, true); err != nil {
			return err
		}
		s.st = next
		return nil
	}
	return os.ErrNotExist
}

// DeleteAccount removes an account and returns whether it existed.
func (s *Store) DeleteAccount(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i, a := range s.st.Accounts {
		if a.ID != id {
			continue
		}
		accounts := make([]Account, 0, len(s.st.Accounts)-1)
		accounts = append(accounts, s.st.Accounts[:i]...)
		accounts = append(accounts, s.st.Accounts[i+1:]...)
		next := state{Accounts: accounts, Jobs: s.st.Jobs, Settings: s.st.Settings}
		if err := s.saveLocked(next, true); err != nil {
			return true, err
		}
		s.st = next
		return true, nil
	}
	return false, nil
}

// AddJob stores a new job.
func (s *Store) AddJob(j Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	jobs := make([]Job, 0, len(s.st.Jobs)+1)
	jobs = append(jobs, s.st.Jobs...)
	jobs = append(jobs, j)
	jobs = pruneJobs(jobs)
	next := state{Accounts: s.st.Accounts, Jobs: jobs, Settings: s.st.Settings}
	if err := s.saveLocked(next, true); err != nil {
		return err
	}
	s.st = next
	return nil
}

// maxJobs bounds the stored history so the state file and the API response do
// not grow forever. Active jobs and jobs whose idempotency key is still valid
// are always kept; the state can therefore briefly exceed maxJobs, but a key
// that would still replay can never be silently forgotten.
const maxJobs = 100

// IdempotencyWindow is how long a client idempotency key stays meaningful. The
// job manager replays keys within it and pruning keeps such a job alive for the
// same time, so both must use one value.
const IdempotencyWindow = 24 * time.Hour

// pruneJobs bounds the job history without touching the input slice. A job
// with an unexpired idempotency key survives even when it is the oldest record:
// evicting it would make a retry with the same key start a second transfer.
func pruneJobs(jobs []Job) []Job {
	if len(jobs) <= maxJobs {
		return jobs
	}
	now := time.Now()
	active := make([]Job, 0, len(jobs))
	protected := make([]Job, 0, len(jobs))
	finished := make([]Job, 0, len(jobs))
	for _, job := range jobs {
		switch {
		case job.Status == StatusRunning || job.Status == StatusQueued || job.Status == StatusStopping || job.Status == StatusVerifying:
			active = append(active, job)
		case job.LaunchUncertain:
			// The engine job behind this record may still be alive even though
			// the status looks terminal. Evicting it would drop the only
			// marker that blocks a second writer into the destination.
			active = append(active, job)
		case job.IdempotencyKey != "" && now.Sub(job.CreatedAt) <= IdempotencyWindow:
			protected = append(protected, job)
		default:
			finished = append(finished, job)
		}
	}
	sort.Slice(finished, func(a, b int) bool { return finished[a].CreatedAt.After(finished[b].CreatedAt) })
	keep := maxJobs - len(active) - len(protected)
	if keep < 0 {
		keep = 0
	}
	if len(finished) > keep {
		finished = finished[:keep]
	}
	return append(append(active, protected...), finished...)
}

// Job returns one job by id.
func (s *Store) Job(id string) (Job, bool) {
	jobs := s.Jobs()
	for _, j := range jobs {
		if j.ID == id {
			return j, true
		}
	}
	return Job{}, false
}

// Jobs returns all jobs, newest first.
func (s *Store) Jobs() []Job {
	_, jobs := s.Snapshot()
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].CreatedAt.After(jobs[j].CreatedAt) })
	return jobs
}

// UpdateJob applies fn to the job with id and persists the result when fn
// reports a change. fn works on a deep copy: a failed save leaves the stored
// job untouched.
func (s *Store) UpdateJob(id string, fn func(*Job) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.st.Jobs {
		if s.st.Jobs[i].ID != id {
			continue
		}
		updated := cloneJob(s.st.Jobs[i])
		if !fn(&updated) {
			return nil
		}
		jobs := make([]Job, len(s.st.Jobs))
		copy(jobs, s.st.Jobs)
		jobs[i] = updated
		next := state{Accounts: s.st.Accounts, Jobs: jobs, Settings: s.st.Settings}
		// A stats poll changes only the progress counters. Refreshing .bak on
		// that path would add a second fsync under the store mutex every couple
		// of seconds, so it is skipped when nothing but stats changed.
		if err := s.saveLocked(next, !sameExceptStats(s.st.Jobs[i], updated)); err != nil {
			return err
		}
		s.st = next
		return nil
	}
	return os.ErrNotExist
}

// saveLocked persists st atomically. The caller commits st to memory only when
// this returns nil. backupPrev copies the current primary file to .bak before
// replacing it; stats-only writes pass false (see UpdateJob).
func (s *Store) saveLocked(st state, backupPrev bool) error {
	payload, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	if backupPrev {
		if _, err := os.Stat(s.path); err == nil {
			if err := backupFile(s.path, s.path+".bak"); err != nil {
				log.Printf("store: backup: %v", err)
			}
		}
	}
	if err := writeFileAtomic(s.path, payload); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	if dir, err := os.Open(filepath.Dir(s.path)); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
	return nil
}

// sameExceptStats reports whether updated differs from before only in Stats, or
// not at all. Such saves keep the backup as is: stats polls run every couple of
// seconds and .bak only needs to preserve accounts and job history.
func sameExceptStats(before, after Job) bool {
	before.Stats = Stats{}
	after.Stats = Stats{}
	return reflect.DeepEqual(before, after)
}

// backupFile keeps a copy of the current state, but only when it is a complete
// state file. After a crash the primary may be empty or truncated; copying it
// would destroy the last good backup.
func backupFile(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if _, err := decodeState(data); err != nil {
		return fmt.Errorf("current state is unreadable, keeping the previous backup: %w", err)
	}
	if err := writeFileAtomic(to, data); err != nil {
		return fmt.Errorf("write backup: %w", err)
	}
	return nil
}

// writeFileAtomic replaces path with data through a temporary file in the same
// directory. The data is fsynced before the rename, so a crash leaves either
// the previous complete file or the new one, never a truncated copy.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		os.Remove(tmp)
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(tmp)
		return err
	}
	if err := file.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
