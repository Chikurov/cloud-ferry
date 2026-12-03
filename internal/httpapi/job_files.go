package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloudferry/internal/jobs"
	"cloudferry/internal/store"
)

// Contract of GET /api/jobs/{id}/files?offset=&limit=
//
// The answer is one page of the source tree of a job, with the destination
// overlaid on it: a file currently transferred by rclone is "active" even when
// it already exists in Dest (a resumed job updates it in place), a file
// present in Dest but not active is "done", everything else is "pending". The
// list is built from the selected source (SourcePaths/SourceFiles, or the legacy
// Source), never from Dest alone, so an active job can show what is still
// waiting. A stopping job keeps the active overlay until the engine confirms
// the stop; partial and other terminal results show the final destination
// state. The page is cut only after the whole known list is sorted, therefore
// offset and limit are stable for an unchanged source.
const (
	jobFilesDefaultLimit = 100
	jobFilesMaxLimit     = 100
	jobFilesMaxDepth     = 64

	jobFileStateDone    = "done"
	jobFileStateActive  = "active"
	jobFileStatePending = "pending"
)

// The bounds below are variables so tests can use small values instead of
// building five thousand files.
var (
	jobFilesMaxTotal      = 5000
	jobFilesMaxDirs       = 2000
	jobFilesMaxDirEntries = 20000
	jobFilesTimeout       = 20 * time.Second
	jobFilesCallTimeout   = 10 * time.Second
	jobFilesStatsTimeout  = 5 * time.Second
)

// jobFileEntry is one file of the source tree. Path is relative to Dest, uses
// forward slashes on every platform and never escapes Dest.
type jobFileEntry struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	State string `json:"state"`
}

// jobFilesResponse is the answer of GET /api/jobs/{id}/files.
//
// Count is the number of files in this page. Total is how many files are known
// (the whole list, not just this page). HasMore says another page exists.
// Truncated means the known list itself is incomplete: the traversal hit its
// file cap, a deadline or a partial listing error. Exactly a full cap without
// an extra file is not truncation.
//
// Partial narrows Truncated down to a list that is incomplete for a technical
// reason: a folder or exact file could not be read, a call timed out, or a
// traversal limit was reached. A plain file cap keeps Partial false, so a UI
// can say "some folders were not read" instead of "too many files".
type jobFilesResponse struct {
	Files     []jobFileEntry `json:"files"`
	Offset    int            `json:"offset"`
	Limit     int            `json:"limit"`
	Count     int            `json:"count"`
	Total     int            `json:"total"`
	HasMore   bool           `json:"hasMore"`
	Truncated bool           `json:"truncated"`
	Partial   bool           `json:"partial"`
}

// --- source manifest cache --------------------------------------------------
//
// Listing the source tree is the expensive part of GET /api/jobs/{id}/files:
// one operations/list per folder. The live transfer view polls every open page
// every few seconds, so the tree is kept in memory per job and source
// fingerprint. Only the tree is cached; the destination and active overlays
// are rebuilt for every answer because both change between two polls.

const (
	// jobFilesManifestTTL is how long a complete source tree is reused. The
	// source of a job does not change while the job exists.
	jobFilesManifestTTL = 30 * time.Minute
	// jobFilesPartialManifestTTL is deliberately shorter: a listing error or
	// the traversal cap may be temporary, so a recovered folder becomes
	// visible again soon.
	jobFilesPartialManifestTTL = time.Minute
	// jobFilesErrorManifestTTL only coalesces a burst of failing polls. A
	// source that could not be read at all is retried shortly instead of
	// staying an error for the whole manifest TTL.
	jobFilesErrorManifestTTL = 10 * time.Second
	// jobFilesManifestMaxJobs bounds the cache independently of the number of
	// stored jobs. One manifest holds at most jobFilesMaxTotal files.
	jobFilesManifestMaxJobs = 16
)

// jobFilesManifestEntry is one file of the source tree. The state is absent on
// purpose: done/active depends on the current destination and transfer.
type jobFilesManifestEntry struct {
	path string
	size int64
}

// jobFilesManifest is the sorted source tree of one job at one source
// fingerprint. A manifest and its entries are shared read-only by every
// request served from the cache. Partial is cached with the tree: later pages
// must keep telling the UI why the list is incomplete.
type jobFilesManifest struct {
	entries   []jobFilesManifestEntry
	truncated bool
	partial   bool
}

