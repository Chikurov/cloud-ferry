// Package jobs turns rclone's async operations into persisted, pollable jobs.
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"cloudferry/internal/disk"
	"cloudferry/internal/humanize"
	"cloudferry/internal/rc"
	"cloudferry/internal/store"
)

// maxStoredFailures caps the per-file error list kept in the state file; the
// total count is still reported.
const maxStoredFailures = 200

const maxStatusFailures = 3

// maxPollBackoff caps the pause between polls while rclone is unreachable.
const maxPollBackoff = 30 * time.Second

// ErrConflict means the job is in a state that does not allow the action.
var ErrConflict = errors.New("job state conflict")

// ErrInvalidMode means the caller asked for a transfer mode other than copy.
// Copy is the only mode: it adds files and never deletes the cloud or the
// destination.
var ErrInvalidMode = errors.New("unknown transfer mode")

// ErrIdempotencyConflict means an idempotency key was reused for a different
// request. The key names one operation, so replaying a request with another
// source, destination or mode would answer with a job that does the wrong
// transfer.
var ErrIdempotencyConflict = errors.New("idempotency key reused for a different request")

// ErrLaunchUncertain means an earlier attempt may still have an engine job:
// sync/copy did not answer, so neither its job id nor its absence is known.
// Starting another transfer would risk two writers in one destination, so the
// attempt must be confirmed stopped (or resolved) before anything new starts.
var ErrLaunchUncertain = errors.New("previous transfer launch was not confirmed stopped")

// idempotencyWindow is how long a key remembers its job. A retry after the
// window is treated as a new request: the client clearly no longer waits for
// the first answer, and forgetting old keys keeps a reused token harmless. The
// store prunes by the same window, so a key that can still be replayed is never
// evicted from the history.
const idempotencyWindow = store.IdempotencyWindow

// errJobNotQueued means Stop canceled the record before the transfer started;
// nothing was launched.
var errJobNotQueued = errors.New("job is no longer queued")

// errLaunchWindowLost means the record changed while the engine was starting.
// The fresh engine job has already been stopped when this is returned.
var errLaunchWindowLost = errors.New("job changed while its transfer was starting")

// ErrSourceNotFound means a selected cloud folder does not exist or is not a
// directory. It is a user mistake, not an outage, so the HTTP layer answers 400.
var ErrSourceNotFound = errors.New("cloud source not found")

// SourceNotFoundError names the folder that failed verification.
type SourceNotFoundError struct {
	Path string
}

func (e *SourceNotFoundError) Error() string { return "cloud source not found: " + e.Path }

func (e *SourceNotFoundError) Unwrap() error { return ErrSourceNotFound }

// ErrSourceFileNotFound means a selected cloud file does not exist or is a
// folder. Like a missing folder it is a user mistake, so the HTTP layer answers
// 400.
var ErrSourceFileNotFound = errors.New("cloud source file not found")

// SourceFileError names the selected file that failed verification. IsDir is
// true when the path exists but is a folder, so the UI can explain the mix-up.
type SourceFileError struct {
	Path  string
	IsDir bool
}

func (e *SourceFileError) Error() string {
	if e.IsDir {
		return "cloud source is a folder, not a file: " + e.Path
	}
	return "cloud source file not found: " + e.Path
}

func (e *SourceFileError) Unwrap() error { return ErrSourceFileNotFound }

// Source is the cloud side of a job. Path is one legacy folder whose contents
// go straight into Dest. Paths is the multi-folder selection whose structure is
// preserved inside Dest; Files lists individual files picked alongside the
// folders. Paths and Files win over Path when set.
type Source struct {
	Path     string
	Paths    []string
	Files    []string
	Excluded []string
}

// selectedPaths returns the cloud folders that need verification.
func selectedPaths(src Source) []string {
	if len(src.Paths) > 0 {
		return src.Paths
	}
	if src.Path != "" {
		return []string{strings.TrimPrefix(src.Path, "/")}
	}
	return nil
}

// includeEscaper lists the rclone glob metacharacters that must be escaped in
// a literal folder name. {@code "{"} and {@code "}"} are included because
// rclone treats them as pattern delimiters.
const includeEscaper = `\*?[]{}`

