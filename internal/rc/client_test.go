package rc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func fakeServer(t *testing.T, handler http.HandlerFunc) (socket string) {
	t.Helper()

	// macOS caps unix socket paths at ~104 bytes, so use a short directory
	// instead of t.TempDir() with the test name in it.
	dir, err := os.MkdirTemp("/tmp", "cf")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socket = filepath.Join(dir, "r.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = os.Remove(socket)
	})
	return socket
}

func TestCallSendsJSONAndAuth(t *testing.T) {
	var gotPath, gotUser, gotPass, gotBody string
	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUser, gotPass, _ = r.BasicAuth()
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		gotBody = string(buf)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"v1.76.0","decomposed":[1,76,0],"isGit":false}`))
	})

	client := NewClient(socket, "user", "secret")
	var version Version
	if err := client.Call(context.Background(), "core/version", map[string]any{"short": true}, &version); err != nil {
		t.Fatalf("call: %v", err)
	}

	if gotPath != "/core/version" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotUser != "user" || gotPass != "secret" {
		t.Fatalf("auth = %q/%q", gotUser, gotPass)
	}
	if gotBody != `{"short":true}` {
		t.Fatalf("body = %q", gotBody)
	}
	if version.Version != "v1.76.0" {
		t.Fatalf("version = %q", version.Version)
	}
}

func TestCallSurfacesErrorFieldWith200(t *testing.T) {
	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":"[410 - GoneError] Gone"}`))
	})

	client := NewClient(socket, "", "")
	err := client.Call(context.Background(), "operations/list", map[string]any{"fs": "yandex:"}, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %v", err)
	}
	if apiErr.Body != "[410 - GoneError] Gone" {
		t.Fatalf("body = %q", apiErr.Body)
	}
}

func TestCallSurfacesNon200(t *testing.T) {
	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"upstream"}`))
	})

	client := NewClient(socket, "", "")
	err := client.Call(context.Background(), "core/stats", nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadGateway {
		t.Fatalf("expected 502 APIError, got %v", err)
	}
}

func TestCallRejectsMethodsOutsideAllowlist(t *testing.T) {
	var hits atomic.Int32
	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{}`))
	})

	client := NewClient(socket, "", "")
	// The allowlist is deliberately small: methods the app does not use are
	// removed from it, starting with the ones that never had a caller.
	for _, method := range []string{
		"core/command", "config/dump", "config/setpath", "operations/getfile", "mount/mount",
		"operations/fsinfo", "config/update", "config/listremotes", "config/providers",
	} {
		err := client.Call(context.Background(), method, nil, nil)
		if !errors.Is(err, ErrMethodNotAllowed) {
			t.Fatalf("%s: expected ErrMethodNotAllowed, got %v", method, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("server was hit %d times", hits.Load())
	}
}

func TestPing(t *testing.T) {
	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"v1.76.0"}`))
	})
	client := NewClient(socket, "", "")
	version, err := client.Ping(context.Background())
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if version.Version != "v1.76.0" {
		t.Fatalf("version = %q", version.Version)
	}
}

func TestCallSendsEmptyJSONObjectWhenNoInput(t *testing.T) {
	var gotBody string
	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		gotBody = string(buf)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"v1.76.0"}`))
	})

	client := NewClient(socket, "", "")
	if err := client.Call(context.Background(), "core/version", nil, nil); err != nil {
		t.Fatalf("call: %v", err)
	}
	if gotBody != `{}` {
		t.Fatalf("body = %q, want {}", gotBody)
	}
}