// jobFilesManifestKey identifies a cached tree: the owner keeps two Server
// instances (and their stores) apart, the job ID keeps records apart, and the
// fingerprint invalidates the entry when the selected source changes.
type jobFilesManifestKey struct {
	owner       *Server
	jobID       string
	fingerprint string
}

// jobFilesManifestItem is either a ready manifest or a cached load failure.
type jobFilesManifestItem struct {
	manifest  *jobFilesManifest
	err       error
	loadedAt  time.Time
	expiresAt time.Time
}

// jobFilesManifestFlight is one traversal that concurrent requests wait on.
type jobFilesManifestFlight struct {
	done     chan struct{}
	manifest *jobFilesManifest
	err      error
}

// jobFilesManifestCache is the thread-safe in-memory manifest store. The mutex
// protects the maps only; the cloud walk runs outside it.
type jobFilesManifestCache struct {
	mu         sync.Mutex
	now        func() time.Time
	ttl        time.Duration
	partialTTL time.Duration
	errorTTL   time.Duration
	max        int
	items      map[jobFilesManifestKey]jobFilesManifestItem
	flights    map[jobFilesManifestKey]*jobFilesManifestFlight
}

// jobFilesManifests is shared by every Server of this process. The owner is
// part of the key, so two servers never see each other's trees, and one
// bounded cache avoids keeping an owner registry for every short-lived server.
var jobFilesManifests = newJobFilesManifestCache(time.Now)

func newJobFilesManifestCache(now func() time.Time) *jobFilesManifestCache {
	return &jobFilesManifestCache{
		now:        now,
		ttl:        jobFilesManifestTTL,
		partialTTL: jobFilesPartialManifestTTL,
		errorTTL:   jobFilesErrorManifestTTL,
		max:        jobFilesManifestMaxJobs,
		items:      map[jobFilesManifestKey]jobFilesManifestItem{},
		flights:    map[jobFilesManifestKey]*jobFilesManifestFlight{},
	}
}

// begin returns a ready manifest, a cached failure, or the flight to wait on.
// A leader receives a new flight and must call finish; every other caller
// waits for that flight instead of starting a second traversal.
func (c *jobFilesManifestCache) begin(key jobFilesManifestKey) (*jobFilesManifest, error, *jobFilesManifestFlight, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if item, ok := c.items[key]; ok {
		if now.Before(item.expiresAt) {
			return item.manifest, item.err, nil, false
		}
		delete(c.items, key)
	}
	if flight, ok := c.flights[key]; ok {
		return nil, nil, flight, false
	}
	flight := &jobFilesManifestFlight{done: make(chan struct{})}
	c.flights[key] = flight
	return nil, nil, flight, true
}

// finish publishes the result to the waiters and stores it for later pages.
// The flight fields are written before done is closed, so a waiter that reads
// them after <-done sees the completed result without holding the mutex.
func (c *jobFilesManifestCache) finish(key jobFilesManifestKey, flight *jobFilesManifestFlight, manifest *jobFilesManifest, loadErr error) {
	c.mu.Lock()
	if current, ok := c.flights[key]; ok && current == flight {
		delete(c.flights, key)
	}
	flight.manifest = manifest
	flight.err = loadErr
	now := c.now()
	switch {
	case loadErr != nil:
		c.storeLocked(key, jobFilesManifestItem{err: loadErr, loadedAt: now, expiresAt: now.Add(c.errorTTL)})
	case manifest != nil:
		ttl := c.ttl
		if manifest.truncated || manifest.partial {
			ttl = c.partialTTL
		}
		c.storeLocked(key, jobFilesManifestItem{manifest: manifest, loadedAt: now, expiresAt: now.Add(ttl)})
	}
	c.mu.Unlock()
	close(flight.done)
}

// storeLocked drops expired entries first, then the oldest one when the cache
// is full. Refreshing an existing key never evicts a different job.
func (c *jobFilesManifestCache) storeLocked(key jobFilesManifestKey, item jobFilesManifestItem) {
	now := c.now()
	for staleKey, stale := range c.items {
		if !now.Before(stale.expiresAt) {
			delete(c.items, staleKey)
		}
	}
	if _, exists := c.items[key]; !exists && len(c.items) >= c.max {
		var oldestKey jobFilesManifestKey
		var oldest time.Time
		first := true
		for candidate, candidateItem := range c.items {
			if first || candidateItem.loadedAt.Before(oldest) {
				oldestKey, oldest, first = candidate, candidateItem.loadedAt, false
			}
		}
		delete(c.items, oldestKey)
	}
	c.items[key] = item
}