// escapeIncludeRule escapes a literal path for use inside an rclone include
// rule. Only the reserved glob characters are escaped: an escaped path stays a
// literal, so a folder named "a*b" selects exactly that folder.
func escapeIncludeRule(p string) string {
	var b strings.Builder
	b.Grow(len(p) + 8)
	for _, r := range p {
		if strings.ContainsRune(includeEscaper, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// IncludeRules returns the rclone include rules that select every path and its
// subtree. A leading slash makes rclone emit directory rules for the ancestors,
// so it prunes unrelated folders instead of walking the whole disk.
func IncludeRules(paths []string) []string {
	rules := make([]string, 0, len(paths))
	for _, p := range paths {
		rules = append(rules, "/"+escapeIncludeRule(p)+"/**")
	}
	return rules
}

// FileIncludeRules returns the rclone include rules that select exactly the
// given files. A rule without a trailing "/**" matches one file rather than its
// subtree, so a selected file does not pull in a same-named folder. The leading
// slash keeps the match relative to the cloud root, as with folder rules.
func FileIncludeRules(files []string) []string {
	rules := make([]string, 0, len(files))
	for _, f := range files {
		rules = append(rules, "/"+escapeIncludeRule(f))
	}
	return rules
}

// SourceFS returns the rclone srcFs for a source and, for a folder or file
// selection, the _filter block that restricts the transfer to it.
func SourceFS(remote string, src Source) (string, map[string]any) {
	if len(src.Excluded) > 0 {
		return remote + ":", map[string]any{"ExcludeRule": IncludeRules(src.Excluded)}
	}
	if len(src.Paths) > 0 || len(src.Files) > 0 {
		rules := make([]string, 0, len(src.Paths)+len(src.Files))
		rules = append(rules, IncludeRules(src.Paths)...)
		rules = append(rules, FileIncludeRules(src.Files)...)
		return remote + ":", map[string]any{"IncludeRule": rules}
	}
	if src.Path != "" {
		return remote + ":/" + strings.TrimPrefix(src.Path, "/"), nil
	}
	return remote + ":", nil
}

// VerifySources checks that every selected cloud path exists and has the
// expected type before a transfer starts: folders must be directories and files
// must be files. A missing or mistyped selection is ErrSourceNotFound or
// ErrSourceFileNotFound (and names the path); anything else is an rclone
// failure the caller must report as an outage rather than a bad request.
func VerifySources(ctx context.Context, caller Caller, remote string, src Source) error {
	for _, p := range selectedPaths(src) {
		if err := verifySource(ctx, caller, remote, p, true); err != nil {
			return err
		}
	}
	for _, p := range src.Files {
		if err := verifySource(ctx, caller, remote, p, false); err != nil {
			return err
		}
	}
	return nil
}

// verifySource asks rclone's operations/stat about one path. wantDir selects
// whether the path must be a folder or a file.
func verifySource(ctx context.Context, caller Caller, remote, p string, wantDir bool) error {
	var out struct {
		Item *struct {
			IsDir bool `json:"IsDir"`
		} `json:"item"`
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := caller.Call(callCtx, "operations/stat", map[string]any{"fs": remote + ":", "remote": p}, &out)
	cancel()
	notFound := func() error {
		if wantDir {
			return &SourceNotFoundError{Path: p}
		}
		return &SourceFileError{Path: p}
	}
	if err != nil {
		if IsMissingSource(err) {
			return notFound()
		}
		return fmt.Errorf("verify %s: %w", p, err)
	}
	if out.Item == nil {
		return notFound()
	}
	if wantDir && !out.Item.IsDir {
		return notFound()
	}
	if !wantDir && out.Item.IsDir {
		return &SourceFileError{Path: p, IsDir: true}
	}
	return nil
}

// IsMissingSource reports whether an rclone error means "there is no such
// folder", as opposed to an auth or network failure. The HTTP layer uses it to
// tell a missing cloud folder from an outage when it sizes folders for the UI.
func IsMissingSource(err error) bool {
	var apiErr *rc.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Status == http.StatusNotFound {
		return true
	}
	body := strings.ToLower(apiErr.Body)
	for _, marker := range []string{"not found", "does not exist", "no such file"} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

// isMissingJob reports whether rclone answered that the engine job does not
// exist. Only such an answer proves the transfer is gone: a transport failure
// or another rc error means the job may still be running.
func isMissingJob(err error) bool {
	var apiErr *rc.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Status == http.StatusNotFound {
		return true
	}
	body := strings.ToLower(apiErr.Body)
	for _, marker := range []string{"couldn't find job", "job not found", "no such job"} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

// sourceForJob reconstructs the cloud source of a stored job, including jobs
// written by older builds that only have Source.
func sourceForJob(job store.Job) Source {
	if len(job.ExcludedFolders) > 0 {
		return Source{Excluded: slices.Clone(job.ExcludedFolders)}
	}
	if len(job.SourcePaths) > 0 || len(job.SourceFiles) > 0 {
		return Source{
			Paths: append([]string(nil), job.SourcePaths...),
			Files: append([]string(nil), job.SourceFiles...),
		}
	}
	_, rest, ok := strings.Cut(job.Source, ":")
	if !ok {
		return Source{}
	}
	rest = strings.TrimPrefix(rest, "/")
	if rest == "" {
		return Source{}
	}
	return Source{Path: rest}
}

// remoteOf returns the rclone remote name ("cf_abc") of a recorded srcFs.
func remoteOf(source string) string {
	if i := strings.Index(source, ":"); i > 0 {
		return source[:i]
	}
	return source
}

// destOverlapsActive reports whether a new destination and an active one are
// the same folder or one contains the other. The nesting is checked in both
// directions: a transfer into a parent tree also writes over the active one.
func destOverlapsActive(dst, active string) bool {
	dst, active = path.Clean(dst), path.Clean(active)
	if dst == active {
		return true
	}
	return strings.HasPrefix(dst, active+"/") || strings.HasPrefix(active, dst+"/")
}

// Caller is the subset of the rclone client the manager needs.
type Caller interface {
	Call(ctx context.Context, method string, in, out any) error
}

// Options tunes the transfer defaults passed to rclone.
type Options struct {
	Transfers int
	Checkers  int
	TpsLimit  int
	PollEvery time.Duration
	// StatusErrorGrace is how long a running job may keep answering rclone
	// errors before it is treated as lost. Without it an engine that answers
	// errors for ever would leave the job "running" in the UI indefinitely.
	StatusErrorGrace time.Duration
}

func (o Options) withDefaults() Options {
	if o.Transfers <= 0 {
		o.Transfers = 8
	}
	if o.Checkers <= 0 {
		o.Checkers = 16
	}
	if o.TpsLimit <= 0 {
		o.TpsLimit = 20
	}
	if o.PollEvery <= 0 {
		o.PollEvery = 2 * time.Second
	}
	if o.StatusErrorGrace <= 0 {
		o.StatusErrorGrace = 2 * time.Minute
	}
	return o
}

// Manager starts jobs, polls rclone and keeps store.Job records up to date.
type Manager struct {
	store *store.Store
	rc    Caller
	opts  Options

	statusErrorSince map[string]time.Time
	// checking holds the jobs whose check is running right now, so two clicks
	// cannot start two expensive comparisons of the same tree.
	checking map[string]struct{}

	createMu     sync.Mutex
	mu           sync.Mutex
	statusErrors map[string]int
	// launching holds the records whose sync/copy call is in flight right now.
	// A replay of such a queued record is safe: the first request owns it. A
	// queued record that is uncertain but not launching is an abandoned launch
	// window, and a replay would lie about a download that cannot run.
	launching map[string]struct{}
}

// NewManager wires a manager. Call Recover once at startup.
func NewManager(st *store.Store, client Caller, opts Options) *Manager {
	return &Manager{
		store:            st,
		rc:               client,
		opts:             opts.withDefaults(),
		statusErrors:     map[string]int{},
		statusErrorSince: map[string]time.Time{},
		checking:         map[string]struct{}{},
		launching:        map[string]struct{}{},
	}
}

func (m *Manager) beginLaunch(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.launching == nil {
		m.launching = map[string]struct{}{}
	}
	m.launching[id] = struct{}{}
}

func (m *Manager) endLaunch(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.launching, id)
}

func (m *Manager) isLaunching(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.launching[id]
	return ok
}

// Recover reconciles jobs that were running when the process died. A job whose
// rclone counterpart still runs is reattached; a job that finished while the
// app was down is finalised with its real result; everything else is marked
// interrupted so the user can continue it.
func (m *Manager) Recover() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	for _, job := range m.store.Jobs() {
		groupStopped := false
		// A launch that was never confirmed may have left an engine job
		// behind. Stop the whole attempt group first: only a confirmed stop
		// makes the record safe to retry. A store or engine failure on one
		// record must not leave the rest of the history unreconciled.
		if job.LaunchUncertain && job.RcloneJobID == 0 {
			if err := m.stopGroup(ctx, job.Group); err != nil {
				log.Printf("jobs: recover %s: cannot confirm the group is stopped: %v", job.ID, err)
				if job.Status == store.StatusQueued {
					m.markInterrupted(job, "Приложение перезапустилось во время запуска скачивания.")
				}
				continue
			}
			groupStopped = true
			if _, err := m.clearLaunchUncertain(job.ID, job.Group); err != nil {
				log.Printf("jobs: recover %s: clear launch uncertainty: %v", job.ID, err)
				continue
			}
			job.LaunchUncertain = false
		}

		switch job.Status {
		case store.StatusQueued:
			// A queued record from an older build carries no launch marker, so
			// an engine job may exist even here. Stop the attempt group before
			// declaring that nothing was launched.
			if !groupStopped {
				if err := m.stopGroup(ctx, job.Group); err != nil {
					log.Printf("jobs: recover %s: cannot confirm no transfer was launched: %v", job.ID, err)
					if markErr := m.markLaunchUncertain(job.ID, job.Group); markErr != nil {
						log.Printf("jobs: recover %s: mark launch uncertain: %v", job.ID, markErr)
					}
					m.markInterrupted(job, "Приложение перезапустилось во время запуска скачивания.")
					continue
				}
			}
			m.markInterrupted(job, "Приложение перезапустилось до начала скачивания.")
		case store.StatusRunning:
			status, err := m.statusOf(ctx, job)
			switch {
			case errors.Is(err, errNoRcloneJob):
				m.markInterrupted(job, "Приложение перезапустилось во время скачивания.")
			case rc.IsUnavailable(err):
				// rclone is not reachable yet, so the transfer may still be
				// running. Keep the record and let Poll reconcile it: the
				// engine socket may simply not be ready at startup.
				log.Printf("jobs: recover %s: rclone is unavailable (%v), leaving it running", job.ID, err)
			case err != nil:
				// rclone answered, but not with this job's status. That is not
				// proof the transfer is gone (it may be alive), so do not
				// declare it dead without confirmation; Poll keeps checking.
				log.Printf("jobs: recover %s: rclone answered with %v, leaving it running", job.ID, err)
			case !sameTransfer(job, status):
				m.markInterrupted(job, "Приложение перезапустилось во время скачивания.")
			case status.Finished:
				// rclone finished while the app was down: write the real
				// result instead of pretending the transfer was interrupted.
				m.finalize(job, status)
			}
		}
	}
	return nil
}

// rcloneStatus is the subset of rclone's job/status the manager needs.
type rcloneStatus struct {
	Finished  bool            `json:"finished"`
	Success   bool            `json:"success"`
	Error     string          `json:"error"`
	ExecuteID string          `json:"executeId"`
	Output    json.RawMessage `json:"output"`
}

// payloadErrorCaller is implemented by rc clients that can call methods whose
// "error" field is payload, not a transport failure.
type payloadErrorCaller interface {
	CallWithPayloadError(ctx context.Context, method string, in, out any) error
}

// streamCaller is implemented by rc clients that can decode a large response
// field by field. Check uses it to count the match list without buffering it.
type streamCaller interface {
	StreamCall(ctx context.Context, method string, in any, handle rc.StreamHandler) error
}

// errNoRcloneJob marks a stored job that has no engine job behind it.
var errNoRcloneJob = errors.New("job has no rclone job id")

// statusOf asks rclone about the engine job recorded on job.
func (m *Manager) statusOf(ctx context.Context, job store.Job) (rcloneStatus, error) {
	if job.RcloneJobID == 0 {
		return rcloneStatus{}, errNoRcloneJob
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var status rcloneStatus
	// job/status reports a finished-but-failed transfer with success=false and
	// a top-level "error" string. That error is the result of the transfer, not
	// a failed rc call, so it must land in the status payload.
	caller, ok := m.rc.(payloadErrorCaller)
	if !ok {
		err := m.rc.Call(callCtx, "job/status", map[string]any{"jobid": job.RcloneJobID}, &status)
		return status, err
	}
	err := caller.CallWithPayloadError(callCtx, "job/status", map[string]any{"jobid": job.RcloneJobID}, &status)
	return status, err
}

// sameTransfer reports whether an engine status answer belongs to job's own
// transfer rather than to a reused job id from a restarted rclone.
func sameTransfer(job store.Job, status rcloneStatus) bool {
	return job.ExecuteID == "" || status.ExecuteID == "" || status.ExecuteID == job.ExecuteID
}

// oldJobAlive reports whether the rclone job behind job is still running and
// belongs to this record (same executeId). A non-nil error means the engine
// could not prove the transfer is gone, so Resume must not start a second one.
func (m *Manager) oldJobAlive(ctx context.Context, job store.Job) (bool, error) {
	if job.RcloneJobID == 0 {
		return false, nil
	}
	status, err := m.statusOf(ctx, job)
	if err != nil {
		if rc.IsUnavailable(err) || !isMissingJob(err) {
			return false, err
		}
		// rclone answered and no longer knows the job: resuming is safe.
		return false, nil
	}
	return !status.Finished && sameTransfer(job, status), nil
}

// createSerialized runs fn while holding the creation mutex. Job creation is
// serialized so a check and the write it guards cannot interleave: concurrent
// requests either see each other's job or are ordered by the lock.
func (m *Manager) createSerialized(fn func() error) error {
	m.createMu.Lock()
	defer m.createMu.Unlock()
	return fn()
}

// activeDestConflict reports ErrConflict when another queued or running job
// already writes into an overlapping tree. An attempt whose launch was never
// confirmed also blocks the tree: its engine job may still be writing even
// though the record looks terminal.
func (m *Manager) activeDestConflict(dst string) error {
	for _, existing := range m.store.Jobs() {
		if !destOverlapsActive(dst, existing.Dest) {
			continue
		}
		if existing.Status == store.StatusRunning || existing.Status == store.StatusQueued {
			return ErrConflict
		}
		if existing.LaunchUncertain {
			return ErrLaunchUncertain
		}
	}
	return nil
}

// claimDest reserves a destination for one transfer. It reports ErrConflict
// when another queued or running job already writes into an overlapping tree.
// The check and reserve run under createSerialized, so a concurrent Start or
// Resume cannot pass the same check: the winner is persisted before the loser
// looks.
func (m *Manager) claimDest(dst string, reserve func() error) error {
	return m.createSerialized(func() error {
		if err := m.activeDestConflict(dst); err != nil {
			return err
		}
		return reserve()
	})
}

// sameSource reports whether two cloud selections pick the same items.
func sameSource(a, b Source) bool {
	return a.Path == b.Path && slices.Equal(a.Paths, b.Paths) && slices.Equal(a.Files, b.Files) && slices.Equal(a.Excluded, b.Excluded)
}

// idempotentJob finds the job a key already stands for. A job older than
// idempotencyWindow does not count: its key is forgotten and may be used again.
// A known key with another account, source, destination or mode is
// ErrIdempotencyConflict, because it cannot answer the current request.
func (m *Manager) idempotentJob(accountID string, src Source, dstPath, mode, key string) (store.Job, error) {
	now := time.Now()
	for _, existing := range m.store.Jobs() {
		if existing.IdempotencyKey != key || existing.AccountID != accountID {
			continue
		}
		if now.Sub(existing.CreatedAt) > idempotencyWindow {
			continue
		}
		createdDest := existing.InitialDest
		if createdDest == "" {
			createdDest = existing.Dest
		}
		if createdDest != dstPath || existing.Mode != mode || !sameSource(sourceForJob(existing), src) {
			return store.Job{}, ErrIdempotencyConflict
		}
		if existing.LaunchUncertain &&
			existing.Status != store.StatusRunning &&
			!(existing.Status == store.StatusQueued && m.isLaunching(existing.ID)) {
			// The attempt may still have a live engine job, or the launch
			// window was lost and the record could not be settled. Answering
			// with the queued record would claim a download that may never
			// run; starting another one could write twice into the same
			// folder. A record whose own sync/copy call is still in flight is
			// the one exception: the replay names the attempt already running.
			return store.Job{}, ErrLaunchUncertain
		}
		if existing.Status == store.StatusQueued || existing.Status == store.StatusRunning {
			// The attempt is active: the key replays it as before.
			return existing, nil
		}
		if unreplayable(existing) {
			// The transfer never started: a failed launch or a stop before the
			// engine call left no result to replay. The retry must try again.
			continue
		}
		return existing, nil
	}
	return store.Job{}, nil
}

// unreplayable reports whether a stored job with an idempotency key never
// produced a transfer. Answering a retry with such a record would claim a
// download that never happened. An interrupted record without an engine id is
// the same case: Recover confirms that the attempt group is stopped before it
// writes that status, so a retry may start the download from scratch. A record
// with LaunchUncertain is different: its engine may still be alive, so callers
// must resolve it instead of replaying or restarting.
func unreplayable(job store.Job) bool {
	if job.RcloneJobID != 0 || job.LaunchUncertain {
		return false
	}
	switch job.Status {
	case store.StatusFailed, store.StatusCanceled, store.StatusInterrupted:
		return true
	}
	return false
}

// Start records the job before launching rclone: if the process dies between
// the two steps, Recover can still see it. Creation is serialized so two
// requests can never start transfers into the same tree. Selected cloud folders
// are verified before anything is persisted or launched.
func (m *Manager) Start(ctx context.Context, account store.Account, src Source, dstPath, mode string) (store.Job, error) {
	job, _, err := m.StartIdempotent(ctx, account, src, dstPath, mode, "")
	return job, err
}

// StartIdempotent is Start with an optional client key that makes the request
// repeatable. When a job already exists for the same account, key and request
// (source, destination, mode) within idempotencyWindow, it is returned with
// replayed set and nothing is launched. The key is resolved before the cloud is
// touched, so a retry answers even while the source is unreachable. An empty
// key keeps plain Start behaviour.
func (m *Manager) StartIdempotent(ctx context.Context, account store.Account, src Source, dstPath, mode, key string) (job store.Job, replayed bool, err error) {
	if mode != "copy" {
		return store.Job{}, false, ErrInvalidMode
	}
	if key != "" {
		existing, err := m.idempotentJob(account.ID, src, dstPath, mode, key)
		if err != nil {
			return store.Job{}, false, err
		}
		if existing.ID != "" {
			return existing, true, nil
		}
	}
	if err := VerifySources(ctx, m.rc, account.Remote, src); err != nil {
		return store.Job{}, false, err
	}

	id, err := newID()
	if err != nil {
		return store.Job{}, false, err
	}
	source, _ := SourceFS(account.Remote, src)

	job = store.Job{
		ID:              id,
		AccountID:       account.ID,
		IdempotencyKey:  key,
		ExcludedFolders: slices.Clone(src.Excluded),
		Source:          source,
		Dest:            dstPath,
		Mode:            mode,
		Status:          store.StatusQueued,
		Group:           newGroup(id),
		CreatedAt:       time.Now().UTC(),
	}
	if len(src.Paths) > 0 {
		job.SourcePaths = append([]string(nil), src.Paths...)
	}
	if len(src.Files) > 0 {
		job.SourceFiles = append([]string(nil), src.Files...)
	}

	var replay store.Job
	err = m.createSerialized(func() error {
		if key != "" {
			// Repeat the lookup under the lock: the first one ran before the
			// cloud check and a concurrent request may have registered the key
			// since. This lookup decides, so two requests with one key create
			// one job: the loser waits here and finds the winner's record.
			existing, err := m.idempotentJob(account.ID, src, dstPath, mode, key)
			if err != nil {
				return err
			}
			if existing.ID != "" {
				replay = existing
				return nil
			}
		}
		if err := m.activeDestConflict(dstPath); err != nil {
			return err
		}
		return m.store.AddJob(job)
	})
	if err != nil {
		return store.Job{}, false, err
	}
	if replay.ID != "" {
		return replay, true, nil
	}

	if err := m.launchQueued(ctx, job); err != nil {
		switch {
		case errors.Is(err, errJobNotQueued):
			// Stop canceled the record before the transfer began. Answer with
			// the stored record instead of starting a download nobody waits for.
			updated, _ := m.store.Job(job.ID)
			return updated, false, nil
		case errors.Is(err, errLaunchWindowLost):
			return store.Job{}, false, err
		default:
			// launchQueued already stored the launch result, including the
			// launch-uncertain marker when the engine could not be stopped.
			return job, false, err
		}
	}

	updated, _ := m.store.Job(job.ID)
	return updated, false, nil
}

// Resume continues an interrupted or failed job. It refuses to touch a job that
// is already running: that would create a second transfer into the same folder.
func (m *Manager) Resume(ctx context.Context, id string) (store.Job, error) {
	return m.ResumeTo(ctx, id, "")
}

// ResumeTo changes the destination only when a new copy attempt is claimed.
func (m *Manager) ResumeTo(ctx context.Context, id, destination string) (store.Job, error) {
	if !m.claimCheck(id) {
		return store.Job{}, ErrConflict
	}
	defer m.releaseCheck(id)
	job, ok := m.store.Job(id)
	if !ok {
		return store.Job{}, fmt.Errorf("job %s not found", id)
	}
	if job.Status != store.StatusFailed && job.Status != store.StatusInterrupted && job.Status != store.StatusCanceled {
		return store.Job{}, ErrConflict
	}
	// A folder or file may have disappeared while the job was paused. Verify
	// before the job is claimed again: a sync into a vanished folder would
	// empty its destination and a missing file would silently transfer less.
	src := sourceForJob(job)
	if len(selectedPaths(src)) > 0 || len(src.Files) > 0 {
		remote := remoteOf(job.Source)
		if remote == "" {
			return store.Job{}, fmt.Errorf("job %s has no cloud source", id)
		}
		if err := VerifySources(ctx, m.rc, remote, src); err != nil {
			return store.Job{}, err
		}
	}
	// An attempt whose launch was never confirmed may still have an engine job
	// writing into the folder. Stop its whole group and only continue when the
	// engine confirms the stop; otherwise refuse rather than risk a second copy.
	if job.LaunchUncertain {
		cleared, err := m.resolveLaunchUncertain(ctx, job)
		if err != nil {
			return store.Job{}, fmt.Errorf("%w: %v", ErrLaunchUncertain, err)
		}
		if !cleared {
			return store.Job{}, ErrConflict
		}
		job.LaunchUncertain = false
	}
	// The previous record may point at an rclone job that is still running:
	// starting a second transfer into the same folder would corrupt it. If the
	// engine cannot be asked at all, refuse instead of risking a second copy.
	alive, err := m.oldJobAlive(ctx, job)
	if err != nil {
		return store.Job{}, fmt.Errorf("check previous rclone job for %s: %w", id, err)
	}
	if alive {
		return store.Job{}, ErrConflict
	}

	group := newGroup(id)
	startedAt := time.Now().UTC()
	claimed := false
	if destination == "" {
		destination = job.Dest
	}
	if destination != job.Dest && job.Mode == "sync" {
		return store.Job{}, ErrConflict
	}
	err = m.claimDest(destination, func() error {
		if err := m.store.UpdateJob(id, func(j *store.Job) bool {
			if j.Status != store.StatusFailed && j.Status != store.StatusInterrupted && j.Status != store.StatusCanceled {
				return false
			}
			if j.Group != job.Group {
				return false
			}
			if destination != j.Dest {
				if j.InitialDest == "" {
					j.InitialDest = j.Dest
				}
				j.Dest = destination
				j.Stats = store.Stats{}
			}
			claimed = true
			j.Status = store.StatusQueued
			j.Group = group
			j.RcloneJobID = 0
			j.ExecuteID = ""
			j.LaunchUncertain = false
			j.Error = ""
			j.ErrorTitle = ""
			j.ErrorAdvice = ""
			j.ErrorDetail = ""
			j.Failures = nil
			j.FailureCount = 0
			j.Check = nil
			j.StartedAt = startedAt
			j.FinishedAt = time.Time{}
			// rclone starts a fresh counter for the resumed engine job, so the
			// amount already transferred is remembered and added to the new
			// numbers. The old bytes and totals stay visible until the first
			// fresh poll arrives; only the live quantities are cleared.
			j.BytesBase = j.Stats.Bytes
			j.Stats = store.Stats{
				Bytes:          j.Stats.Bytes,
				TotalBytes:     j.Stats.TotalBytes,
				Transfers:      j.Stats.Transfers,
				TotalTransfers: j.Stats.TotalTransfers,
			}
			return true
		}); err != nil {
			return err
		}
		if !claimed {
			return ErrConflict
		}
		return nil
	})
	if err != nil {
		return store.Job{}, err
	}

	job.Group = group
	job.Dest = destination
	// A new attempt gets a fresh error grace period: a status error recorded
	// before the pause must not interrupt the resumed transfer immediately.
	m.resetStatusError(id)
	// Resume must let rclone update existing files instead of skipping them.
	if err := m.resumeQueued(ctx, job); err != nil {
		switch {
		case errors.Is(err, errJobNotQueued):
			return store.Job{}, ErrConflict
		case errors.Is(err, errLaunchWindowLost):
			return store.Job{}, err
		default:
			// launchQueued records the failed attempt and its uncertainty.
			return store.Job{}, err
		}
	}
	updated, _ := m.store.Job(id)
	return updated, nil
}

// launchQueued starts the engine job for a new download: files that already
// exist in the destination stay untouched.
func (m *Manager) launchQueued(ctx context.Context, job store.Job) error {
	return m.launchQueuedWith(ctx, job, true)
}

// resumeQueued starts the engine job of a resumed attempt. Unlike a new
// download it must not skip existing destination files: a file that was only
// partly copied or changed has to be updated by rclone, otherwise the resume
// would silently drop the difference and could still finish as done.
func (m *Manager) resumeQueued(ctx context.Context, job store.Job) error {
	return m.launchQueuedWith(ctx, job, false)
}

// launchQueuedWith starts the engine job for a record that is still queued.
// ignoreExisting is only set for a new download, never for a resume. Stop can
// cancel the record between its creation and the engine call, and a canceled
// download must not transfer anything: the status is re-read under createMu
// right before launching. The attempt is marked launch-uncertain before the
// engine call, so a crash or a lost answer can never look like "no transfer was
// started". A stop that lands while the engine call is already in flight is
// caught by markRunning, which stops the fresh engine job instead of attaching
// it to the canceled record.
func (m *Manager) launchQueuedWith(ctx context.Context, job store.Job, ignoreExisting bool) error {
	ready := false
	if err := m.createSerialized(func() error {
		current, ok := m.store.Job(job.ID)
		if !ok || current.Group != job.Group || current.Status != store.StatusQueued {
			return nil
		}
		// Take the launch slot before writing the marker: Poll must never see
		// queued+uncertain without an owner, or it could settle this attempt
		// while sync/copy is about to start.
		m.beginLaunch(job.ID)
		if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
			if j.Group != job.Group || j.Status != store.StatusQueued {
				return false
			}
			j.LaunchUncertain = true
			ready = true
			return true
		}); err != nil {
			m.endLaunch(job.ID)
			return err
		}
		if !ready {
			m.endLaunch(job.ID)
		}
		return nil
	}); err != nil {
		return err
	}
	if !ready {
		return errJobNotQueued
	}

	defer m.endLaunch(job.ID)

	rcloneJobID, executeID, err := m.launch(ctx, job, ignoreExisting)
	if err != nil {
		// The answer may have been lost after rclone accepted the call, so the
		// engine job may be running. Stop every job of this attempt; only a
		// confirmed stop lets the record look failed and a retry start again.
		confirmed := m.stopGroupAttempt(ctx, job.Group) == nil
		if confirmed {
			// markFailed clears the marker itself when it can persist the
			// failure. If the record was already terminal (Stop won), the
			// helper below drops the marker; if the store refuses the write,
			// the marker stays so no retry can replay the attempt.
			m.markFailed(job.ID, job.Group, err)
			m.clearLaunchUncertainIfTerminal(job.ID, job.Group)
		} else {
			m.markUncertainFailed(job.ID, job.Group, err)
		}
		return err
	}
	if err := m.markRunning(job.ID, job.Group, rcloneJobID, executeID); err != nil {
		// The fresh engine job is not attached to the record: Stop canceled it,
		// or the store refused the write. Stop the orphan so two transfers do
		// not write into the same folder, then settle the record. Leaving it
		// queued would make an idempotent retry replay a download that can
		// never run.
		stopErr := m.stopRclone(context.Background(), rcloneJobID)
		m.abandonLaunchWindow(job.ID, job.Group, fmt.Errorf("%w: %w", errLaunchWindowLost, err), stopErr == nil)
		return fmt.Errorf("%w: %w", errLaunchWindowLost, err)
	}
	return nil
}

// abandonLaunchWindow settles a queued record whose engine job was never
// attached. With a confirmed stop the attempt is failed and its key is dropped,
// so a retry starts a new download; when the stop cannot be confirmed the
// record becomes uncertain-failed and keeps blocking the destination. A record
// that is already terminal (Stop won the race) is left as is, but its
// uncertainty marker is cleared once the engine job is confirmed stopped.
func (m *Manager) abandonLaunchWindow(id, group string, cause error, stopped bool) {
	if stopped {
		m.markFailed(id, group, cause)
		m.clearLaunchUncertainIfTerminal(id, group)
		return
	}
	m.markUncertainFailed(id, group, cause)
}

// clearLaunchUncertainIfTerminal drops the launch marker from a record that is
// already terminal. A queued or running record keeps the marker: its engine
// may still be alive and a retry must not treat it as replayable.
func (m *Manager) clearLaunchUncertainIfTerminal(id, group string) {
	if err := m.store.UpdateJob(id, func(j *store.Job) bool {
		if j.Group != group || !j.LaunchUncertain {
			return false
		}
		if j.Status != store.StatusFailed && j.Status != store.StatusCanceled && j.Status != store.StatusInterrupted && j.Status != store.StatusDone {
			return false
		}
		j.LaunchUncertain = false
		return true
	}); err != nil {
		log.Printf("jobs: clear launch uncertainty for %s: %v", id, err)
	}
}

// Stop cancels a job. It only affects a transfer that is queued or running and
// never rewrites a finished result.
func (m *Manager) Stop(ctx context.Context, id string) (string, error) {
	job, ok := m.store.Job(id)
	if !ok {
		return "", fmt.Errorf("job %s not found", id)
	}
	if job.Status != store.StatusRunning && job.Status != store.StatusQueued {
		return "", ErrConflict
	}

	if job.Status == store.StatusRunning && job.RcloneJobID > 0 {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := m.rc.Call(callCtx, "job/stop", map[string]any{"jobid": job.RcloneJobID}, nil)
		cancel()
		if err != nil && !isMissingJob(err) {
			return "", fmt.Errorf("confirm stop: %w", err)
		}
		// rclone 1.76 answers job/stop with success even for a job that already
		// finished, and Poll may have finalised it meanwhile. A successful
		// completion keeps "done". A finished-with-error answer here is the
		// engine reacting to our stop (often "context canceled"): for the user
		// this is a cancellation, not a failed transfer.
		if status, statusErr := m.statusOf(ctx, job); statusErr == nil && sameTransfer(job, status) && status.Finished && status.Success {
			m.finalize(job, status)
			return "", nil
		}
	}

	stopped := false
	err := m.store.UpdateJob(id, func(j *store.Job) bool {
		if j.Group != job.Group || j.Status != job.Status || j.RcloneJobID != job.RcloneJobID {
			return false
		}
		j.Status = store.StatusCanceled
		j.Error = ""
		j.ErrorTitle = ""
		j.ErrorAdvice = ""
		j.ErrorDetail = ""
		j.FinishedAt = time.Now().UTC()
		stopped = true
		return true
	})
	if err != nil {
		return "", err
	}
	if stopped {
		m.resetStatusError(id)
		return "", nil
	}
	// The record changed while job/stop was in flight. If the attempt we
	// stopped is terminal now, the user's stop is satisfied (a finalize won
	// the race); only a different, newer attempt is a real conflict.
	current, ok := m.store.Job(id)
	if ok && current.Group == job.Group {
		switch current.Status {
		case store.StatusDone, store.StatusFailed, store.StatusCanceled, store.StatusInterrupted:
			m.resetStatusError(id)
			return "", nil
		}
	}
	return "", ErrConflict
}

func (m *Manager) launch(ctx context.Context, job store.Job, ignoreExisting bool) (int64, string, error) {
	// Always copy, including a job stored earlier as sync. sync/sync would
	// delete destination files that are not in the cloud selection.
	method := "sync/copy"

	config := map[string]any{
		"Transfers": m.opts.Transfers,
		"Checkers":  m.opts.Checkers,
		"TpsLimit":  m.opts.TpsLimit,
	}
	if ignoreExisting {
		// A new download must keep files that already exist in the destination:
		// copy would otherwise overwrite an existing file whose content changed,
		// so skip every destination file that already exists. A resume leaves
		// this off, so rclone updates a partly copied or changed file and the
		// restart actually downloads the difference instead of skipping it.
		config["IgnoreExisting"] = true
	}
	// Leave a tenth of the destination free: rclone stops gracefully when the
	// limit is reached instead of failing every remaining file with ENOSPC.
	if free, err := disk.Free(job.Dest); err == nil {
		if free == 0 {
			return 0, "", errors.New("нет свободного места в папке назначения")
		}
		limit, _ := transferLimitForFree(free)
		config["MaxTransfer"] = limit
	}

	req := map[string]any{
		"dstFs":              job.Dest,
		"_async":             true,
		"_group":             job.Group,
		"_config":            config,
		"createEmptySrcDirs": true,
		// Ask rclone to return the per-file error list in the job output.
		"error": true,
	}
	srcFs, filter := SourceFS(remoteOf(job.Source), sourceForJob(job))
	req["srcFs"] = srcFs
	if filter != nil {
		req["_filter"] = filter
	}

	var out struct {
		JobID     int64  `json:"jobid"`
		ExecuteID string `json:"executeId"`
	}
	callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := m.rc.Call(callCtx, method, req, &out); err != nil {
		return 0, "", err
	}
	if out.JobID == 0 {
		return 0, "", fmt.Errorf("%s did not return a job id", method)
	}
	return out.JobID, out.ExecuteID, nil
}

func (m *Manager) markRunning(id, group string, rcloneJobID int64, executeID string) error {
	err := m.store.UpdateJob(id, func(j *store.Job) bool {
		if j.Group != group || j.Status != store.StatusQueued {
			return false
		}
		j.Status = store.StatusRunning
		j.RcloneJobID = rcloneJobID
		j.ExecuteID = executeID
		j.LaunchUncertain = false
		return true
	})
	if err != nil {
		return err
	}
	current, ok := m.store.Job(id)
	if !ok || current.Group != group || current.Status != store.StatusRunning || current.RcloneJobID != rcloneJobID {
		return ErrConflict
	}
	return nil
}

// markFailed records a launch failure whose engine job is confirmed stopped:
// nothing can still be transferred for this attempt.
func (m *Manager) markFailed(id, group string, cause error) {
	m.markFailedWithUncertainty(id, group, cause, false)
}

// markUncertainFailed records a launch failure whose engine job could not be
// confirmed stopped. The record becomes terminal for the user but keeps
// LaunchUncertain, so no new transfer may enter the overlapping destination
// until Resume (or Recover) stops the attempt group.
func (m *Manager) markUncertainFailed(id, group string, cause error) {
	m.markFailedWithUncertainty(id, group, cause, true)
}

func (m *Manager) markFailedWithUncertainty(id, group string, cause error, uncertain bool) {
	m.resetStatusError(id)
	raw := cause.Error()
	log.Printf("jobs: job %s failed to start (uncertain=%v): %s", id, uncertain, raw)
	if err := m.store.UpdateJob(id, func(j *store.Job) bool {
		// A user's stop or an already finished result must not be rewritten by
		// a late launch error.
		if j.Group != group || j.Status != store.StatusQueued {
			return false
		}
		if !uncertain && j.InitialDest == "" {
			// The transfer is confirmed not to have started: drop the client
			// key and let a retry start the download again. While the launch is
			// uncertain the key stays, so a retry cannot bypass the stop check.
			j.IdempotencyKey = ""
		}
		j.LaunchUncertain = uncertain
		j.Status = store.StatusFailed
		j.Error = "Не удалось начать скачивание."
		if uncertain {
			j.Error = "Не удалось подтвердить, что скачивание не запустилось."
		}
		explanation := humanize.Explain(raw)
		if explanation.Title != "" {
			j.Error = explanation.Title
		}
		j.ErrorTitle = explanation.Title
		j.ErrorAdvice = explanation.Advice
		if uncertain && j.ErrorTitle == "" {
			j.ErrorTitle = "Скачивание не подтверждено"
			j.ErrorAdvice = "Проверьте связь с движком и нажмите «Продолжить», чтобы проверить остановку."
		}
		j.ErrorDetail = raw
		j.FinishedAt = time.Now().UTC()
		return true
	}); err != nil {
		log.Printf("jobs: mark %s failed: %v", id, err)
	}
}

// stopRclone asks rclone to stop one engine job. A missing job already counts
// as stopped, so the caller can treat nil as confirmation.
func (m *Manager) stopRclone(ctx context.Context, jobID int64) error {
	if jobID == 0 {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := m.rc.Call(callCtx, "job/stop", map[string]any{"jobid": jobID}, nil)
	if err != nil && !isMissingJob(err) {
		return err
	}
	return nil
}

// stopGroup asks rclone to stop every running job of one attempt. rclone
// answers success when the group has no running jobs, so a nil error is the
// confirmation the caller needs before allowing a retry.
func (m *Manager) stopGroup(ctx context.Context, group string) error {
	if group == "" {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return m.rc.Call(callCtx, "job/stopgroup", map[string]any{"group": group}, nil)
}

// stopGroupAttempt is stopGroup for cleanup after a failed launch. The request
// context may already be canceled; cleanup still gets its own deadline.
func (m *Manager) stopGroupAttempt(ctx context.Context, group string) error {
	return m.stopGroup(context.WithoutCancel(ctx), group)
}

// clearLaunchUncertain drops the uncertainty marker when group still owns the
// record. It reports whether the record was updated: a newer attempt is left
// untouched.
func (m *Manager) clearLaunchUncertain(id, group string) (bool, error) {
	cleared := false
	err := m.store.UpdateJob(id, func(j *store.Job) bool {
		if j.Group != group || !j.LaunchUncertain {
			return false
		}
		j.LaunchUncertain = false
		cleared = true
		return true
	})
	return cleared, err
}

func (m *Manager) markLaunchUncertain(id, group string) error {
	return m.store.UpdateJob(id, func(j *store.Job) bool {
		if j.Group != group || j.LaunchUncertain {
			return false
		}
		j.LaunchUncertain = true
		return true
	})
}

// resolveLaunchUncertain stops every job of an unconfirmed attempt and clears
// the marker. Only a confirmed stop resolves the record; a transport or engine
// error leaves it blocked.
func (m *Manager) resolveLaunchUncertain(ctx context.Context, job store.Job) (bool, error) {
	if err := m.stopGroup(ctx, job.Group); err != nil {
		return false, err
	}
	cleared, err := m.clearLaunchUncertain(job.ID, job.Group)
	if err != nil || cleared {
		return cleared, err
	}
	// Another path (for example a concurrent Recover) may already have cleared
	// the marker for the same attempt; that is not a conflict.
	current, ok := m.store.Job(job.ID)
	if ok && current.Group == job.Group && !current.LaunchUncertain {
		return true, nil
	}
	return false, nil
}

// Poll refreshes every running job once. It reports whether rclone answered
// every status request: false means the engine is unreachable, so Run backs off
// instead of hammering a socket that is still starting.
func (m *Manager) Poll(ctx context.Context) bool {
	reachable := true
	for _, job := range m.store.Jobs() {
		if job.Status == store.StatusQueued && job.LaunchUncertain && !m.isLaunching(job.ID) {
			// An abandoned launch window could not be settled earlier (for
			// example the store refused the write). Keep trying instead of
			// leaving a queued record that no poll will ever look at.
			if !m.settleAbandonedLaunch(ctx, job) {
				reachable = false
			}
			continue
		}
		if job.Status != store.StatusRunning {
			continue
		}
		if !m.pollOne(ctx, job) {
			reachable = false
		}
	}
	return reachable
}

// settleAbandonedLaunch stops the attempt group of a queued record whose launch
// window was lost, then settles it as failed. A failed stop keeps the record
// queued+uncertain and blocks the destination until a later poll succeeds.
func (m *Manager) settleAbandonedLaunch(ctx context.Context, job store.Job) bool {
	if err := m.stopGroup(ctx, job.Group); err != nil {
		log.Printf("jobs: poll %s: cannot confirm the abandoned launch is stopped: %v", job.ID, err)
		return false
	}
	m.markFailed(job.ID, job.Group, errLaunchWindowLost)
	m.clearLaunchUncertainIfTerminal(job.ID, job.Group)
	return true
}

func (m *Manager) pollOne(ctx context.Context, job store.Job) bool {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	reachable := true
	var stats struct {
		Bytes          int64   `json:"bytes"`
		TotalBytes     int64   `json:"totalBytes"`
		Speed          float64 `json:"speed"`
		ETA            int64   `json:"eta"`
		Transfers      int64   `json:"transfers"`
		TotalTransfers int64   `json:"totalTransfers"`
		Errors         int64   `json:"errors"`
		ElapsedTime    float64 `json:"elapsedTime"`
	}
	statsErr := m.rc.Call(callCtx, "core/stats", map[string]any{"group": job.Group}, &stats)
	if statsErr == nil {
		if updateErr := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
			if j.Status != store.StatusRunning || j.Group != job.Group || j.RcloneJobID != job.RcloneJobID {
				return false
			}
			// rclone counts one engine job: after a resume it reports only the
			// remainder. BytesBase restores the cumulative amount, and neither
			// the transferred bytes nor the planned total may shrink, so the
			// card never jumps back to a smaller percentage.
			bytes := j.BytesBase + stats.Bytes
			total := j.BytesBase + stats.TotalBytes
			if bytes < j.Stats.Bytes {
				bytes = j.Stats.Bytes
			}
			if total < j.Stats.TotalBytes {
				total = j.Stats.TotalBytes
			}
			j.Stats = store.Stats{
				Bytes: bytes, TotalBytes: total, Speed: stats.Speed,
				ETA: stats.ETA, Transfers: stats.Transfers, TotalTransfers: stats.TotalTransfers,
				Errors: stats.Errors, ElapsedTime: stats.ElapsedTime,
			}
			return true
		}); updateErr != nil {
			log.Printf("jobs: save stats for %s: %v", job.ID, updateErr)
		}
	} else if rc.IsUnavailable(statsErr) {
		reachable = false
	}

	// A stored job without an engine job cannot be followed: it is already
	// gone, so there is nothing to stop and nothing to wait for.
	if job.RcloneJobID == 0 {
		m.markInterrupted(job, "Скачивание прервалось: приложение перезапустилось.")
		return reachable
	}

	status, err := m.statusOf(ctx, job)
	if err != nil {
		if rc.IsUnavailable(err) {
			// rclone itself is unreachable, but the transfer may still be
			// writing files. A transport failure is not a lost transfer: keep
			// the job running and retry on the next poll.
			log.Printf("jobs: poll %s: rclone is unavailable: %v", job.ID, err)
			return false
		}
		if !isMissingJob(err) {
			// rclone answered with some other error. The job may well be alive,
			// so a single failure is not a lost transfer; a later poll will tell.
			log.Printf("jobs: poll %s: rclone answered with %v", job.ID, err)
			if m.statusErrorLongEnough(job.ID) {
				if stopErr := m.stopRclone(ctx, job.RcloneJobID); stopErr != nil {
					// The engine may still be transferring. Declaring the job
					// interrupted would allow a second writer into its tree, so
					// keep it running until a stop is confirmed.
					log.Printf("jobs: poll %s: cannot confirm the engine stopped: %v", job.ID, stopErr)
					return reachable
				}
				m.interruptAfterConfirmedStop(ctx, job, "Скачивание прервалось: движок не сообщает статус.")
			}
			return reachable
		}
		if failures := m.bumpStatusError(job.ID); failures >= maxStatusFailures {
			m.resetStatusError(job.ID)
			// Stop the engine job before marking the record interrupted: if it
			// is still transferring, a later resume would start a second copy
			// into the same tree.
			if stopErr := m.stopRclone(ctx, job.RcloneJobID); stopErr != nil {
				log.Printf("jobs: poll %s: lost engine job and stop failed: %v", job.ID, stopErr)
				return reachable
			}
			m.interruptAfterConfirmedStop(ctx, job, "Скачивание прервалось: приложение перезапустилось.")
		}
		return reachable
	}
	m.resetStatusError(job.ID)

	// A re-used job id from a restarted rclone belongs to a different transfer.
	if !sameTransfer(job, status) {
		m.markInterrupted(job, "Скачивание прервалось: приложение перезапустилось.")
		return true
	}
	if !status.Finished {
		return true
	}
	m.finalize(job, status)
	return true
}

// interruptAfterConfirmedStop settles an attempt after job/stop succeeded.
// rclone answers success for a job that already finished, so the status is
// re-read: a completed transfer keeps its real result instead of becoming
// interrupted or canceled.
func (m *Manager) interruptAfterConfirmedStop(ctx context.Context, job store.Job, reason string) {
	if status, err := m.statusOf(ctx, job); err == nil && sameTransfer(job, status) && status.Finished {
		m.finalize(job, status)
		return
	}
	m.markInterrupted(job, reason)
}

// finalize writes the terminal state of a job from the engine status answer.
// Poll and Recover share it, so a transfer that finished while the app was down
// lands in the same state as one that finished while it was running.
func (m *Manager) finalize(job store.Job, status rcloneStatus) {
	var report struct {
		Error []string `json:"error"`
	}
	if len(status.Output) > 0 {
		if err := json.Unmarshal(status.Output, &report); err != nil {
			log.Printf("jobs: decode output for %s: %v", job.ID, err)
		}
	}

	raw := status.Error
	if raw == "" && !status.Success {
		raw = "transfer finished with errors"
	}
	if raw != "" {
		log.Printf("jobs: job %s failed: %s", job.ID, raw)
	}

	if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		// The attempt must still be the one the status belongs to: a stale
		// poll after Stop→Resume must not finalise the new attempt.
		if j.Status != store.StatusRunning || j.Group != job.Group || j.RcloneJobID != job.RcloneJobID {
			return false
		}
		j.FailureCount = len(report.Error)
		if len(report.Error) > maxStoredFailures {
			j.Failures = append([]string(nil), report.Error[:maxStoredFailures]...)
		} else {
			j.Failures = append([]string(nil), report.Error...)
		}
		j.FinishedAt = time.Now().UTC()
		if raw != "" {
			j.Status = store.StatusFailed
			// Only a short, user-facing phrase is stored for the API. The
			// technical rclone text goes to ErrorDetail (not serialised) and to
			// the log above.
			explanation := humanize.Explain(raw)
			j.Error = "Часть файлов не скачалась."
			if explanation.Title != "" {
				j.Error = explanation.Title
			}
			j.ErrorTitle = explanation.Title
			j.ErrorAdvice = explanation.Advice
			j.ErrorDetail = raw
			return true
		}
		j.Status = store.StatusDone
		j.ErrorDetail = ""
		return true
	}); err != nil {
		log.Printf("jobs: save final state for %s: %v", job.ID, err)
	}
	// The job will not be polled again: do not keep its grace state around.
	m.resetStatusError(job.ID)
}

func (m *Manager) bumpStatusError(id string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statusErrors[id]++
	return m.statusErrors[id]
}

func (m *Manager) resetStatusError(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.statusErrors, id)
	delete(m.statusErrorSince, id)
}

