package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"cloudferry/internal/jobs"
	"cloudferry/internal/rc"
	"cloudferry/internal/store"
)

// gateEngine holds operations/size until hold is closed and reports each entry.
type gateEngine struct {
	inner *fakeEngine
	hold  chan struct{}
	hits  chan struct{}
}

func (g *gateEngine) Call(ctx context.Context, method string, in, out any) error {
	if method == "operations/size" {
		g.hits <- struct{}{}
		select {
		case <-g.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return g.inner.Call(ctx, method, in, out)
}

func (g *gateEngine) Ping(ctx context.Context) (rc.Version, error) {
	return g.inner.Ping(ctx)
}

func newGateServer(t *testing.T) (*httptest.Server, *gateEngine) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	inner := &fakeEngine{responses: map[string]any{
		"operations/size": map[string]any{"count": 10, "bytes": 1000},
		"operations/stat": map[string]any{"item": map[string]any{"IsDir": true}},
	}}
	gate := &gateEngine{inner: inner, hold: make(chan struct{}), hits: make(chan struct{}, 4)}
	api, err := New(Config{
		Store: st, Rclone: gate, Jobs: jobs.NewManager(st, inner, jobs.Options{}),
		Downloads: testDownloadsRoot, DestRoots: []string{testDownloadsRoot}, Version: "test",
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	server := httptest.NewServer(api.Handler())
	t.Cleanup(server.Close)
	return server, gate
}

func TestPreflightSharesOneCount(t *testing.T) {
	server, gate := newGateServer(t)
	accountID := createTestAccount(t, server)
	body := map[string]any{"accountId": accountID, "sourcePath": "Фото", "destPath": testDownload("/downloads/yandex")}

	var wg sync.WaitGroup
	codes := make([]int, 2)
	start := func(i int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, data := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/preflight", body)
			codes[i] = resp.StatusCode
			resp.Body.Close()
			if data["files"] != float64(10) {
				t.Errorf("files = %v", data["files"])
			}
		}()
	}
	start(0)
	select {
	case <-gate.hits:
	case <-time.After(2 * time.Second):
		t.Fatal("the first count did not start")
	}
	start(1)
	select {
	case <-gate.hits:
		t.Fatal("the same selection started a second count")
	case <-time.After(80 * time.Millisecond):
	}
	close(gate.hold)
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("request %d status = %d", i, code)
		}
	}
}

func TestPreflightRefreshStartsAnotherCount(t *testing.T) {
	server, gate := newGateServer(t)
	accountID := createTestAccount(t, server)
	body := map[string]any{"accountId": accountID, "sourcePath": "Фото", "destPath": testDownload("/downloads/yandex")}
	refresh := map[string]any{"accountId": accountID, "sourcePath": "Фото", "destPath": testDownload("/downloads/yandex"), "refresh": true}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/preflight", body)
	}()
	select {
	case <-gate.hits:
	case <-time.After(2 * time.Second):
		t.Fatal("the first count did not start")
	}
	go func() {
		defer wg.Done()
		doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/preflight", refresh)
	}()
	select {
	case <-gate.hits:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not start a new count")
	}
	close(gate.hold)
	wg.Wait()
}

func TestPreflightReportsNonEmptyDestination(t *testing.T) {
	server, _, _ := newTestServer(t)
	accountID := createTestAccount(t, server)

	nonEmpty := testDownload("/downloads/preflight-nonempty")
	if err := os.MkdirAll(nonEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "already.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/preflight", map[string]any{
		"accountId": accountID, "sourcePath": "Фото", "destPath": nonEmpty,
	})
	if resp.StatusCode != http.StatusOK || body["destNonEmpty"] != true {
		t.Fatalf("non-empty preflight: status=%d body=%v", resp.StatusCode, body)
	}

	empty := testDownload("/downloads/preflight-empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/preflight", map[string]any{
		"accountId": accountID, "sourcePath": "Фото", "destPath": empty,
	})
	if resp.StatusCode != http.StatusOK || body["destNonEmpty"] != false {
		t.Fatalf("empty preflight: status=%d body=%v", resp.StatusCode, body)
	}
}