// jobFilesManifestFor returns the source manifest of a job, walking the source
// at most once per job and fingerprint. A request that walks away does not
// cancel the traversal the other waiting requests need.
func (s *Server) jobFilesManifestFor(ctx context.Context, job store.Job, fingerprint string, src jobFilesSource) (*jobFilesManifest, error) {
	key := jobFilesManifestKey{owner: s, jobID: job.ID, fingerprint: fingerprint}
	manifest, cachedErr, flight, leader := jobFilesManifests.begin(key)
	if manifest != nil || cachedErr != nil {
		return manifest, cachedErr
	}
	if !leader {
		select {
		case <-flight.done:
			return flight.manifest, flight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	manifest, err := s.loadJobFilesManifest(job.ID, src)
	jobFilesManifests.finish(key, flight, manifest, err)
	return manifest, err
}

// loadJobFilesManifest walks the source once under its own deadline. The walk
// is detached from the request that triggered it: the manifest is shared, so
// one closed tab must not truncate the result the waiting requests receive.
func (s *Server) loadJobFilesManifest(jobID string, src jobFilesSource) (*jobFilesManifest, error) {
	ctx, cancel := context.WithTimeout(context.Background(), jobFilesTimeout)
	defer cancel()

	walk := newJobFileWalk()
	s.walkJobFilesSource(ctx, src, walk)
	if walk.failed > 0 {
		// A partial answer is still useful: one unavailable folder must not
		// hide the files that were listed successfully. The technical cause
		// stays in the log.
		log.Printf("job files %s: %d source listings failed: %v", jobID, walk.failed, walk.firstErr)
	}
	if err := walk.fatal(); err != nil {
		return nil, err
	}

	entries := make([]jobFilesManifestEntry, 0, len(walk.entries))
	for rel, size := range walk.entries {
		entries = append(entries, jobFilesManifestEntry{path: rel, size: size})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].path < entries[j].path })
	return &jobFilesManifest{entries: entries, truncated: walk.truncated, partial: walk.partial}, nil
}

// jobFilesSourceFingerprint identifies the exact source selection of a job.
// The cache must never serve the tree of another account or another selection
// after the job record was edited. The resolved remote is included so that a
// changed account record also invalidates the entry.
func jobFilesSourceFingerprint(job store.Job, src jobFilesSource) string {
	raw, _ := json.Marshal([]any{
		job.AccountID,
		job.Source,
		job.SourcePaths,
		job.SourceFiles,
		job.ExcludedFolders,
		src.remote,
	})
	return string(raw)
}

// jobFilesSource is the cloud side of the listing. Roots are folders or exact
// files relative to remote; excluded is only used for a whole-disk job.
type jobFilesSource struct {
	remote       string
	roots        []jobFilesRoot
	excluded     []string
	legacyPrefix string
}

// jobFilesRoot is one selected folder or file. DestPrefix is where the root
// itself (not its contents) lands in Dest: a selected folder keeps its cloud
// path, while a legacy single folder is copied into the root of Dest.
type jobFilesRoot struct {
	cloudPath  string
	destPrefix string
	exactFile  bool
}

func (s *Server) handleJobFiles(w http.ResponseWriter, r *http.Request) {
	job, ok := s.cfg.Store.Job(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "Скачивание не найдено. Обновите страницу.")
		return
	}
	offset, limit, err := parseJobFilesPage(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	src := jobFilesSourceFor(job, s.cfg.Store)
	destRoot := s.jobFilesDestRoot(job)

	manifest, err := s.jobFilesManifestFor(r.Context(), job, jobFilesSourceFingerprint(job, src), src)
	if err != nil {
		// A client that walked away waits for nothing and gets no answer:
		// the traversal itself is shared and keeps running for the others.
		if r.Context().Err() != nil {
			return
		}
		s.fail(w, http.StatusBadGateway, "Не удалось прочитать список файлов в облаке. Попробуйте ещё раз.", err)
		return
	}

	var active map[string]int64
	dest := newJobFilesDest(destRoot)

	// total and hasMore describe the whole known source tree, so they come from
	// the manifest alone. Only the files of this page need a destination and
	// active lookup: walking all five thousand entries to cut one page out of
	// them would Lstat every file on every poll.
	total := len(manifest.entries)
	start := offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	if end > start {
		active = s.jobFilesActive(r.Context(), job)
	}
	page := buildJobFilePage(manifest, dest, active, src.legacyPrefix, start, end)

	writeJSON(w, http.StatusOK, jobFilesResponse{
		Files:     page,
		Offset:    offset,
		Limit:     limit,
		Count:     len(page),
		Total:     total,
		HasMore:   end < total,
		Truncated: manifest.truncated,
		Partial:   manifest.partial,
	})
}

