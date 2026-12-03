package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"cloudferry/internal/rc"
	"cloudferry/internal/store"
)

// jobFilesEngine is a scriptable rclone for the live file listing. Unlike
// fakeEngine it answers per listed remote and per stat path, which a recursive
// tree needs.
type jobFilesEngine struct {
	mu         sync.Mutex
	calls      []recordedCall
	listings   map[string][]map[string]any
	listErrors map[string]error
	statItems  map[string]map[string]any
	statErrors map[string]error
	stats      any
	statsErr   error
	listGate   chan struct{}
	listEnter  chan string
}

func newJobFilesEngine() *jobFilesEngine {
	return &jobFilesEngine{
		listings:   map[string][]map[string]any{},
		listErrors: map[string]error{},
		statItems:  map[string]map[string]any{},
		statErrors: map[string]error{},
	}
}

func (e *jobFilesEngine) Call(ctx context.Context, method string, in, out any) error {
	call := recordedCall{method: method}
	if typed, ok := in.(map[string]any); ok {
		call.input = typed
	}
	e.mu.Lock()
	e.calls = append(e.calls, call)
	e.mu.Unlock()

	var response any
	switch method {
	case "operations/list":
		remote, _ := call.input["remote"].(string)
		e.mu.Lock()
		err := e.listErrors[remote]
		response = map[string]any{"list": e.listings[remote]}
		gate, entered := e.listGate, e.listEnter
		e.mu.Unlock()
		if entered != nil {
			entered <- remote
		}
		if gate != nil {
			<-gate
		}
		if err != nil {
			return err
		}
	case "operations/stat":
		remote, _ := call.input["remote"].(string)
		e.mu.Lock()
		err := e.statErrors[remote]
		response = map[string]any{"item": e.statItems[remote]}
		e.mu.Unlock()
		if err != nil {
			return err
		}
	case "core/stats":
		e.mu.Lock()
		err := e.statsErr
		response = e.stats
		e.mu.Unlock()
		if err != nil {
			return err
		}
	default:
		return nil
	}
	if out == nil {
		return nil
	}
	var payload []byte
	if response != nil {
		payload, _ = json.Marshal(response)
	} else {
		payload = []byte("{}")
	}
	return json.Unmarshal(payload, out)
}

func (e *jobFilesEngine) Ping(context.Context) (rc.Version, error) {
	return rc.Version{Version: "v1.76.0"}, nil
}

func (e *jobFilesEngine) setList(remote string, items ...map[string]any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.listings[remote] = items
}

func (e *jobFilesEngine) setListError(remote string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.listErrors[remote] = err
}

func (e *jobFilesEngine) setStat(remote string, size int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.statItems[remote] = map[string]any{"Name": remote, "Size": size, "IsDir": false}
}

func (e *jobFilesEngine) setStatError(remote string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.statErrors[remote] = err
}

func (e *jobFilesEngine) setStats(stats any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stats = stats
}

func (e *jobFilesEngine) setStatsError(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.statsErr = err
}

// holdList makes operations/list announce its remote on entered and then wait
// until gate is closed, so a test can hold a traversal in the middle.
func (e *jobFilesEngine) holdList(gate chan struct{}, entered chan string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.listGate = gate
	e.listEnter = entered
}

func (e *jobFilesEngine) count(method string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	total := 0
	for _, call := range e.calls {
		if call.method == method {
			total++
		}
	}
	return total
}

func (e *jobFilesEngine) listedRemote(remote string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, call := range e.calls {
		if call.method == "operations/list" && call.input["remote"] == remote {
			return true
		}
	}
	return false
}

func jfFile(name string, size int64) map[string]any {
	return map[string]any{"Name": name, "Size": size, "IsDir": false}
}

func jfDir(name string) map[string]any {
	return map[string]any{"Name": name, "IsDir": true}
}

func newJobFilesTestServer(t *testing.T) (*httptest.Server, *store.Store, *jobFilesEngine) {
	t.Helper()
	engine := newJobFilesEngine()
	server, st, _, _, _ := newTestServerWith(t, func(cfg *Config) {
		cfg.Rclone = engine
	})
	return server, st, engine
}

func addJobFilesJob(t *testing.T, st *store.Store, job store.Job) {
	t.Helper()
	if err := st.AddJob(job); err != nil {
		t.Fatalf("add job: %v", err)
	}
}

