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

// resumable reports whether a new attempt may be started for a paused result.
// Partial is resumable because the destination check proved that files are
// missing or differ; done is final and is never resumed.
func resumable(status string) bool {
	switch status {
	case store.StatusFailed, store.StatusInterrupted, store.StatusCanceled, store.StatusPartial:
		return true
	}
	return false
}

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
	// ExpectedBytes is the source volume measured by preflight. It is stored
	// with the job and caps MaxTransfer; zero means unknown. It is an estimate,
	// not part of the selection, so idempotency comparison ignores it.
	ExpectedBytes int64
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
	// VerifyTimeout bounds the destination check that runs after a successful
	// transfer. A check that cannot finish in time lands in partial: an
	// unverified transfer must never be reported as done.
	VerifyTimeout time.Duration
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
	if o.VerifyTimeout <= 0 {
		o.VerifyTimeout = 2 * time.Hour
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
	// verifying holds the jobs whose automatic destination check is running.
	// It is separate from checking so a manual check cannot start while the
	// automatic one is still comparing the same tree.
	verifying map[string]struct{}

	// spaceMu guards reservations and disk probes. It serializes the
	// "measure free space, reserve a share" step so two launches on one disk
	// cannot claim the same remaining bytes.
	spaceMu      sync.Mutex
	reservations map[string]map[string]spaceReservation
	blockedSpace map[string]map[string]struct{}
	// pendingSpace holds active attempts whose volume could not be resolved at
	// startup. New launches stay blocked until every such reservation is
	// restored or the attempt is confirmed finished.
	pendingSpace map[string]store.Job
	diskUsage    func(string) (uint64, uint64, error)
	deviceKey    func(string) (string, error)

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
		verifying:        map[string]struct{}{},
		launching:        map[string]struct{}{},
		reservations:     map[string]map[string]spaceReservation{},
		blockedSpace:     map[string]map[string]struct{}{},
		pendingSpace:     map[string]store.Job{},
		diskUsage:        disk.Usage,
		deviceKey:        deviceKeyForPath,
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
			if !job.LaunchAnchorConfirmed {
				if executeID, err := m.engineExecuteID(ctx); err == nil {
					if setErr := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
						if j.Group != job.Group || !j.LaunchUncertain || j.LaunchAnchorConfirmed {
							return false
						}
						// This is a post-restart baseline, not a claim that the
						// old request belonged to this instance. A later
						// instance change is still required before release.
						j.LaunchExecuteID = executeID
						j.LaunchAnchorConfirmed = true
						return true
					}); setErr == nil {
						job.LaunchExecuteID = executeID
						job.LaunchAnchorConfirmed = true
					}
				}
			}
			stopped, err := m.confirmLaunchUncertain(ctx, job)
			if err != nil || !stopped {
				log.Printf("jobs: recover %s: cannot confirm the group is stopped: %v", job.ID, err)
				if markErr := m.markLaunchUncertain(job.ID, job.Group); markErr != nil {
					log.Printf("jobs: recover %s: mark launch uncertain: %v", job.ID, markErr)
				}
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
			// The group is confirmed stopped; its disk share is free even if
			// the record is already terminal and no transition follows.
			m.releaseSpace(job.ID, job.Group)
			job.LaunchUncertain = false
		}

		switch job.Status {
		case store.StatusStopping:
			// A stop was requested before the restart. Recover drives it to a
			// terminal state exactly like the poll loop; if the engine is not
			// reachable yet the record stays stopping and Poll retries.
			if !m.pollStopping(ctx, job) {
				log.Printf("jobs: recover %s: stop is not confirmed yet", job.ID)
			}
		case store.StatusVerifying:
			// The transfer finished before the restart but its destination was
			// not compared yet. Start that check again; the job must not be
			// reported done or partial without it.
			m.startVerify(job)
		case store.StatusQueued:
			// A queued record from an older build carries no launch marker, so
			// an engine job may exist even here. Stop the attempt group before
			// declaring that nothing was launched.
			if !groupStopped {
				stopped, err := m.confirmAttemptStopped(ctx, job)
				if err != nil || !stopped {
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
	m.restoreReservations()
	return nil
}

// rcloneStatus is the subset of rclone's job/status the manager needs.
type rcloneStatus struct {
	Finished  bool   `json:"finished"`
	Success   bool   `json:"success"`
	Error     string `json:"error"`
	ExecuteID string `json:"executeId"`
	// Group is the stats group the job was started with. rclone returns it
	// from job/status even though older rc docs do not list it. The manager
	// uses it as the authoritative attempt identity: numeric job ids are
	// reused after an rclone restart, the group is not.
	Group  string          `json:"group"`
	Output json.RawMessage `json:"output"`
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
	return m.statusOfID(ctx, job.RcloneJobID)
}

// sameTransfer reports whether an engine status answer belongs to job's own
// transfer rather than to a reused job id from a restarted rclone. The unique
// attempt group is the strongest identity and wins when both sides report it;
// executeId is the fallback for older status payloads and state files. Empty
// identity fields keep the historical permissive behaviour so records written
// by older builds still reattach after an application restart.
func sameTransfer(job store.Job, status rcloneStatus) bool {
	if job.Group != "" && status.Group != "" {
		if job.Group != status.Group {
			return false
		}
		if job.ExecuteID != "" && status.ExecuteID != "" {
			return job.ExecuteID == status.ExecuteID
		}
		return true
	}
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

// activeDestConflict reports ErrConflict when another queued, running,
// stopping or verifying job already owns an overlapping tree. An attempt whose
// launch was never confirmed also blocks the tree: its engine job may still be
// writing even though the record looks terminal.
func (m *Manager) activeDestConflict(dst string) error {
	for _, existing := range m.store.Jobs() {
		if !destOverlapsActive(dst, existing.Dest) {
			continue
		}
		if existing.Status == store.StatusRunning || existing.Status == store.StatusQueued ||
			existing.Status == store.StatusStopping || existing.Status == store.StatusVerifying {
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
		ExpectedBytes:   src.ExpectedBytes,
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
// partialHasDifferences reports whether the last check found a file whose
// destination copy differs from the source. IgnoreExisting cannot repair such
// a file; resuming into the same folder would only repeat partial forever.
func latestCheck(job store.Job) *store.CheckResult {
	if job.Check == nil {
		return job.AutoCheck
	}
	if job.AutoCheck == nil || !job.AutoCheck.CheckedAt.After(job.Check.CheckedAt) {
		return job.Check
	}
	return job.AutoCheck
}

func partialHasDifferences(job store.Job) bool {
	check := latestCheck(job)
	return check != nil && check.Differ > 0
}

func (m *Manager) ResumeTo(ctx context.Context, id, destination string) (store.Job, error) {
	if !m.claimCheck(id) {
		return store.Job{}, ErrConflict
	}
	defer m.releaseCheck(id)
	job, ok := m.store.Job(id)
	if !ok {
		return store.Job{}, fmt.Errorf("job %s not found", id)
	}
	if !resumable(job.Status) {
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
	if job.Status == store.StatusPartial && destination == job.Dest && partialHasDifferences(job) {
		// A differing file cannot be fixed with IgnoreExisting. The UI routes
		// this case to "Another folder"; direct API clients get a conflict
		// instead of an endless partial loop.
		return store.Job{}, ErrConflict
	}
	err = m.claimDest(destination, func() error {
		if err := m.store.UpdateJob(id, func(j *store.Job) bool {
			if !resumable(j.Status) {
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
			j.LaunchExecuteID = ""
			j.LaunchAnchorConfirmed = false
			j.Error = ""
			j.ErrorTitle = ""
			j.ErrorAdvice = ""
			j.ErrorDetail = ""
			j.Failures = nil
			j.FailureCount = 0
			j.Check = nil
			j.AutoCheck = nil
			j.Warning = ""
			j.StartedAt = startedAt
			j.FinishedAt = time.Time{}
			// The resumed attempt is a new engine job with its own counters.
			// BytesBase stays zero: adding the previous attempt's bytes to the
			// new job counts the same files twice (rclone may transfer or check
			// them again). Progress describes the current attempt only; the
			// separate Resumed flag keeps the UI wording correct.
			j.BytesBase = 0
			j.Resumed = true
			// The full source total is not the remaining work in a non-empty
			// destination; the next launch uses the volume budget.
			j.ExpectedBytes = 0
			j.Stats = store.Stats{}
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
	// The stored source total may be much larger than what remains in a
	// non-empty destination. Let this attempt use the volume budget instead of
	// rejecting it on the full preflight total.
	job.ExpectedBytes = 0
	// A new attempt gets a fresh error grace period: a status error recorded
	// before the pause must not interrupt the resumed transfer immediately.
	m.resetStatusError(id)
	// The paused attempt no longer writes, so its disk share is free before a
	// new MaxTransfer is reserved for this attempt.
	m.releaseAllSpace(id)
	// Resume only adds missing files; existing files are never replaced.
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
	return m.launchQueuedWith(ctx, job, true, false)
}

// resumeQueued starts the engine job of a resumed attempt. Existing
// destination files are kept: the copy must add missing files, never replace a
// differing or partially written one. The post-transfer check turns skipped
// differences into partial, so the user sees a conflict instead of a silent
// overwrite or a false done.
func (m *Manager) resumeQueued(ctx context.Context, job store.Job) error {
	return m.launchQueuedWith(ctx, job, true, false)
}

// launchQueuedWith starts the engine job for a record that is still queued.
// ignoreExisting keeps any file already in the destination untouched; resume
// uses it to add missing files without replacing a differing or partial one.
// Stop can cancel the record between its creation and the engine call, and a
// canceled download must not transfer anything: the status is re-read under
// createMu right before launching. The attempt is marked launch-uncertain before the
// engine call, so a crash or a lost answer can never look like "no transfer was
// started". A stop that lands while the engine call is already in flight is
// caught by markRunning, which stops the fresh engine job instead of attaching
// it to the canceled record.
func (m *Manager) launchQueuedWith(ctx context.Context, job store.Job, ignoreExisting, immutable bool) error {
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

	if err := m.establishLaunchExecuteID(ctx, job); err != nil {
		m.markLocalLaunchFailure(job.ID, job.Group, err)
		return err
	}
	rcloneJobID, executeID, err := m.launch(ctx, job, ignoreExisting, immutable)
	if err != nil {
		// A local disk probe failed before sync/copy was sent. This is a
		// confirmed refusal, not an uncertain launch; do not block the
		// destination after the user frees space.
		if errors.Is(err, ErrNoSpace) || errors.Is(err, ErrDiskUnknown) {
			m.markLocalLaunchFailure(job.ID, job.Group, err)
			return err
		}
		// A transport error may mean rclone accepted sync/copy but the answer
		// was lost. There is no timer that can prove the request is gone: keep
		// the destination blocked until the group is observed finishing or the
		// rclone instance changes. A clear API error is different: the engine
		// answered, so the normal stop confirmation is safe.
		if rc.IsUnavailable(err) {
			// The request may have reached an instance different from the one
			// read before the call. Anchor on the instance observed now; a
			// later restart is only then a valid release condition.
			if anchorErr := m.refreshLaunchAnchor(ctx, job); anchorErr != nil {
				log.Printf("jobs: refresh launch anchor for %s: %v", job.ID, anchorErr)
			}
			_ = m.stopGroupAttempt(ctx, job.Group)
			m.markUncertainFailed(job.ID, job.Group, err)
			return err
		}
		stopped, stopErr := m.confirmAttemptStopped(ctx, job)
		if stopErr == nil && stopped {
			m.markFailed(job.ID, job.Group, err)
			m.clearLaunchUncertainIfTerminal(job.ID, job.Group)
		} else {
			m.markUncertainFailed(job.ID, job.Group, err)
		}
		return err
	}
	// The successful sync/copy answer names the instance that owns the job;
	// this is a confirmed anchor even if persisting the running state fails.
	if executeID != "" {
		_ = m.store.UpdateJob(job.ID, func(j *store.Job) bool {
			if j.Group != job.Group || j.Status != store.StatusQueued {
				return false
			}
			j.LaunchExecuteID = executeID
			j.LaunchAnchorConfirmed = true
			return true
		})
	}
	if err := m.markRunning(job.ID, job.Group, rcloneJobID, executeID); err != nil {
		// The fresh engine job is not attached to the record: Stop canceled it,
		// or the store refused the write. Stop every job of the attempt group
		// (not the numeric id, which may already be reused), then settle the
		// record. Leaving it queued would make an idempotent retry replay a
		// download that can never run.
		stopped, stopErr := m.confirmAttemptStopped(context.WithoutCancel(ctx), job)
		m.abandonLaunchWindow(job.ID, job.Group, fmt.Errorf("%w: %w", errLaunchWindowLost, err), stopErr == nil && stopped)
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
		// Stop may have moved the record to stopping while sync/copy was in
		// flight. The engine has now confirmed that no job remains; finish the
		// user's pause instead of leaving a stopping/uncertain record.
		if current, ok := m.store.Job(id); ok && current.Group == group && current.Status == store.StatusStopping {
			m.markCanceled(current, "")
			return
		}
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
	cleared := false
	if err := m.store.UpdateJob(id, func(j *store.Job) bool {
		if j.Group != group || !j.LaunchUncertain {
			return false
		}
		if j.Status != store.StatusFailed && j.Status != store.StatusCanceled && j.Status != store.StatusInterrupted && j.Status != store.StatusDone {
			return false
		}
		j.LaunchUncertain = false
		cleared = true
		return true
	}); err != nil {
		log.Printf("jobs: clear launch uncertainty for %s: %v", id, err)
	}
	if cleared {
		// The caller cleared the marker only after a confirmed stop, so the
		// attempt cannot still be writing.
		m.releaseSpace(id, group)
	}
}

// Stop asks the engine to stop an attempt and moves the record to stopping.
// The record does not become canceled until the stop is confirmed: a numeric
// rclone job id is not safe after a restart (ids are reused), so the stop goes
// through the unique attempt group and the status answer is checked for that
// group/executeId. A running stop is confirmed by Poll or Recover later.
func (m *Manager) Stop(ctx context.Context, id string) (string, error) {
	job, ok := m.store.Job(id)
	if !ok {
		return "", fmt.Errorf("job %s not found", id)
	}
	if job.Status == store.StatusStopping {
		// A repeated stop is harmless and must not reopen a terminal result.
		return "", nil
	}
	if job.Status != store.StatusRunning && job.Status != store.StatusQueued {
		return "", ErrConflict
	}

	// Enter stopping before asking the engine: a concurrent launch checks the
	// status under createMu, so it either has not started (and will not) or
	// its launch marker is already visible. The callback reads the live record
	// to close that race.
	launching := false
	moved := false
	err := m.store.UpdateJob(id, func(j *store.Job) bool {
		if j.Group != job.Group || j.Status != job.Status || j.RcloneJobID != job.RcloneJobID {
			return false
		}
		if j.Status != store.StatusRunning && j.Status != store.StatusQueued {
			return false
		}
		launching = j.LaunchUncertain || m.isLaunching(j.ID)
		j.Status = store.StatusStopping
		j.Error = ""
		j.ErrorTitle = ""
		j.ErrorAdvice = ""
		j.ErrorDetail = ""
		j.FinishedAt = time.Time{}
		moved = true
		return true
	})
	if err != nil {
		return "", err
	}
	if !moved {
		// Another path may have finished the attempt (a finalize or an earlier
		// stop). A terminal result or an already stopping record satisfies the
		// user's request; a different, newer attempt is a real conflict.
		current, ok := m.store.Job(id)
		if ok && current.Group == job.Group {
			switch current.Status {
			case store.StatusStopping, store.StatusDone, store.StatusPartial,
				store.StatusFailed, store.StatusCanceled, store.StatusInterrupted:
				return "", nil
			}
		}
		return "", ErrConflict
	}
	m.resetStatusError(id)

	if job.Group != "" {
		if stopErr := m.stopGroup(ctx, job.Group); stopErr != nil {
			// The engine may still be writing. Keep stopping and let the poll
			// loop confirm later instead of reporting a false cancellation.
			log.Printf("jobs: stop %s: cannot confirm the stop yet: %v", id, stopErr)
			return "", nil
		}
	}
	if launching {
		// sync/copy is in flight; its owner stops the fresh engine job after
		// losing the markRunning race, then the poll loop settles the record.
		return "", nil
	}

	status, found, findErr := m.findAttempt(ctx, job)
	if findErr != nil {
		log.Printf("jobs: stop %s: cannot confirm the transfer is gone: %v", id, findErr)
		return "", nil
	}
	if !found {
		m.markCanceled(job, "")
		return "", nil
	}
	if !status.Finished {
		// The engine accepted the stop but the transfer has not stopped yet.
		return "", nil
	}
	if status.Success {
		m.finalize(job, status)
		return "", nil
	}
	m.markCanceled(job, status.Error)
	return "", nil
}

func (m *Manager) launch(ctx context.Context, job store.Job, ignoreExisting, immutable bool) (int64, string, error) {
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
		// so skip every destination file that already exists.
		config["IgnoreExisting"] = true
	}
	if immutable {
		// Kept for API compatibility with a potential future conflict mode.
		// Current resume uses IgnoreExisting instead: Immutable turns a
		// differing file into a fatal error and makes retry a dead end.
		config["Immutable"] = true
	}
	// Leave a tenth of the destination free and keep a per-volume reservation:
	// rclone stops gracefully when the limit is reached instead of failing
	// every remaining file with ENOSPC, and two jobs cannot claim the same
	// remaining bytes. A failed measurement fails the launch closed.
	limit, err := m.reserveForLaunch(job)
	if err != nil {
		return 0, "", err
	}
	config["MaxTransfer"] = limit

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
		// The answer may have been lost after rclone accepted the call. The
		// reservation stays until the attempt group is confirmed stopped.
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

// markLocalLaunchFailure settles an attempt that failed before sync/copy was
// sent. If Stop landed during the check, the record is already stopping and
// must be canceled, not left uncertain: no engine request exists.
func (m *Manager) markLocalLaunchFailure(id, group string, cause error) {
	m.resetStatusError(id)
	raw := cause.Error()
	log.Printf("jobs: job %s failed before launch: %s", id, raw)
	updated := false
	if err := m.store.UpdateJob(id, func(j *store.Job) bool {
		if j.Group != group || (j.Status != store.StatusQueued && j.Status != store.StatusStopping) {
			return false
		}
		stopping := j.Status == store.StatusStopping
		j.LaunchUncertain = false
		j.LaunchAnchorConfirmed = false
		j.LaunchExecuteID = ""
		j.IdempotencyKey = ""
		j.FinishedAt = time.Now().UTC()
		if stopping {
			j.Status = store.StatusCanceled
			j.Error = ""
			j.ErrorTitle = ""
			j.ErrorAdvice = ""
			j.ErrorDetail = ""
		} else {
			j.Status = store.StatusFailed
			explanation := humanize.Explain(raw)
			j.Error = "Не удалось начать скачивание."
			if explanation.Title != "" {
				j.Error = explanation.Title
			}
			j.ErrorTitle = explanation.Title
			j.ErrorAdvice = explanation.Advice
			j.ErrorDetail = raw
		}
		updated = true
		return true
	}); err != nil {
		log.Printf("jobs: mark %s local launch failure: %v", id, err)
	}
	if updated {
		m.releaseSpace(id, group)
	}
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
	updated := false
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
			j.ErrorAdvice = "Папка остаётся занятой, пока движок не подтвердит остановку. Дождитесь восстановления связи или перезапуска движка."
		}
		j.ErrorDetail = raw
		j.FinishedAt = time.Now().UTC()
		updated = true
		return true
	}); err != nil {
		log.Printf("jobs: mark %s failed: %v", id, err)
	}
	if updated && !uncertain {
		// A confirmed stopped launch cannot write: its share is free again.
		m.releaseSpace(id, group)
	}
}

// errNoAttemptGroup means a legacy record has no attempt group, so the app
// cannot safely address its engine job: numeric ids are reused after a
// restart. The caller keeps the job running rather than risking a foreign job.
var errNoAttemptGroup = errors.New("attempt has no group")

// stopAttemptGroup stops every engine job of the record's attempt. It never
// uses the numeric job id: after an rclone restart that id may name a foreign
// job, while the unique attempt group cannot.
func (m *Manager) stopAttemptGroup(ctx context.Context, job store.Job) error {
	if job.Group == "" {
		return errNoAttemptGroup
	}
	return m.stopGroup(ctx, job.Group)
}

// confirmAttemptStopped stops the attempt group and verifies that no live job
// of it remains. job/stopgroup only asks the engine to stop: it returns before
// the transfer has necessarily finished. Never release the destination or its
// space budget on the stop call alone.
func (m *Manager) confirmAttemptStopped(ctx context.Context, job store.Job) (bool, error) {
	// A request cancellation must not abort the confirmation after the stop
	// request was already accepted: the destination stays blocked otherwise.
	ctx = context.WithoutCancel(ctx)
	if err := m.stopAttemptGroup(ctx, job); err != nil {
		return false, err
	}
	stopped, _, err := m.probeAttemptStopped(ctx, job)
	if err != nil {
		return false, err
	}
	return stopped, nil
}

// confirmLaunchUncertain is the only safe settlement for a lost sync/copy
// response. An empty job/list is not proof: rclone can create the job after
// the check. The group is released only when a job is observed finishing, or
// when the rclone instance changed (the instance that received the request no
// longer exists).
func (m *Manager) confirmLaunchUncertain(ctx context.Context, job store.Job) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	if err := m.stopAttemptGroup(ctx, job); err != nil {
		return false, err
	}
	status, found, err := m.findAttempt(ctx, job)
	if err != nil {
		return false, err
	}
	if found {
		return status.Finished, nil
	}
	if job.LaunchExecuteID == "" || !job.LaunchAnchorConfirmed {
		return false, nil
	}
	list, err := m.listJobs(ctx)
	if err != nil {
		return false, err
	}
	if list.ExecuteID == "" || list.ExecuteID == job.LaunchExecuteID {
		return false, nil
	}
	// A new rclone instance cannot create a job from the old request.
	return true, nil
}

// engineExecuteID returns the current rclone instance identity.
func (m *Manager) engineExecuteID(ctx context.Context) (string, error) {
	list, err := m.listJobs(ctx)
	if err != nil {
		return "", err
	}
	if list.ExecuteID == "" {
		return "", errors.New("rclone did not report executeId")
	}
	return list.ExecuteID, nil
}

// establishLaunchExecuteID records the engine instance before sync/copy. A
// launch without a persisted identity must not be sent at all: if its answer
// is lost, there would be no safe way to distinguish the old request from a
// later instance and the folder could stay blocked for ever.
func (m *Manager) establishLaunchExecuteID(ctx context.Context, job store.Job) error {
	executeID, err := m.engineExecuteID(ctx)
	if err != nil {
		return fmt.Errorf("read engine identity: %w", err)
	}
	updated := false
	if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		if j.Group != job.Group || j.Status != store.StatusQueued {
			return false
		}
		j.LaunchExecuteID = executeID
		j.LaunchAnchorConfirmed = false
		updated = true
		return true
	}); err != nil {
		return fmt.Errorf("save engine identity: %w", err)
	}
	if !updated {
		return ErrConflict
	}
	return nil
}

// refreshLaunchAnchor replaces the pre-launch identity with the instance
// observed after a failed sync/copy. The request may have reached a different
// instance than the one read before the send; only the post-failure instance
// is a safe anchor for a future restart check.
func (m *Manager) refreshLaunchAnchor(ctx context.Context, job store.Job) error {
	executeID, readErr := m.engineExecuteID(ctx)
	if readErr != nil {
		executeID = ""
	}
	updated := false
	if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		if j.Group != job.Group || (j.Status != store.StatusQueued && j.Status != store.StatusStopping) {
			return false
		}
		j.LaunchExecuteID = executeID
		j.LaunchAnchorConfirmed = readErr == nil && executeID != ""
		updated = true
		return true
	}); err != nil {
		return fmt.Errorf("save post-launch engine identity: %w", err)
	}
	if !updated {
		return ErrConflict
	}
	return readErr
}

// stopGroup asks rclone to stop every running job of one attempt. rclone
// answers success when the stop request was accepted; it does not prove that
// the transfer has finished. Use confirmAttemptStopped before releasing a
// destination or a space reservation.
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
	stopped, err := m.confirmLaunchUncertain(ctx, job)
	if err != nil {
		return false, err
	}
	if !stopped {
		return false, nil
	}
	cleared, err := m.clearLaunchUncertain(job.ID, job.Group)
	if err != nil {
		return false, err
	}
	// Another path (for example a concurrent Recover) may already have cleared
	// the marker for the same attempt; that is not a conflict.
	if !cleared {
		current, ok := m.store.Job(job.ID)
		if !ok || current.Group != job.Group || current.LaunchUncertain {
			return false, nil
		}
	}
	// The attempt group is confirmed stopped, so its disk share is free.
	m.releaseSpace(job.ID, job.Group)
	return true, nil
}

// ensureLaunchAnchor gives legacy uncertain records a post-restart baseline.
// It deliberately does not release the folder; a later engine change is what
// makes release safe.
func (m *Manager) ensureLaunchAnchor(ctx context.Context, job store.Job) {
	if job.LaunchAnchorConfirmed {
		return
	}
	executeID, err := m.engineExecuteID(ctx)
	if err != nil || executeID == "" {
		return
	}
	_ = m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		if j.Group != job.Group || !j.LaunchUncertain || j.LaunchAnchorConfirmed {
			return false
		}
		j.LaunchExecuteID = executeID
		j.LaunchAnchorConfirmed = true
		return true
	})
}

// settleUncertainJob releases a terminal uncertain launch only after the
// group is observed finished or the rclone instance changed. An empty same-
// instance scan deliberately leaves it blocked.
func (m *Manager) settleUncertainJob(ctx context.Context, job store.Job) bool {
	m.ensureLaunchAnchor(ctx, job)
	settled, err := m.confirmLaunchUncertain(ctx, job)
	if err != nil {
		log.Printf("jobs: settle uncertain launch %s: %v", job.ID, err)
		return false
	}
	if !settled {
		// The engine is reachable but cannot prove the launch is gone. Keep
		// the destination blocked; this is not an engine outage.
		return true
	}
	updated := false
	if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		if j.Group != job.Group || !j.LaunchUncertain {
			return false
		}
		j.LaunchUncertain = false
		updated = true
		return true
	}); err != nil {
		log.Printf("jobs: clear uncertain launch %s: %v", job.ID, err)
		return false
	}
	if updated {
		m.releaseSpace(job.ID, job.Group)
	}
	return true
}