// parseJobFilesPage reads the optional page window. A limit above the maximum
// is clamped instead of rejected (the reader asked for "as much as possible");
// a value below one is clamped up to one. Offset must be a non-negative
// integer. An empty parameter means the default.
func parseJobFilesPage(r *http.Request) (offset, limit int, err error) {
	query := r.URL.Query()
	limit = jobFilesDefaultLimit
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		value, convErr := strconv.Atoi(raw)
		if convErr != nil {
			return 0, 0, errors.New("Укажите число файлов от 1 до 100.")
		}
		switch {
		case value < 1:
			value = 1
		case value > jobFilesMaxLimit:
			value = jobFilesMaxLimit
		}
		limit = value
	}
	if raw := strings.TrimSpace(query.Get("offset")); raw != "" {
		value, convErr := strconv.Atoi(raw)
		if convErr != nil || value < 0 {
			return 0, 0, errors.New("Укажите смещение от 0.")
		}
		offset = value
	}
	return offset, limit, nil
}

// jobFilesSourceFor reconstructs what rclone was told to copy. The order
// mirrors jobs.sourceForJob: exclusions only belong to a whole-disk job, then a
// multi-folder/file selection, then the legacy single folder.
func jobFilesSourceFor(job store.Job, st *store.Store) jobFilesSource {
	var src jobFilesSource
	src.remote = jobFilesRemote(job, st)

	switch {
	case len(job.ExcludedFolders) > 0:
		src.roots = []jobFilesRoot{{}}
		src.excluded = cleanJobFileExclusions(job.ExcludedFolders)
	case len(job.SourcePaths) > 0 || len(job.SourceFiles) > 0:
		for _, raw := range job.SourcePaths {
			rel, ok := cleanJobFileCloudPath(raw)
			if !ok || rel == "" {
				continue
			}
			src.roots = append(src.roots, jobFilesRoot{cloudPath: rel, destPrefix: rel})
		}
		for _, raw := range job.SourceFiles {
			rel, ok := cleanJobFileCloudPath(raw)
			if !ok || rel == "" {
				continue
			}
			src.roots = append(src.roots, jobFilesRoot{cloudPath: rel, destPrefix: rel, exactFile: true})
		}
	case job.Source != "":
		separator := strings.IndexByte(job.Source, ':')
		if separator < 0 {
			// rclone treats a bare remote name as a whole disk.
			src.roots = []jobFilesRoot{{}}
			return src
		}
		rel, ok := cleanJobFileCloudPath(job.Source[separator+1:])
		if !ok {
			return src
		}
		if rel == "" {
			src.roots = []jobFilesRoot{{}}
			return src
		}
		// The legacy form copies the contents of this folder straight into
		// Dest, so its files have no cloud prefix in the answer.
		src.legacyPrefix = rel
		src.roots = []jobFilesRoot{{cloudPath: rel}}
	}
	return src
}

// jobFilesRemote returns the rclone remote of the job. The recorded Source is
// authoritative; the account is only a fallback for records that somehow lost
// it.
func jobFilesRemote(job store.Job, st *store.Store) string {
	if separator := strings.IndexByte(job.Source, ':'); separator > 0 {
		return job.Source[:separator]
	}
	if job.Source != "" && !strings.Contains(job.Source, ":") {
		return job.Source
	}
	if job.AccountID != "" && st != nil {
		if account, ok := st.Account(job.AccountID); ok {
			return account.Remote
		}
	}
	return ""
}

// jobFilesDestRoot returns the validated destination folder, or an empty string
// when it cannot be inspected. A missing or invalid Dest must not fail the
// answer: the source can still be shown as pending.
func (s *Server) jobFilesDestRoot(job store.Job) string {
	if strings.TrimSpace(job.Dest) == "" {
		return ""
	}
	root, err := s.cleanDestPath(job.Dest)
	if err != nil {
		return ""
	}
	return root
}