func writeDestFile(t *testing.T, dest, rel, body string) {
	t.Helper()
	full := filepath.Join(dest, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func jobFilesGET(t *testing.T, server *httptest.Server, id, query string) (int, map[string]any) {
	t.Helper()
	resp, body := doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/jobs/"+id+"/files"+query, nil)
	return resp.StatusCode, body
}

// jobFilesConcurrentGET is the goroutine-safe variant of jobFilesGET: a
// failure is returned instead of aborting the test from a worker goroutine.
func jobFilesConcurrentGET(client *http.Client, url string) (int, map[string]any, error) {
	resp, err := client.Get(url)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

type jobFileView struct {
	Path  string
	Size  int64
	State string
}

func jobFilesViews(t *testing.T, body map[string]any) []jobFileView {
	t.Helper()
	raw, ok := body["files"].([]any)
	if !ok {
		return nil
	}
	views := make([]jobFileView, 0, len(raw))
	for _, item := range raw {
		file, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("file is not an object: %v", item)
		}
		pathValue, _ := file["path"].(string)
		sizeValue, _ := file["size"].(float64)
		stateValue, _ := file["state"].(string)
		views = append(views, jobFileView{Path: pathValue, Size: int64(sizeValue), State: stateValue})
	}
	return views
}

func assertJobFiles(t *testing.T, body map[string]any, want []jobFileView) {
	t.Helper()
	got := jobFilesViews(t, body)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %#v, want %#v", got, want)
	}
}

func jobFilesInt(t *testing.T, body map[string]any, key string) int {
	t.Helper()
	value, ok := body[key].(float64)
	if !ok {
		t.Fatalf("%s = %v, want a number", key, body[key])
	}
	return int(value)
}

func jobFilesBool(t *testing.T, body map[string]any, key string) bool {
	t.Helper()
	value, ok := body[key].(bool)
	if !ok {
		t.Fatalf("%s = %v, want a bool", key, body[key])
	}
	return value
}

func TestJobFilesOverlayStatesWholeDisk(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-overlay")
	writeDestFile(t, dest, "a.txt", "one")
	writeDestFile(t, dest, "Фото/2024/b.jpg", "two")

	engine.setList("", jfFile("a.txt", 3), jfDir("Фото"))
	engine.setList("Фото", jfDir("2024"))
	engine.setList("Фото/2024", jfFile("b.jpg", 3), jfFile("c.jpg", 4))
	addJobFilesJob(t, st, store.Job{
		ID: "overlay", Status: store.StatusDone, Source: "cf_x:", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "overlay", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 3, State: jobFileStateDone},
		{Path: "Фото/2024/b.jpg", Size: 3, State: jobFileStateDone},
		{Path: "Фото/2024/c.jpg", Size: 4, State: jobFileStatePending},
	})
	if got := jobFilesInt(t, body, "count"); got != 3 {
		t.Fatalf("count = %d, want 3", got)
	}
	if got := jobFilesInt(t, body, "total"); got != 3 {
		t.Fatalf("total = %d, want 3", got)
	}
	if got := jobFilesInt(t, body, "offset"); got != 0 {
		t.Fatalf("offset = %d, want 0", got)
	}
	if got := jobFilesInt(t, body, "limit"); got != jobFilesDefaultLimit {
		t.Fatalf("limit = %d, want %d", got, jobFilesDefaultLimit)
	}
	if jobFilesBool(t, body, "hasMore") || jobFilesBool(t, body, "truncated") || jobFilesBool(t, body, "partial") {
		t.Fatalf("hasMore/truncated/partial = true, body = %v", body)
	}
	if !engine.listedRemote("") || !engine.listedRemote("Фото") || !engine.listedRemote("Фото/2024") {
		t.Fatal("the whole-disk tree was not listed recursively")
	}
}

func TestJobFilesLegacyFolderFlattensIntoDest(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-legacy")
	writeDestFile(t, dest, "2024/a.jpg", "one")

	engine.setList("Фото", jfDir("2024"))
	engine.setList("Фото/2024", jfFile("a.jpg", 3), jfFile("b.txt", 5))
	addJobFilesJob(t, st, store.Job{
		ID: "legacy", Status: store.StatusInterrupted, Source: "cf_x:/Фото", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "legacy", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "2024/a.jpg", Size: 3, State: jobFileStateDone},
		{Path: "2024/b.txt", Size: 5, State: jobFileStatePending},
	})
	if got := jobFilesInt(t, body, "total"); got != 2 {
		t.Fatalf("total = %d, want 2", got)
	}
}

func TestJobFilesSourceSelectionKeepsStructure(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-selection")
	writeDestFile(t, dest, "selected/a.txt", "one")

	engine.setList("selected", jfFile("a.txt", 3), jfDir("sub"))
	engine.setList("selected/sub", jfFile("b.txt", 5))
	addJobFilesJob(t, st, store.Job{
		ID: "selection", Status: store.StatusRunning, Source: "cf_x:",
		SourcePaths: []string{"selected"}, Dest: dest,
	})

	status, body := jobFilesGET(t, server, "selection", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "selected/a.txt", Size: 3, State: jobFileStateDone},
		{Path: "selected/sub/b.txt", Size: 5, State: jobFileStatePending},
	})
}

func TestJobFilesWholeDiskSkipsExcludedFolders(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-excluded")

	engine.setList("", jfFile("top.txt", 1), jfDir("Private"), jfDir("Keep"))
	engine.setList("Private", jfFile("secret.txt", 2))
	engine.setList("Keep", jfFile("ok.txt", 3))
	addJobFilesJob(t, st, store.Job{
		ID: "excluded", Status: store.StatusDone, Source: "cf_x:",
		ExcludedFolders: []string{"Private"}, Dest: dest,
	})

	status, body := jobFilesGET(t, server, "excluded", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "Keep/ok.txt", Size: 3, State: jobFileStatePending},
		{Path: "top.txt", Size: 1, State: jobFileStatePending},
	})
	if engine.listedRemote("Private") {
		t.Fatal("excluded folder was listed")
	}
}