// claimCheck reserves the one running check of a job.
func (m *Manager) claimCheck(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.checking == nil {
		m.checking = make(map[string]struct{})
	}
	if _, busy := m.checking[id]; busy {
		return false
	}
	m.checking[id] = struct{}{}
	return true
}

func (m *Manager) releaseCheck(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.checking, id)
}

// statusErrorLongEnough reports whether a job has been answering rclone errors
// for longer than StatusErrorGrace, i.e. the engine is not coming back.
func (m *Manager) statusErrorLongEnough(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.statusErrorSince == nil {
		m.statusErrorSince = make(map[string]time.Time)
	}
	since, ok := m.statusErrorSince[id]
	if !ok {
		m.statusErrorSince[id] = time.Now()
		return false
	}
	return time.Since(since) >= m.opts.StatusErrorGrace
}

// markInterrupted moves a job out of "running" (or out of "queued" when a
// restart found it before the engine confirmed the launch) so the user can
// continue it. The CAS uses the attempt identity, not only the status: a stale
// poll from an attempt that was stopped and resumed must not touch the new one.
// The error grace state is dropped with it: the next attempt starts counting
// from scratch instead of inheriting the previous run's accumulated errors.
func (m *Manager) markInterrupted(job store.Job, reason string) {
	m.resetStatusError(job.ID)
	if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		if j.Group != job.Group || j.Status != job.Status || j.RcloneJobID != job.RcloneJobID {
			return false
		}
		if j.Status != store.StatusRunning && j.Status != store.StatusQueued {
			return false
		}
		if j.RcloneJobID == 0 && !j.LaunchUncertain {
			// The attempt never produced a transfer: nothing to replay, so a
			// retry with the same key must start the download from scratch.
			j.IdempotencyKey = ""
		}
		j.Status = store.StatusInterrupted
		j.Error = reason
		j.ErrorTitle = "Скачивание прервано"
		j.ErrorAdvice = "Нажмите «Продолжить» — скачанные файлы не будут скачаны снова."
		j.ErrorDetail = ""
		j.FinishedAt = time.Now().UTC()
		return true
	}); err != nil {
		log.Printf("jobs: mark %s interrupted: %v", job.ID, err)
	}
}