func TestUnreachableSocketIsNotAPIError(t *testing.T) {
	client := NewClient(filepath.Join(t.TempDir(), "missing.sock"), "", "")
	err := client.Call(context.Background(), "core/version", nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !IsUnavailable(err) {
		t.Fatalf("expected unavailable, got %v", err)
	}
}

func TestCallReportsOversizedResponse(t *testing.T) {
	previous := maxResponseBytes
	maxResponseBytes = 64
	t.Cleanup(func() { maxResponseBytes = previous })

	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"padding":"` + strings.Repeat("x", 200) + `"}`))
	})

	client := NewClient(socket, "", "")
	var out map[string]any
	err := client.Call(context.Background(), "operations/list", nil, &out)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}
}

func TestCallWithPayloadErrorKeepsErrorField(t *testing.T) {
	// job/status answers 200 with success=false and the reason in "error".
	// A plain Call would surface APIError; the payload variant must decode it.
	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"finished":true,"success":false,"error":"failed to open source object: 503 Service Unavailable","executeId":"e1"}`))
	})
	client := NewClient(socket, "", "")

	var status struct {
		Finished bool   `json:"finished"`
		Success  bool   `json:"success"`
		Error    string `json:"error"`
	}
	if err := client.CallWithPayloadError(context.Background(), "job/status", map[string]any{"jobid": 1}, &status); err != nil {
		t.Fatalf("payload call: %v", err)
	}
	if !status.Finished || status.Success {
		t.Fatalf("status = %+v", status)
	}
	if !strings.Contains(status.Error, "503") {
		t.Fatalf("error = %q", status.Error)
	}

	var plain struct {
		Finished bool `json:"finished"`
	}
	err := client.Call(context.Background(), "job/status", map[string]any{"jobid": 1}, &plain)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("plain Call error = %v, want APIError", err)
	}
}

func TestStreamCallCountsResponseLargerThanBufferedLimit(t *testing.T) {
	// The match list is deliberately larger than maxResponseBytes: a buffered
	// Call must reject it, while StreamCall counts it without keeping it.
	entry := `"` + strings.Repeat("a", 100) + `",`
	const items = 350_000
	body := `{"hashType":"md5","match":[` + strings.Repeat(entry, items) + `"end"],"differ":["bad"],"success":false}`
	if int64(len(body)) <= maxResponseBytes {
		t.Fatalf("test body is %d bytes, want more than %d", len(body), maxResponseBytes)
	}

	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
	client := NewClient(socket, "", "")

	var buffered struct {
		Match []string `json:"match"`
	}
	if err := client.Call(context.Background(), "operations/check", nil, &buffered); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("buffered call error = %v, want ErrResponseTooLarge", err)
	}

	matched := 0
	hashType := ""
	err := client.StreamCall(context.Background(), "operations/check", map[string]any{"match": true}, func(key string, dec *json.Decoder) error {
		switch key {
		case "hashType":
			return dec.Decode(&hashType)
		case "match":
			tok, err := dec.Token()
			if err != nil {
				return err
			}
			if delim, ok := tok.(json.Delim); !ok || delim != '[' {
				return errors.New("match is not an array")
			}
			for dec.More() {
				var value string
				if err := dec.Decode(&value); err != nil {
					return err
				}
				matched++
			}
			_, err = dec.Token()
			return err
		default:
			var value any
			return dec.Decode(&value)
		}
	})
	if err != nil {
		t.Fatalf("stream call: %v", err)
	}
	if matched != items+1 {
		t.Fatalf("matched = %d, want %d", matched, items+1)
	}
	if hashType != "md5" {
		t.Fatalf("hashType = %q", hashType)
	}
}

func TestStreamCallSurfacesNon200(t *testing.T) {
	socket := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	})
	client := NewClient(socket, "", "")
	err := client.StreamCall(context.Background(), "operations/check", nil, func(string, *json.Decoder) error { return nil })
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("stream call error = %v, want a 500 APIError", err)
	}
}

func TestStreamCallRejectsDisallowedMethod(t *testing.T) {
	client := NewClient(filepath.Join(t.TempDir(), "missing.sock"), "", "")
	err := client.StreamCall(context.Background(), "core/command", nil, func(string, *json.Decoder) error { return nil })
	if !errors.Is(err, ErrMethodNotAllowed) {
		t.Fatalf("err = %v, want ErrMethodNotAllowed", err)
	}
}

func TestJobStopgroupIsAllowed(t *testing.T) {
	if !Allowed("job/stopgroup") {
		t.Fatal("job/stopgroup must be in the allowlist: launch cleanup depends on it")
	}
	if Allowed("job/stop") {
		t.Fatal("job/stop must not be in the allowlist: numeric ids are unsafe after a restart")
	}
}

// job/list is read-only and is the only way to map a job id to the rclone
// instance that owns it after a restart. The manager must be able to call it.
func TestJobListIsAllowed(t *testing.T) {
	if !Allowed("job/list") {
		t.Fatal("job/list must be in the allowlist: stop confirmation depends on it")
	}
}