func TestJobFilesPaginationIsStable(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("c.txt", 3), jfFile("a.txt", 1), jfFile("e.txt", 5), jfFile("b.txt", 2), jfFile("d.txt", 4))
	addJobFilesJob(t, st, store.Job{
		ID: "pages", Status: store.StatusQueued, Source: "cf_x:", Dest: testDownload("/downloads/job-files-pages"),
	})

	status, body := jobFilesGET(t, server, "pages", "?offset=0&limit=2")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 1, State: jobFileStatePending},
		{Path: "b.txt", Size: 2, State: jobFileStatePending},
	})
	if got := jobFilesInt(t, body, "total"); got != 5 {
		t.Fatalf("total = %d, want 5", got)
	}
	if got := jobFilesInt(t, body, "count"); got != 2 {
		t.Fatalf("count = %d, want 2", got)
	}
	if !jobFilesBool(t, body, "hasMore") {
		t.Fatal("hasMore = false, want true")
	}
	if jobFilesBool(t, body, "truncated") {
		t.Fatal("truncated = true, want false for a complete source")
	}
	if jobFilesBool(t, body, "partial") {
		t.Fatal("partial = true, want false for a complete source")
	}

	_, body = jobFilesGET(t, server, "pages", "?offset=2&limit=2")
	assertJobFiles(t, body, []jobFileView{
		{Path: "c.txt", Size: 3, State: jobFileStatePending},
		{Path: "d.txt", Size: 4, State: jobFileStatePending},
	})
	if !jobFilesBool(t, body, "hasMore") {
		t.Fatal("second page hasMore = false, want true")
	}

	_, body = jobFilesGET(t, server, "pages", "?offset=4&limit=2")
	assertJobFiles(t, body, []jobFileView{
		{Path: "e.txt", Size: 5, State: jobFileStatePending},
	})
	if jobFilesBool(t, body, "hasMore") {
		t.Fatal("last page hasMore = true, want false")
	}

	_, body = jobFilesGET(t, server, "pages", "?offset=5")
	if got := jobFilesInt(t, body, "count"); got != 0 || len(jobFilesViews(t, body)) != 0 {
		t.Fatalf("page after the end = %v", body)
	}
	if jobFilesBool(t, body, "hasMore") {
		t.Fatal("page after the end hasMore = true")
	}

	_, body = jobFilesGET(t, server, "pages", "?limit=1000")
	if got := jobFilesInt(t, body, "limit"); got != jobFilesMaxLimit {
		t.Fatalf("limit = %d, want clamped %d", got, jobFilesMaxLimit)
	}
	if got := jobFilesInt(t, body, "count"); got != 5 {
		t.Fatalf("count = %d, want 5", got)
	}

	_, body = jobFilesGET(t, server, "pages", "?limit=0")
	if got := jobFilesInt(t, body, "limit"); got != 1 {
		t.Fatalf("limit = %d, want clamped 1", got)
	}
	if got := jobFilesInt(t, body, "count"); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}

	for _, query := range []string{"?offset=-1", "?offset=x", "?limit=x"} {
		status, body = jobFilesGET(t, server, "pages", query)
		if status != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400 (body %v)", query, status, body)
		}
	}
}

// TestJobFilesPagesReuseCachedManifest proves that pagination does not walk the
// cloud again: the first page builds the manifest, every later page reuses it.
func TestJobFilesPagesReuseCachedManifest(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("a.txt", 1), jfFile("b.txt", 2), jfDir("sub"))
	engine.setList("sub", jfFile("c.txt", 3), jfFile("d.txt", 4))
	addJobFilesJob(t, st, store.Job{
		ID: "cached-pages", Status: store.StatusDone, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-cached-pages"),
	})

	status, body := jobFilesGET(t, server, "cached-pages", "?offset=0&limit=2")
	if status != http.StatusOK {
		t.Fatalf("first page status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 1, State: jobFileStatePending},
		{Path: "b.txt", Size: 2, State: jobFileStatePending},
	})
	if got := jobFilesInt(t, body, "total"); got != 4 {
		t.Fatalf("total = %d, want 4", got)
	}
	lists := engine.count("operations/list")
	if lists != 2 {
		t.Fatalf("operations/list after the first page = %d, want 2", lists)
	}

	status, body = jobFilesGET(t, server, "cached-pages", "?offset=2&limit=2")
	if status != http.StatusOK {
		t.Fatalf("second page status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "sub/c.txt", Size: 3, State: jobFileStatePending},
		{Path: "sub/d.txt", Size: 4, State: jobFileStatePending},
	})
	if jobFilesBool(t, body, "hasMore") {
		t.Fatal("second page hasMore = true, want false")
	}
	if got := jobFilesInt(t, body, "total"); got != 4 {
		t.Fatalf("total on the second page = %d, want 4", got)
	}
	if got := engine.count("operations/list"); got != lists {
		t.Fatalf("operations/list after the second page = %d, want still %d", got, lists)
	}
}

// TestJobFilesPollingDoesNotRelistSource models the live panel: the same page
// is requested again and again, and the source tree must be served from memory.
func TestJobFilesPollingDoesNotRelistSource(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("a.txt", 1), jfFile("b.txt", 2))
	addJobFilesJob(t, st, store.Job{
		ID: "polled", Status: store.StatusRunning, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-polled"),
	})

	status, body := jobFilesGET(t, server, "polled", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	lists := engine.count("operations/list")
	for i := 0; i < 5; i++ {
		status, body = jobFilesGET(t, server, "polled", "")
		if status != http.StatusOK {
			t.Fatalf("poll %d status = %d, body = %v", i, status, body)
		}
		assertJobFiles(t, body, []jobFileView{
			{Path: "a.txt", Size: 1, State: jobFileStatePending},
			{Path: "b.txt", Size: 2, State: jobFileStatePending},
		})
	}
	if got := engine.count("operations/list"); got != lists {
		t.Fatalf("operations/list after polling = %d, want still %d", got, lists)
	}
}

// TestJobFilesCacheKeepsOverlayLive guards the other half of the contract: the
// source manifest is cached, but done/active are recomputed for every answer.
func TestJobFilesCacheKeepsOverlayLive(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest, err := os.MkdirTemp(testDownloadsRoot, "job-files-cache-overlay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dest) })
	engine.setList("", jfFile("a.txt", 1), jfFile("b.txt", 2))
	engine.setStats(map[string]any{"transferring": []map[string]any{}})
	addJobFilesJob(t, st, store.Job{
		ID: "cache-overlay", Status: store.StatusRunning, Source: "cf_x:",
		Group: "migrate/cache-overlay", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "cache-overlay", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 1, State: jobFileStatePending},
		{Path: "b.txt", Size: 2, State: jobFileStatePending},
	})

	lists := engine.count("operations/list")
	writeDestFile(t, dest, "a.txt", "done")
	engine.setStats(map[string]any{
		"transferring": []map[string]any{{"name": "b.txt", "size": 2}},
	})

	status, body = jobFilesGET(t, server, "cache-overlay", "")
	if status != http.StatusOK {
		t.Fatalf("second status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 4, State: jobFileStateDone},
		{Path: "b.txt", Size: 2, State: jobFileStateActive},
	})
	if got := engine.count("operations/list"); got != lists {
		t.Fatalf("operations/list = %d, want still %d: the overlay must not relist", got, lists)
	}
	if got := engine.count("core/stats"); got != 2 {
		t.Fatalf("core/stats calls = %d, want 2 (once per answer)", got)
	}
}