// --- source traversal -------------------------------------------------------

type jobFileWalk struct {
	entries   map[string]int64
	truncated bool
	partial   bool
	stop      bool

	attempted int
	listed    int
	failed    int
	firstErr  error
	dirs      int
}

func newJobFileWalk() *jobFileWalk {
	return &jobFileWalk{entries: make(map[string]int64)}
}

// markPartial records an incomplete list that is not just the file cap: a
// folder or exact file could not be read, a call ran out of time, or a
// traversal limit was reached. Every partial list is also truncated.
func (w *jobFileWalk) markPartial() {
	w.truncated = true
	w.partial = true
}

// fatal reports a total source failure: at least one root was attempted, none
// could be listed and nothing was added. Partial failures are not fatal.
func (w *jobFileWalk) fatal() error {
	if w.attempted > 0 && w.listed == 0 && w.failed > 0 {
		return w.firstErr
	}
	return nil
}

// add records one destination-relative file. Reaching the cap only counts as
// truncation when an extra, still unseen file exists; exactly the cap is a
// complete list.
func (w *jobFileWalk) add(rel string, size int64) {
	if w.stop || !jobFileRelSafe(rel) {
		return
	}
	if _, exists := w.entries[rel]; exists {
		return
	}
	if len(w.entries) >= jobFilesMaxTotal {
		w.truncated = true
		w.stop = true
		return
	}
	if size < 0 {
		size = 0
	}
	w.entries[rel] = size
}

func (s *Server) walkJobFilesSource(ctx context.Context, src jobFilesSource, walk *jobFileWalk) {
	if len(src.roots) == 0 {
		return
	}
	if src.remote == "" {
		walk.attempted = len(src.roots)
		walk.failed = len(src.roots)
		walk.firstErr = errors.New("job source remote is unknown")
		return
	}
	for _, root := range src.roots {
		if walk.stop || ctx.Err() != nil {
			if ctx.Err() != nil {
				walk.markPartial()
			}
			return
		}
		walk.attempted++
		if root.exactFile {
			s.walkJobFileExact(ctx, src.remote, root, walk)
			continue
		}
		s.walkJobFileFolder(ctx, src.remote, root, src.excluded, walk)
	}
}

// walkJobFileExact handles a file from SourceFiles. The selection is
// authoritative, so a transient stat failure still leaves the file visible as
// pending with an unknown size instead of dropping it.
func (s *Server) walkJobFileExact(ctx context.Context, remote string, root jobFilesRoot, walk *jobFileWalk) {
	size, err := s.jobFileStat(ctx, remote, root.cloudPath)
	if err != nil {
		if ctx.Err() != nil || !jobs.IsMissingSource(err) {
			walk.markPartial()
		}
		size = 0
	}
	walk.listed++
	walk.add(root.destPrefix, size)
}