// Check runs operations/check between source and destination of a job. Only a
// finished job can be checked: checking a running transfer compares a moving
// target. A job is also checked at most once, because the comparison is
// expensive and repeating it would overwrite the stored result; Resume clears
// the result, so the next attempt can be checked again.
func (m *Manager) Check(ctx context.Context, id string) (store.CheckResult, error) {
	if !m.claimCheck(id) {
		return store.CheckResult{}, ErrConflict
	}
	defer m.releaseCheck(id)
	job, ok := m.store.Job(id)
	if !ok {
		return store.CheckResult{}, fmt.Errorf("job %s not found", id)
	}
	switch job.Status {
	case store.StatusDone, store.StatusFailed, store.StatusInterrupted:
	default:
		return store.CheckResult{}, ErrConflict
	}
	if job.Check != nil {
		return store.CheckResult{}, ErrConflict
	}

	req := map[string]any{
		"dstFs":        job.Dest,
		"oneWay":       true,
		"missingOnDst": true,
		"differ":       true,
		"error":        true,
	}
	srcFs, filter := SourceFS(remoteOf(job.Source), sourceForJob(job))
	req["srcFs"] = srcFs
	if filter != nil {
		req["_filter"] = filter
	}
	var out struct {
		HashType     string   `json:"hashType"`
		Match        []string `json:"match"`
		MissingOnDst []string `json:"missingOnDst"`
		Differ       []string `json:"differ"`
		Error        []string `json:"error"`
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()

	hashType := ""
	matched, differ, missingOnDst, broken := 0, 0, 0, 0
	if streamer, ok := m.rc.(streamCaller); ok {
		// Ask for the match list, but count it while rclone streams it. A
		// buffered answer for a large job would exceed rc's 32 MiB limit and
		// could not be stored anyway; only the counts reach the job record.
		req["match"] = true
		err := streamer.StreamCall(callCtx, "operations/check", req, func(key string, dec *json.Decoder) error {
			switch key {
			case "hashType":
				return dec.Decode(&hashType)
			case "match", "differ", "missingOnDst", "error":
				n, err := countJSONStrings(dec)
				if err != nil {
					return err
				}
				switch key {
				case "match":
					matched = n
				case "differ":
					differ = n
				case "missingOnDst":
					missingOnDst = n
				case "error":
					broken = n
				}
				return nil
			default:
				// success/status/combined/... are not needed here.
				return skipJSONValue(dec)
			}
		})
		if err != nil {
			return store.CheckResult{}, err
		}
	} else {
		// A caller without streaming support cannot count a huge list without
		// buffering it, so it keeps the old request shape (no match list).
		if err := m.rc.Call(callCtx, "operations/check", req, &out); err != nil {
			return store.CheckResult{}, err
		}
		hashType = out.HashType
		matched = len(out.Match)
		differ = len(out.Differ)
		missingOnDst = len(out.MissingOnDst)
		broken = len(out.Error)
	}

	if hashType == "" || hashType == "none" {
		hashType = "size"
	}
	result := store.CheckResult{
		HashType:     hashType,
		Matched:      matched,
		Differ:       differ,
		MissingOnDst: missingOnDst,
		Broken:       broken,
		CheckedAt:    time.Now().UTC(),
	}
	if err := m.store.UpdateJob(id, func(j *store.Job) bool {
		j.Check = &result
		return true
	}); err != nil {
		return store.CheckResult{}, err
	}
	return result, nil
}

// countJSONStrings consumes a JSON array of strings and returns its length. It
// decodes one element at a time, so a multi-megabyte match list never becomes
// a []string in memory.
func countJSONStrings(dec *json.Decoder) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return 0, fmt.Errorf("expected a string array, got %v", tok)
	}
	count := 0
	for dec.More() {
		var value string
		if err := dec.Decode(&value); err != nil {
			return 0, err
		}
		count++
	}
	if _, err := dec.Token(); err != nil {
		return 0, err
	}
	return count, nil
}