// TestJobFilesSourceChangeInvalidatesCache edits the stored job: the previous
// manifest belongs to another selection and must not be served.
func TestJobFilesSourceChangeInvalidatesCache(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("One", jfFile("a.txt", 1))
	engine.setList("Two", jfFile("b.txt", 2))
	addJobFilesJob(t, st, store.Job{
		ID: "switch", Status: store.StatusDone, Source: "cf_x:",
		SourcePaths: []string{"One"}, Dest: testDownload("/downloads/job-files-switch"),
	})

	status, body := jobFilesGET(t, server, "switch", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "One/a.txt", Size: 1, State: jobFileStatePending},
	})

	if err := st.UpdateJob("switch", func(job *store.Job) bool {
		job.SourcePaths = []string{"Two"}
		return true
	}); err != nil {
		t.Fatalf("update job: %v", err)
	}

	status, body = jobFilesGET(t, server, "switch", "")
	if status != http.StatusOK {
		t.Fatalf("status after the change = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "Two/b.txt", Size: 2, State: jobFileStatePending},
	})
	if !engine.listedRemote("Two") {
		t.Fatal("the new source was never listed: the stale manifest was served")
	}
}

// TestJobFilesConcurrentRequestsShareOneWalk holds the first traversal and
// sends a burst of requests at it: all must wait for that one walk.
func TestJobFilesConcurrentRequestsShareOneWalk(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("root.txt", 1), jfDir("sub"))
	engine.setList("sub", jfFile("inner.txt", 2))
	addJobFilesJob(t, st, store.Job{
		ID: "shared-walk", Status: store.StatusDone, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-shared-walk"),
	})

	gate := make(chan struct{})
	entered := make(chan string, 4)
	engine.holdList(gate, entered)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	defer release()

	const workers = 6
	type answer struct {
		status int
		total  int
		err    error
	}
	start := make(chan struct{})
	answers := make(chan answer, workers)
	for i := 0; i < workers; i++ {
		go func() {
			<-start
			status, body, err := jobFilesConcurrentGET(server.Client(), server.URL+"/api/jobs/shared-walk/files")
			item := answer{status: status, err: err}
			if total, ok := body["total"].(float64); ok {
				item.total = int(total)
			}
			answers <- item
		}()
	}
	close(start)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no request started listing the source")
	}
	release()

	for i := 0; i < workers; i++ {
		item := <-answers
		if item.err != nil || item.status != http.StatusOK || item.total != 2 {
			t.Fatalf("concurrent answer = %+v, want status 200 and total 2", item)
		}
	}
	if got := engine.count("operations/list"); got != 2 {
		t.Fatalf("operations/list = %d, want 2 (one traversal for all requests)", got)
	}
}

// TestJobFilesManifestCacheExpiry checks the TTL and the short-lived error
// entry directly, without waiting for wall-clock time.
func TestJobFilesManifestCacheExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := newJobFilesManifestCache(func() time.Time { return now })
	cache.ttl = time.Minute
	cache.partialTTL = time.Minute
	cache.errorTTL = time.Minute
	key := jobFilesManifestKey{jobID: "job", fingerprint: "source-a"}

	manifest, cachedErr, flight, leader := cache.begin(key)
	if !leader || manifest != nil || cachedErr != nil {
		t.Fatalf("first begin = (%v, %v, leader %v), want a new flight", manifest, cachedErr, leader)
	}
	cache.finish(key, flight, &jobFilesManifest{entries: []jobFilesManifestEntry{{path: "a.txt", size: 1}}}, nil)

	cached, cachedErr, _, leader := cache.begin(key)
	if leader || cachedErr != nil || cached == nil {
		t.Fatalf("cached begin = (%v, %v, leader %v), want the manifest", cached, cachedErr, leader)
	}
	if len(cached.entries) != 1 || cached.entries[0].path != "a.txt" {
		t.Fatalf("cached manifest = %#v", cached)
	}

	now = now.Add(2 * time.Minute)
	manifest, cachedErr, flight, leader = cache.begin(key)
	if !leader || manifest != nil || cachedErr != nil {
		t.Fatalf("expired begin = (%v, %v, leader %v), want a new flight", manifest, cachedErr, leader)
	}
	cache.finish(key, flight, nil, errors.New("rclone is down"))

	_, cachedErr, _, leader = cache.begin(key)
	if leader || cachedErr == nil {
		t.Fatalf("failing source = (err %v, leader %v), want the cached error", cachedErr, leader)
	}

	now = now.Add(2 * time.Minute)
	_, cachedErr, flight, leader = cache.begin(key)
	if !leader || cachedErr != nil {
		t.Fatalf("expired error = (err %v, leader %v), want a new flight", cachedErr, leader)
	}
	cache.finish(key, flight, &jobFilesManifest{}, nil)
}

func TestJobFilesActiveStateFromStats(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-active")
	writeDestFile(t, dest, "a.txt", "one")
	engine.setList("", jfFile("a.txt", 1), jfFile("b.txt", 2), jfFile("c.txt", 3))
	engine.setStats(map[string]any{
		"transferring": []map[string]any{
			{"name": "b.txt", "size": 2},
			{"name": "../escape.txt", "size": 9},
		},
	})
	addJobFilesJob(t, st, store.Job{
		ID: "active", Status: store.StatusRunning, Source: "cf_x:", Group: "migrate/active", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "active", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		// The destination size wins for a done file.
		{Path: "a.txt", Size: 3, State: jobFileStateDone},
		{Path: "b.txt", Size: 2, State: jobFileStateActive},
		{Path: "c.txt", Size: 3, State: jobFileStatePending},
	})
	if engine.count("core/stats") != 1 {
		t.Fatalf("core/stats calls = %d, want 1", engine.count("core/stats"))
	}
}