// walkJobFileFolder lists one selected folder tree breadth-first. Each
// directory is a separate operations/list call, so one broken subfolder does
// not discard the rest of the tree and excluded folders are never descended
// into.
func (s *Server) walkJobFileFolder(ctx context.Context, remote string, root jobFilesRoot, excluded []string, walk *jobFileWalk) {
	type pendingDir struct {
		cloud string
		depth int
	}
	queue := []pendingDir{{cloud: root.cloudPath}}
	for len(queue) > 0 {
		if walk.stop {
			return
		}
		if ctx.Err() != nil {
			walk.markPartial()
			return
		}
		dir := queue[0]
		queue = queue[1:]
		if dir.depth > jobFilesMaxDepth {
			walk.markPartial()
			continue
		}
		walk.dirs++
		if walk.dirs > jobFilesMaxDirs {
			walk.markPartial()
			walk.stop = true
			return
		}

		items, err := s.jobFileListDir(ctx, remote, dir.cloud)
		if err != nil {
			walk.failed++
			walk.markPartial()
			if walk.firstErr == nil {
				walk.firstErr = err
			}
			if ctx.Err() != nil {
				walk.stop = true
				return
			}
			continue
		}
		walk.listed++

		for i := range items {
			if items[i].Name == "" && items[i].Path != "" {
				items[i].Name = path.Base(items[i].Path)
			}
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
		capped := false
		if len(items) > jobFilesMaxDirEntries {
			items = items[:jobFilesMaxDirEntries]
			capped = true
		}
		for _, item := range items {
			if walk.stop {
				return
			}
			if !jobFileSafeName(item.Name) {
				// The name cannot be represented below Dest, so the file is
				// dropped. The list is incomplete either way and must not
				// pretend otherwise: the UI has to say so.
				walk.markPartial()
				continue
			}
			cloudRel := path.Join(dir.cloud, item.Name)
			if jobFileExcluded(cloudRel, excluded) {
				continue
			}
			if item.IsDir {
				queue = append(queue, pendingDir{cloud: cloudRel, depth: dir.depth + 1})
				continue
			}
			destRel, ok := jobFileDestRel(root, cloudRel)
			if !ok {
				continue
			}
			walk.add(destRel, item.Size)
		}
		if capped {
			walk.markPartial()
			walk.stop = true
			return
		}
	}
}

type jobFileListItem struct {
	Path  string `json:"Path"`
	Name  string `json:"Name"`
	Size  int64  `json:"Size"`
	IsDir bool   `json:"IsDir"`
}

func (s *Server) jobFileListDir(parent context.Context, remote, dir string) ([]jobFileListItem, error) {
	ctx, cancel := context.WithTimeout(parent, jobFilesCallTimeout)
	defer cancel()
	var out struct {
		List []jobFileListItem `json:"list"`
	}
	req := map[string]any{
		"fs":     remote + ":",
		"remote": dir,
		"opt":    map[string]any{"showHash": false},
	}
	if err := s.cfg.Rclone.Call(ctx, "operations/list", req, &out); err != nil {
		return nil, err
	}
	return out.List, nil
}

func (s *Server) jobFileStat(parent context.Context, remote, file string) (int64, error) {
	ctx, cancel := context.WithTimeout(parent, jobFilesCallTimeout)
	defer cancel()
	var out struct {
		Item *struct {
			Size int64 `json:"Size"`
		} `json:"item"`
	}
	req := map[string]any{"fs": remote + ":", "remote": file}
	if err := s.cfg.Rclone.Call(ctx, "operations/stat", req, &out); err != nil {
		return 0, err
	}
	if out.Item == nil {
		return 0, nil
	}
	return out.Item.Size, nil
}

// jobFileDestRel maps a cloud path to the path inside Dest. A selected root
// keeps its cloud path; a legacy folder root has an empty prefix because rclone
// copies its contents into Dest itself.
func jobFileDestRel(root jobFilesRoot, cloudRel string) (string, bool) {
	suffix := cloudRel
	if root.cloudPath != "" {
		switch {
		case cloudRel == root.cloudPath:
			suffix = ""
		case strings.HasPrefix(cloudRel, root.cloudPath+"/"):
			suffix = strings.TrimPrefix(cloudRel, root.cloudPath+"/")
		default:
			return "", false
		}
	}
	rel := path.Join(root.destPrefix, suffix)
	if !jobFileRelSafe(rel) {
		return "", false
	}
	return rel, true
}

// cleanJobFileCloudPath normalises a source path relative to the cloud root.
// It rejects traversal instead of letting a stored record escape the root.
func cleanJobFileCloudPath(raw string) (string, bool) {
	raw = strings.TrimLeft(raw, "/")
	raw = strings.TrimRight(raw, "/")
	if raw == "" {
		return "", true
	}
	if len(raw) > maxSourcePathLen || strings.ContainsRune(raw, 0) {
		return "", false
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func cleanJobFileExclusions(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		rel, ok := cleanJobFileCloudPath(item)
		if !ok || rel == "" {
			continue
		}
		out = append(out, rel)
	}
	return out
}

// jobFileSafeName keeps one direct child name. The cloud answer is untrusted:
// a name with a separator would otherwise let the traversal join or leave the
// folder. A name that is not safe is dropped, and the caller marks the walk
// partial because that file cannot appear in the answer.
func jobFileSafeName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\\") && !strings.ContainsRune(name, 0)
}

// jobFileRelSafe reports whether rel is a clean path relative to Dest: no empty
// or dot segments and no leading slash.
func jobFileRelSafe(rel string) bool {
	if rel == "" || rel == "." || strings.HasPrefix(rel, "/") {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// jobFileExcluded reports whether a cloud-relative path is an excluded folder
// or lives inside one.
func jobFileExcluded(cloudRel string, excluded []string) bool {
	for _, item := range excluded {
		if cloudRel == item || strings.HasPrefix(cloudRel, item+"/") {
			return true
		}
	}
	return false
}

// --- destination overlay ----------------------------------------------------

// jobFilesLstat is the destination lookup used by the overlay. It is a
// package variable only so tests can count or fail lookups; production always
// uses os.Lstat.
var jobFilesLstat = os.Lstat

// jobFilesDest checks files below Dest without following any symlink. Every
// component is inspected with Lstat, so a symlinked parent can never make
// outside content look downloaded.
type jobFilesDest struct {
	root  string
	lstat func(string) (os.FileInfo, error)
}

func newJobFilesDest(root string) *jobFilesDest {
	if root == "" {
		return nil
	}
	return &jobFilesDest{root: root, lstat: jobFilesLstat}
}

func (d *jobFilesDest) stat(rel string) (int64, bool) {
	if d == nil || !jobFileRelSafe(rel) {
		return 0, false
	}
	parts := strings.Split(rel, "/")
	current := ""
	for i, part := range parts {
		current = path.Join(current, part)
		full := filepath.Join(d.root, filepath.FromSlash(current))
		info, err := d.lstat(full)
		if err != nil {
			return 0, false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return 0, false
		}
		if i == len(parts)-1 {
			if !info.Mode().IsRegular() {
				return 0, false
			}
			return info.Size(), true
		}
		if !info.IsDir() {
			return 0, false
		}
	}
	return 0, false
}

// jobFilesActive returns the files rclone is transferring right now. Only the
// exact group of this job is asked for; a failed call or an unknown group means
// there is no reliable active state, so the answer stays done/pending.
func (s *Server) jobFilesActive(parent context.Context, job store.Job) map[string]int64 {
	// A stopping job may still be writing until the engine confirms the stop,
	// so its files must not all look done. Verifying has no transfer to show.
	if s.cfg.Rclone == nil || (job.Status != store.StatusRunning && job.Status != store.StatusStopping) || job.Group == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, jobFilesStatsTimeout)
	defer cancel()
	var stats struct {
		Transferring []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"transferring"`
	}
	if err := s.cfg.Rclone.Call(ctx, "core/stats", map[string]any{"group": job.Group}, &stats); err != nil {
		return nil
	}
	active := make(map[string]int64, len(stats.Transferring))
	for _, item := range stats.Transferring {
		name := strings.TrimPrefix(item.Name, "./")
		name = strings.TrimLeft(name, "/")
		if !jobFileRelSafe(name) {
			continue
		}
		active[name] = item.Size
	}
	return active
}

func jobFileActive(active map[string]int64, rel, legacyPrefix string) (int64, bool) {
	if len(active) == 0 {
		return 0, false
	}
	if size, ok := active[rel]; ok {
		return size, true
	}
	// A legacy folder is the rclone root itself, so rclone normally reports
	// names relative to it. Accept the full cloud path too, in case it did not.
	if legacyPrefix != "" {
		if size, ok := active[path.Join(legacyPrefix, rel)]; ok {
			return size, true
		}
	}
	return 0, false
}

// buildJobFilePage applies the current destination and transfer state to one
// page of the cached source tree. Active wins over done: a resumed job copies
// over a file that already exists in Dest and rclone is updating it right now,
// so the panel must say "active" instead of showing the stale "done". The
// active map is non-empty only for a running or stopping job, so a finished
// job keeps the done/pending overlay. The destination lookup still supplies the size of a
// file that is also present there. The manifest is already sorted, so the
// answer keeps the stable order of the pagination contract without sorting
// again, and only the entries in [start, end) get a destination lookup.
func buildJobFilePage(manifest *jobFilesManifest, dest *jobFilesDest, active map[string]int64, legacyPrefix string, start, end int) []jobFileEntry {
	if start < 0 {
		start = 0
	}
	if end > len(manifest.entries) {
		end = len(manifest.entries)
	}
	if start > end {
		start = end
	}
	page := make([]jobFileEntry, 0, end-start)
	for _, file := range manifest.entries[start:end] {
		size := file.size
		state := jobFileStatePending
		destSize, inDest := dest.stat(file.path)
		if inDest {
			size = destSize
		}
		if activeSize, ok := jobFileActive(active, file.path, legacyPrefix); ok {
			state = jobFileStateActive
			if !inDest && size == 0 && activeSize > 0 {
				size = activeSize
			}
		} else if inDest {
			state = jobFileStateDone
		}
		page = append(page, jobFileEntry{Path: file.path, Size: size, State: state})
	}
	return page
}