// skipJSONValue consumes one JSON value without keeping it.
func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		for dec.More() {
			if _, err := dec.Token(); err != nil {
				return err
			}
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected delimiter %v", delim)
	}
	_, err = dec.Token()
	return err
}

// Run polls until ctx is done. While rclone is unreachable the delay doubles,
// up to maxPollBackoff, so a restarting engine is not hit every couple of
// seconds; the first successful poll restores the normal cadence.
func (m *Manager) Run(ctx context.Context) {
	delay := m.opts.PollEvery
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if m.Poll(ctx) {
				delay = m.opts.PollEvery
			} else {
				delay = nextPollDelay(delay)
			}
			timer.Reset(delay)
		}
	}
}

// nextPollDelay doubles the wait between polls, capped at maxPollBackoff.
func nextPollDelay(delay time.Duration) time.Duration {
	next := delay * 2
	if next > maxPollBackoff {
		return maxPollBackoff
	}
	return next
}

// transferLimit returns rclone's --max-transfer value for a destination,
// keeping a safety margin of ten percent. Any measured free space yields a
// limit: without one rclone would happily fill the disk to zero even when only
// a few hundred megabytes are left.
func transferLimit(dest string) (string, bool) {
	free, err := disk.Free(dest)
	if err != nil {
		return "", false
	}
	return transferLimitForFree(free)
}

// transferLimitForFree formats the transfer limit for a known amount of free
// space. Sizes use rclone's binary SizeSuffix units; a bare number would be
// read as KiB, so a sub-KiB limit keeps the explicit B suffix.
func transferLimitForFree(free uint64) (string, bool) {
	if free == 0 {
		return "", false
	}
	limit := disk.TransferLimit(free)
	switch {
	case limit >= 1<<30:
		return fmt.Sprintf("%dG", limit/(1<<30)), true
	case limit >= 1<<20:
		return fmt.Sprintf("%dM", limit/(1<<20)), true
	case limit >= 1<<10:
		return fmt.Sprintf("%dK", limit/(1<<10)), true
	default:
		return fmt.Sprintf("%dB", limit), true
	}
}

func newGroup(id string) string {
	return fmt.Sprintf("migrate/%s/%d", id, time.Now().UTC().UnixNano())
}

func newID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate id: %w", err)
	}
	return time.Now().UTC().Format("20060102T150405") + "-" + hex.EncodeToString(buf), nil
}