// A stopping job may still be writing until the engine confirms the stop, so
// its in-flight file keeps the active state instead of looking finished.
func TestJobFilesActiveStateForStoppingJob(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-stopping")
	engine.setList("", jfFile("a.txt", 1), jfFile("b.txt", 2))
	engine.setStats(map[string]any{
		"transferring": []map[string]any{{"name": "b.txt", "size": 2}},
	})
	addJobFilesJob(t, st, store.Job{
		ID: "stopping", Status: store.StatusStopping, Source: "cf_x:", Group: "migrate/stopping", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "stopping", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 1, State: jobFileStatePending},
		{Path: "b.txt", Size: 2, State: jobFileStateActive},
	})
	if got := engine.count("core/stats"); got != 1 {
		t.Fatalf("core/stats calls = %d, want 1", got)
	}
}

func TestJobFilesActiveStatsFailureFallsBackToDonePending(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("a.txt", 1))
	engine.setStatsError(errors.New("rclone is down"))
	addJobFilesJob(t, st, store.Job{
		ID: "active-off", Status: store.StatusRunning, Source: "cf_x:", Group: "migrate/off",
		Dest: testDownload("/downloads/job-files-active-off"),
	})

	status, body := jobFilesGET(t, server, "active-off", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 1, State: jobFileStatePending},
	})
}

func TestJobFilesActiveLegacyFullPathAlias(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-legacy-active")
	engine.setList("Фото", jfFile("a.jpg", 1), jfFile("b.jpg", 2))
	engine.setStats(map[string]any{
		"transferring": []map[string]any{{"name": "Фото/b.jpg", "size": 2}},
	})
	addJobFilesJob(t, st, store.Job{
		ID: "legacy-active", Status: store.StatusRunning, Source: "cf_x:/Фото",
		Group: "migrate/legacy", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "legacy-active", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.jpg", Size: 1, State: jobFileStatePending},
		{Path: "b.jpg", Size: 2, State: jobFileStateActive},
	})
}

// TestJobFilesActiveOverridesDoneOnResume pins the resume case: rclone updates
// a file that already exists in Dest, so a running job must show "active"
// instead of the stale "done". A finished job has nothing in flight and keeps
// the plain destination overlay.
func TestJobFilesActiveOverridesDoneOnResume(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-resume")
	writeDestFile(t, dest, "a.txt", "old")
	writeDestFile(t, dest, "b.txt", "done")

	engine.setList("", jfFile("a.txt", 9), jfFile("b.txt", 4), jfFile("c.txt", 4))
	engine.setStats(map[string]any{
		"transferring": []map[string]any{{"name": "a.txt", "size": 9}},
	})
	addJobFilesJob(t, st, store.Job{
		ID: "resume", Status: store.StatusRunning, Source: "cf_x:", Group: "migrate/resume", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "resume", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		// a.txt already exists in Dest from the interrupted attempt, so its
		// current size is still reported; the state must be active because
		// rclone is updating that very file now.
		{Path: "a.txt", Size: 3, State: jobFileStateActive},
		{Path: "b.txt", Size: 4, State: jobFileStateDone},
		{Path: "c.txt", Size: 4, State: jobFileStatePending},
	})
	if got := engine.count("core/stats"); got != 1 {
		t.Fatalf("core/stats calls = %d, want 1", got)
	}

	// A done job has no active files: the same page falls back to the
	// destination overlay even if rclone still reports a transfer for the
	// group.
	if err := st.UpdateJob("resume", func(job *store.Job) bool {
		job.Status = store.StatusDone
		return true
	}); err != nil {
		t.Fatalf("update job: %v", err)
	}
	status, body = jobFilesGET(t, server, "resume", "")
	if status != http.StatusOK {
		t.Fatalf("status after finish = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 3, State: jobFileStateDone},
		{Path: "b.txt", Size: 4, State: jobFileStateDone},
		{Path: "c.txt", Size: 4, State: jobFileStatePending},
	})
	if got := engine.count("core/stats"); got != 1 {
		t.Fatalf("core/stats calls after the job finished = %d, want still 1", got)
	}
}

// TestJobFilesOverlayTouchesOnlyPageFiles instruments the destination lookup:
// one page of five known files must inspect exactly its own two paths instead
// of Lstat-ing the whole manifest on every poll.
func TestJobFilesOverlayTouchesOnlyPageFiles(t *testing.T) {
	oldLstat := jobFilesLstat
	var mu sync.Mutex
	lookedUp := map[string]bool{}
	jobFilesLstat = func(name string) (os.FileInfo, error) {
		mu.Lock()
		lookedUp[name] = true
		mu.Unlock()
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { jobFilesLstat = oldLstat })

	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("a.txt", 1), jfFile("b.txt", 2), jfFile("c.txt", 3),
		jfFile("d.txt", 4), jfFile("e.txt", 5))
	dest := testDownload("/downloads/job-files-page-overlay")
	addJobFilesJob(t, st, store.Job{
		ID: "page-overlay", Status: store.StatusDone, Source: "cf_x:", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "page-overlay", "?offset=2&limit=2")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "c.txt", Size: 3, State: jobFileStatePending},
		{Path: "d.txt", Size: 4, State: jobFileStatePending},
	})
	if got := jobFilesInt(t, body, "total"); got != 5 {
		t.Fatalf("total = %d, want 5 from the whole manifest", got)
	}
	if got := jobFilesInt(t, body, "count"); got != 2 {
		t.Fatalf("count = %d, want 2", got)
	}
	if !jobFilesBool(t, body, "hasMore") {
		t.Fatal("hasMore = false, want true")
	}

	mu.Lock()
	got := make([]string, 0, len(lookedUp))
	for name := range lookedUp {
		got = append(got, name)
	}
	mu.Unlock()
	sort.Strings(got)
	want := []string{filepath.Join(dest, "c.txt"), filepath.Join(dest, "d.txt")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("destination lookups = %v, want only the page %v", got, want)
	}

	// A page after the end has nothing to inspect: no manifest entry may leak
	// into the overlay either.
	mu.Lock()
	lookedUp = map[string]bool{}
	mu.Unlock()
	status, body = jobFilesGET(t, server, "page-overlay", "?offset=5")
	if status != http.StatusOK {
		t.Fatalf("empty page status = %d, body = %v", status, body)
	}
	if got := jobFilesInt(t, body, "count"); got != 0 {
		t.Fatalf("empty page count = %d, want 0", got)
	}
	mu.Lock()
	emptyPageLookups := len(lookedUp)
	mu.Unlock()
	if emptyPageLookups != 0 {
		t.Fatalf("empty page made %d destination lookups, want 0", emptyPageLookups)
	}
}