// Poll refreshes every running job once. It reports whether rclone answered
// every status request: false means the engine is unreachable, so Run backs off
// instead of hammering a socket that is still starting.
func (m *Manager) Poll(ctx context.Context) bool {
	m.retryPendingSpace()
	reachable := true
	for _, job := range m.store.Jobs() {
		if job.LaunchUncertain && job.Status != store.StatusQueued && job.Status != store.StatusStopping {
			if !m.settleUncertainJob(ctx, job) {
				reachable = false
			}
			continue
		}
		if job.Status == store.StatusStopping {
			if !m.pollStopping(ctx, job) {
				reachable = false
			}
			continue
		}
		if job.Status == store.StatusVerifying {
			// The automatic destination check is asynchronous; Poll only
			// restarts it if the process restarted or a goroutine was lost.
			m.startVerify(job)
			continue
		}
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
	m.ensureLaunchAnchor(ctx, job)
	stopped, err := m.confirmLaunchUncertain(ctx, job)
	if err != nil || !stopped {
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
				stopped, stopErr := m.confirmAttemptStopped(ctx, job)
				if stopErr != nil || !stopped {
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
			stopped, stopErr := m.confirmAttemptStopped(ctx, job)
			if stopErr != nil || !stopped {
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

// interruptAfterConfirmedStop settles an attempt after job/stopgroup succeeded.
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

// finalize records the result of a finished engine job. A failed transfer is
// terminal at once. A successful one first becomes verifying: the destination
// must be compared with the source before done/partial is written, otherwise a
// skipped existing file could look like a complete download.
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

	verify := false
	updated := false
	if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		// The attempt must still be the one the status belongs to: a stale
		// poll after Stop→Resume must not finalise the new attempt. Stop moves
		// a live record to stopping, so a completed transfer may finalise from
		// either state.
		if (j.Status != store.StatusRunning && j.Status != store.StatusStopping) ||
			j.Group != job.Group || j.RcloneJobID != job.RcloneJobID {
			return false
		}
		j.FailureCount = len(report.Error)
		if len(report.Error) > maxStoredFailures {
			j.Failures = append([]string(nil), report.Error[:maxStoredFailures]...)
		} else {
			j.Failures = append([]string(nil), report.Error...)
		}
		if raw != "" {
			j.Status = store.StatusFailed
			j.FinishedAt = time.Now().UTC()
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
			// MaxTransfer is a hard cutoff. It means the transfer needs more
			// space than this attempt reserved, not that a file is corrupt;
			// report partial so the user can free space or choose a folder.
			if strings.Contains(strings.ToLower(raw), "max transfer") || strings.Contains(strings.ToLower(raw), "max-transfer") {
				j.Status = store.StatusPartial
				j.Error = "Не хватило лимита свободного места"
				j.ErrorTitle = j.Error
				j.ErrorAdvice = "Освободите место или выберите другую папку и повторите."
			}
			updated = true
			return true
		}
		j.Status = store.StatusVerifying
		j.Error = ""
		j.ErrorTitle = ""
		j.ErrorAdvice = ""
		j.ErrorDetail = ""
		verify = true
		updated = true
		return true
	}); err != nil {
		log.Printf("jobs: save final state for %s: %v", job.ID, err)
		return
	}
	if !updated {
		// A stale status answer lost the CAS; do not release the new attempt's
		// reservation through the old group.
		return
	}
	// The transfer stopped writing: the disk budget is free even while the
	// destination check is still running.
	m.releaseSpace(job.ID, job.Group)
	// The job will not be polled as running again: do not keep its grace state.
	m.resetStatusError(job.ID)
	if verify {
		m.startVerify(job)
	}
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
	updated := false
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
		updated = true
		return true
	}); err != nil {
		log.Printf("jobs: mark %s interrupted: %v", job.ID, err)
	}
	if updated {
		m.releaseSpace(job.ID, job.Group)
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
	case store.StatusDone, store.StatusPartial, store.StatusFailed, store.StatusInterrupted:
	default:
		return store.CheckResult{}, ErrConflict
	}
	if job.LaunchUncertain {
		// An unconfirmed launch may still be writing. Comparing a moving tree
		// would produce a misleading result.
		return store.CheckResult{}, ErrConflict
	}
	if job.Check != nil {
		return store.CheckResult{}, ErrConflict
	}

	callCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	result, err := m.checkDestination(callCtx, job, true, false)
	if err != nil {
		return store.CheckResult{}, err
	}
	differences := result.MissingOnDst + result.Differ + result.Broken
	if err := m.store.UpdateJob(id, func(j *store.Job) bool {
		j.Check = &result
		// A manual check can prove that an earlier partial result was only a
		// transient verification failure. It can also reveal a difference in a
		// job previously marked done; never keep a silent done in that case.
		if j.Status == store.StatusPartial && differences == 0 && result.HashType != "none" {
			j.Status = store.StatusDone
			j.Warning = ""
			j.Error = ""
			j.ErrorTitle = ""
			j.ErrorAdvice = ""
			j.ErrorDetail = ""
			j.FinishedAt = time.Now().UTC()
		} else if j.Status == store.StatusDone && differences > 0 {
			j.Status = store.StatusPartial
			j.Warning = ""
			j.Error = "Скачались не все файлы"
			j.ErrorTitle = j.Error
			j.ErrorAdvice = "Повторите: недостающие файлы будут скачаны, существующие — не перезаписаны."
		}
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
	limit, _, ok := sizeLimit(disk.TransferLimit(free))
	return limit, ok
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
