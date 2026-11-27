package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestBuildVersionReachesAPI builds the real binary with the same linker flag
// the Dockerfile uses and checks that both public version endpoints report the
// injected value. With a const declaration -X is silently ignored, so this test
// fails if the variable or its wiring regresses.
func TestBuildVersionReachesAPI(t *testing.T) {
	const wantVersion = "9.9.9"

	root := repoRoot(t)
	binary := filepath.Join(t.TempDir(), "cloudferry")
	build := exec.Command("go", "build", "-ldflags", "-X main.version="+wantVersion, "-o", binary, "./cmd/cloudferry")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build with -X main.version: %v\n%s", err, out)
	}

	workDir := t.TempDir()
	downloads := filepath.Join(workDir, "downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatalf("create downloads dir: %v", err)
	}

	logs := &syncBuffer{}
	addr := freeLoopbackAddr(t)
	cmd := exec.Command(binary,
		"-listen", addr,
		"-data", filepath.Join(workDir, "data"),
		"-downloads", downloads,
		"-rc-socket", filepath.Join(workDir, "rclone.sock"),
	)
	cmd.Dir = workDir
	cmd.Env = append(environmentWithout(
		"SPAWN_RCLONE", "CF_REQUIRE_BASIC", "CF_BASIC_USER", "CF_BASIC_PASS",
		"LISTEN_ADDR", "DATA_DIR", "DOWNLOADS_DIR", "RC_SOCKET", "DEST_ROOTS",
		"CF_CREATE_MISSING_ROOTS",
	), "SPAWN_RCLONE=false", "CF_REQUIRE_BASIC=false", "CF_BASIC_USER=", "CF_BASIC_PASS=")
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cloudferry: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("cloudferry output:\n%s", logs.String())
		}
	})

	baseURL := "http://" + addr
	waitForHealthy(t, baseURL+"/api/healthz")

	for _, path := range []string{"/api/healthz", "/api/system"} {
		var body struct {
			Version string `json:"version"`
		}
		getJSON(t, baseURL+path, &body)
		if body.Version != wantVersion {
			t.Errorf("%s version = %q, want %q", path, body.Version, wantVersion)
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func waitForHealthy(t *testing.T, url string) {
	t.Helper()
	client := &http.Client{Timeout: 3 * time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not become healthy within 10s", url)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func getJSON(t *testing.T, url string, out any) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

// environmentWithout drops inherited variables that would override the
// command-line flags or make the standalone auth check reject the test.
func environmentWithout(names ...string) []string {
	drop := make(map[string]bool, len(names))
	for _, name := range names {
		drop[name] = true
	}
	env := os.Environ()
	kept := make([]string, 0, len(env))
	for _, entry := range env {
		name := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			name = entry[:i]
		}
		if drop[name] {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