func TestJobFilesWorksForEveryJobStatus(t *testing.T) {
	for _, status := range []string{
		store.StatusQueued, store.StatusRunning, store.StatusStopping, store.StatusVerifying,
		store.StatusDone, store.StatusPartial, store.StatusFailed, store.StatusInterrupted,
		store.StatusCanceled,
	} {
		t.Run(status, func(t *testing.T) {
			server, st, engine := newJobFilesTestServer(t)
			engine.setList("", jfFile("only.txt", 7))
			addJobFilesJob(t, st, store.Job{
				ID: "status", Status: status, Source: "cf_x:",
				Dest: testDownload("/downloads/job-files-status-" + status),
			})

			code, body := jobFilesGET(t, server, "status", "")
			if code != http.StatusOK {
				t.Fatalf("%s status = %d, body = %v", status, code, body)
			}
			assertJobFiles(t, body, []jobFileView{
				{Path: "only.txt", Size: 7, State: jobFileStatePending},
			})
		})
	}
}

func TestJobFilesSourceFiles(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-files")
	writeDestFile(t, dest, "a.txt", "one")
	engine.setStat("a.txt", 3)
	engine.setStat("b/c.md", 7)
	addJobFilesJob(t, st, store.Job{
		ID: "files", Status: store.StatusDone, Source: "cf_x:",
		SourceFiles: []string{"a.txt", "b/c.md"}, Dest: dest,
	})

	status, body := jobFilesGET(t, server, "files", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 3, State: jobFileStateDone},
		{Path: "b/c.md", Size: 7, State: jobFileStatePending},
	})
	if engine.count("operations/stat") != 2 {
		t.Fatalf("operations/stat calls = %d, want 2", engine.count("operations/stat"))
	}
}

func TestJobFilesDoesNotFollowSymlinks(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	outside := t.TempDir()
	writeDestFile(t, outside, "secret.txt", "outside")

	dest := testDownload("/downloads/job-files-symlinks")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dest, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dest, "direct.txt")); err != nil {
		t.Fatal(err)
	}
	engine.setList("", jfDir("link"), jfFile("direct.txt", 6))
	engine.setList("link", jfFile("secret.txt", 6))
	addJobFilesJob(t, st, store.Job{
		ID: "symlinks", Status: store.StatusDone, Source: "cf_x:", Dest: dest,
	})

	status, body := jobFilesGET(t, server, "symlinks", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "direct.txt", Size: 6, State: jobFileStatePending},
		{Path: "link/secret.txt", Size: 6, State: jobFileStatePending},
	})
}

func TestJobFilesRejectsTraversalNames(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("../escape.txt", 1), jfFile("sub/file.txt", 2), jfFile("..", 3), jfFile("ok.txt", 4))
	addJobFilesJob(t, st, store.Job{
		ID: "traversal", Status: store.StatusDone, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-traversal"),
	})

	status, body := jobFilesGET(t, server, "traversal", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "ok.txt", Size: 4, State: jobFileStatePending},
	})
}

func TestJobFilesKeepsFileNames(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("прелесть ", 5), jfFile("Документы/файл.txt", 6))
	addJobFilesJob(t, st, store.Job{
		ID: "names", Status: store.StatusDone, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-names"),
	})

	status, body := jobFilesGET(t, server, "names", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	// The slash in the second name is a delimiter, not part of the name: it
	// must be rejected instead of becoming a path.
	assertJobFiles(t, body, []jobFileView{
		{Path: "прелесть ", Size: 5, State: jobFileStatePending},
	})
}

// TestJobFilesUnsafeNameMarksPartial covers a cloud name that cannot be
// represented below Dest. Dropping it is required, but the answer must not look
// complete: a file is missing from the list, so the list is partial.
func TestJobFilesUnsafeNameMarksPartial(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("",
		jfFile(`back\slash.txt`, 1),
		jfFile("slash/name.txt", 2),
		jfFile("..", 3),
		jfDir(`dir\name`),
		jfFile("ok.txt", 4),
	)
	addJobFilesJob(t, st, store.Job{
		ID: "unsafe-name", Status: store.StatusDone, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-unsafe-name"),
	})

	status, body := jobFilesGET(t, server, "unsafe-name", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "ok.txt", Size: 4, State: jobFileStatePending},
	})
	if got := jobFilesInt(t, body, "total"); got != 1 {
		t.Fatalf("total = %d, want 1", got)
	}
	if !jobFilesBool(t, body, "truncated") || !jobFilesBool(t, body, "partial") {
		t.Fatalf("truncated/partial = %v/%v, want true/true after dropping an unsafe name",
			body["truncated"], body["partial"])
	}

	// The flag belongs to the cached manifest: a later page must still say
	// that the list is incomplete.
	status, body = jobFilesGET(t, server, "unsafe-name", "?offset=1")
	if status != http.StatusOK {
		t.Fatalf("second page status = %d, body = %v", status, body)
	}
	if !jobFilesBool(t, body, "partial") {
		t.Fatal("partial = false on a cached page, want true")
	}
}

func TestJobFilesEmptyDestAndUnknownID(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("Фото", jfFile("a.txt", 4))
	engine.setList("", jfFile("root.txt", 1))
	addJobFilesJob(t, st, store.Job{
		ID: "missing-dest", Status: store.StatusRunning, Source: "cf_x:",
		SourcePaths: []string{"Фото"}, Dest: testDownload("/downloads/job-files-missing-dest"),
	})
	addJobFilesJob(t, st, store.Job{
		ID: "empty-dest", Status: store.StatusQueued, Source: "cf_x:",
		Dest: "",
	})

	status, body := jobFilesGET(t, server, "missing-dest", "")
	if status != http.StatusOK {
		t.Fatalf("missing dest status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "Фото/a.txt", Size: 4, State: jobFileStatePending},
	})

	status, body = jobFilesGET(t, server, "empty-dest", "")
	if status != http.StatusOK {
		t.Fatalf("empty dest status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "root.txt", Size: 1, State: jobFileStatePending},
	})

	status, body = jobFilesGET(t, server, "unknown", "")
	if status != http.StatusNotFound {
		t.Fatalf("unknown id status = %d, want 404 (body %v)", status, body)
	}
}

func TestJobFilesPartialSourceErrorKeepsKnownFiles(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("Good", jfFile("ok.txt", 1))
	engine.setListError("Bad", errors.New("upstream folder failed"))
	addJobFilesJob(t, st, store.Job{
		ID: "partial", Status: store.StatusDone, Source: "cf_x:",
		SourcePaths: []string{"Bad", "Good"}, Dest: testDownload("/downloads/job-files-partial"),
	})

	status, body := jobFilesGET(t, server, "partial", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "Good/ok.txt", Size: 1, State: jobFileStatePending},
	})
	if !jobFilesBool(t, body, "truncated") {
		t.Fatal("truncated = false, want true for a partial listing")
	}
	if !jobFilesBool(t, body, "partial") {
		t.Fatal("partial = false, want true for a partial listing")
	}
	if got := jobFilesInt(t, body, "total"); got != 1 {
		t.Fatalf("total = %d, want 1", got)
	}
}

// TestJobFilesPartialSeparatesListingErrorFromCap pins the UI contract:
// truncated alone cannot tell "too many files" from "some folders were not
// read"; partial can. The partial flag must also survive in the cache, so a
// later page keeps the same explanation.
func TestJobFilesPartialSeparatesListingErrorFromCap(t *testing.T) {
	old := jobFilesMaxTotal
	jobFilesMaxTotal = 3
	t.Cleanup(func() { jobFilesMaxTotal = old })

	t.Run("listing error", func(t *testing.T) {
		server, st, engine := newJobFilesTestServer(t)
		engine.setList("Good", jfFile("ok.txt", 1))
		engine.setListError("Bad", errors.New("upstream folder failed"))
		addJobFilesJob(t, st, store.Job{
			ID: "partial-listing", Status: store.StatusDone, Source: "cf_x:",
			SourcePaths: []string{"Bad", "Good"},
			Dest:        testDownload("/downloads/job-files-partial-listing"),
		})

		status, body := jobFilesGET(t, server, "partial-listing", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %v", status, body)
		}
		assertJobFiles(t, body, []jobFileView{
			{Path: "Good/ok.txt", Size: 1, State: jobFileStatePending},
		})
		if !jobFilesBool(t, body, "truncated") {
			t.Fatal("truncated = false, want true for a partial listing")
		}
		if !jobFilesBool(t, body, "partial") {
			t.Fatal("partial = false, want true for an unread folder")
		}

		lists := engine.count("operations/list")
		status, body = jobFilesGET(t, server, "partial-listing", "?offset=1")
		if status != http.StatusOK {
			t.Fatalf("second page status = %d, body = %v", status, body)
		}
		if !jobFilesBool(t, body, "truncated") || !jobFilesBool(t, body, "partial") {
			t.Fatalf("cached partial flags were lost: %v", body)
		}
		if got := engine.count("operations/list"); got != lists {
			t.Fatalf("operations/list after the second page = %d, want still %d", got, lists)
		}
	})

	t.Run("file cap", func(t *testing.T) {
		server, st, engine := newJobFilesTestServer(t)
		engine.setList("", jfFile("a", 1), jfFile("b", 2), jfFile("c", 3), jfFile("d", 4))
		addJobFilesJob(t, st, store.Job{
			ID: "partial-cap", Status: store.StatusDone, Source: "cf_x:",
			Dest: testDownload("/downloads/job-files-partial-cap"),
		})

		status, body := jobFilesGET(t, server, "partial-cap", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %v", status, body)
		}
		if !jobFilesBool(t, body, "truncated") {
			t.Fatal("truncated = false over the cap, want true")
		}
		if jobFilesBool(t, body, "partial") {
			t.Fatal("partial = true over the mere file cap, want false")
		}
		if got := jobFilesInt(t, body, "total"); got != 3 {
			t.Fatalf("total = %d, want capped 3", got)
		}
	})
}

// TestJobFilesPartialForExactFileStatFailure covers the other technical cause:
// the selected file is still shown as pending, but the list is partial.
func TestJobFilesPartialForExactFileStatFailure(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setStatError("a.txt", errors.New("stat failed"))
	addJobFilesJob(t, st, store.Job{
		ID: "partial-stat", Status: store.StatusDone, Source: "cf_x:",
		SourceFiles: []string{"a.txt"},
		Dest:        testDownload("/downloads/job-files-partial-stat"),
	})

	status, body := jobFilesGET(t, server, "partial-stat", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 0, State: jobFileStatePending},
	})
	if !jobFilesBool(t, body, "truncated") || !jobFilesBool(t, body, "partial") {
		t.Fatalf("truncated/partial = %v/%v, want true/true for a failed stat",
			body["truncated"], body["partial"])
	}
}

// TestJobFilesPartialAtFolderLimit proves a traversal limit is partial too: a
// cap on the number of files is not the only way the list can be incomplete.
func TestJobFilesPartialAtFolderLimit(t *testing.T) {
	old := jobFilesMaxDirs
	jobFilesMaxDirs = 1
	t.Cleanup(func() { jobFilesMaxDirs = old })

	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfDir("a"), jfDir("b"), jfFile("root.txt", 1))
	addJobFilesJob(t, st, store.Job{
		ID: "partial-dirs", Status: store.StatusDone, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-partial-dirs"),
	})

	status, body := jobFilesGET(t, server, "partial-dirs", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "root.txt", Size: 1, State: jobFileStatePending},
	})
	if !jobFilesBool(t, body, "truncated") || !jobFilesBool(t, body, "partial") {
		t.Fatalf("truncated/partial = %v/%v, want true/true at the folder limit",
			body["truncated"], body["partial"])
	}
}

func TestJobFilesAllSourceErrorsIsBadGateway(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setListError("", errors.New("rclone is down"))
	addJobFilesJob(t, st, store.Job{
		ID: "down", Status: store.StatusDone, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-down"),
	})

	status, body := jobFilesGET(t, server, "down", "")
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %v", status, body)
	}
}

func TestJobFilesTruncatedAtTotalCap(t *testing.T) {
	old := jobFilesMaxTotal
	jobFilesMaxTotal = 3
	t.Cleanup(func() { jobFilesMaxTotal = old })

	t.Run("exactly the cap", func(t *testing.T) {
		server, st, engine := newJobFilesTestServer(t)
		engine.setList("", jfFile("a", 1), jfFile("b", 2), jfFile("c", 3))
		addJobFilesJob(t, st, store.Job{
			ID: "cap", Status: store.StatusDone, Source: "cf_x:",
			Dest: testDownload("/downloads/job-files-cap"),
		})
		status, body := jobFilesGET(t, server, "cap", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %v", status, body)
		}
		if jobFilesBool(t, body, "truncated") {
			t.Fatal("truncated = true at exactly the cap, want false")
		}
		if jobFilesBool(t, body, "partial") {
			t.Fatal("partial = true at exactly the cap, want false")
		}
		if got := jobFilesInt(t, body, "total"); got != 3 {
			t.Fatalf("total = %d, want 3", got)
		}
	})

	t.Run("over the cap", func(t *testing.T) {
		server, st, engine := newJobFilesTestServer(t)
		engine.setList("", jfFile("a", 1), jfFile("b", 2), jfFile("c", 3), jfFile("d", 4))
		addJobFilesJob(t, st, store.Job{
			ID: "cap-over", Status: store.StatusDone, Source: "cf_x:",
			Dest: testDownload("/downloads/job-files-cap-over"),
		})
		status, body := jobFilesGET(t, server, "cap-over", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %v", status, body)
		}
		if !jobFilesBool(t, body, "truncated") {
			t.Fatal("truncated = false over the cap, want true")
		}
		if jobFilesBool(t, body, "partial") {
			t.Fatal("partial = true over the mere file cap, want false")
		}
		if got := jobFilesInt(t, body, "total"); got != 3 {
			t.Fatalf("total = %d, want capped 3", got)
		}
		if got := jobFilesInt(t, body, "count"); got != 3 {
			t.Fatalf("count = %d, want 3", got)
		}
		assertJobFiles(t, body, []jobFileView{
			{Path: "a", Size: 1, State: jobFileStatePending},
			{Path: "b", Size: 2, State: jobFileStatePending},
			{Path: "c", Size: 3, State: jobFileStatePending},
		})
	})
}

func TestJobFilesUnknownSourceHasNoFallback(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	dest := testDownload("/downloads/job-files-no-source")
	writeDestFile(t, dest, "a.txt", "one")
	engine.setList("", jfFile("a.txt", 3))
	addJobFilesJob(t, st, store.Job{ID: "no-source", Status: store.StatusDone, Dest: dest})

	status, body := jobFilesGET(t, server, "no-source", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	if got := jobFilesInt(t, body, "total"); got != 0 || len(jobFilesViews(t, body)) != 0 {
		t.Fatalf("files = %v, want none without a recorded source", body)
	}
	if engine.count("operations/list") != 0 {
		t.Fatal("an unknown source was treated as a whole disk")
	}
}

func TestJobFilesInvalidDestStillShowsPending(t *testing.T) {
	server, st, engine := newJobFilesTestServer(t)
	engine.setList("", jfFile("a.txt", 1))
	addJobFilesJob(t, st, store.Job{
		ID: "bad-dest", Status: store.StatusDone, Source: "cf_x:",
		Dest: filepath.Join(t.TempDir(), "outside-root"),
	})

	status, body := jobFilesGET(t, server, "bad-dest", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	assertJobFiles(t, body, []jobFileView{
		{Path: "a.txt", Size: 1, State: jobFileStatePending},
	})
}

// TestJobFilesResponseShape guards the field names of the contract.
func TestJobFilesResponseShape(t *testing.T) {
	server, st, _ := newJobFilesTestServer(t)
	addJobFilesJob(t, st, store.Job{
		ID: "shape", Status: store.StatusDone, Source: "cf_x:",
		Dest: testDownload("/downloads/job-files-shape"),
	})

	status, body := jobFilesGET(t, server, "shape", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	for _, key := range []string{"files", "offset", "limit", "count", "total", "hasMore", "truncated", "partial"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("response misses %q: %v", key, body)
		}
	}
	if files, ok := body["files"].([]any); !ok || len(files) != 0 {
		t.Fatalf("files = %v, want an empty array", body["files"])
	}
}

func Example_jobFilesResponse() {
	response := jobFilesResponse{
		Files:     []jobFileEntry{{Path: "a.txt", Size: 3, State: jobFileStateDone}},
		Offset:    0,
		Limit:     100,
		Count:     1,
		Total:     1,
		HasMore:   false,
		Truncated: false,
	}
	encoded, _ := json.Marshal(response)
	fmt.Println(string(encoded))
	// Output: {"files":[{"path":"a.txt","size":3,"state":"done"}],"offset":0,"limit":100,"count":1,"total":1,"hasMore":false,"truncated":false,"partial":false}
}
