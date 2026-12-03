package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloudferry/internal/jobs"
	"cloudferry/internal/rc"
	"cloudferry/internal/store"
)

// The UI reads responses with a 15s timeout. A longer server poll would be
// canceled by the browser even though the flow is still valid.
func TestDevicePollTimeoutStaysBelowBrowserReadTimeout(t *testing.T) {
	const browserReadTimeout = 15 * time.Second // API_TIMEOUT.read in web/app-state.js
	if devicePollTimeout <= 0 || devicePollTimeout >= browserReadTimeout {
		t.Fatalf("devicePollTimeout = %v, want below the browser's %v timeout", devicePollTimeout, browserReadTimeout)
	}
}

func TestDeviceFlowKeepsFlowAfterClientCancel(t *testing.T) {
	fake := newFakeYandex(t, 300, 0)
	fake.setTokenDelay(300 * time.Millisecond)
	server, st, engine := newTestServer(t)

	flowID, _ := startDeviceFlow(t, server, map[string]any{
		"name": "Яндекс", "clientId": "cid", "clientSecret": "secret",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/oauth/yandex/device/"+flowID, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := server.Client().Do(req); err == nil {
		t.Fatal("the request was expected to be canceled by the client")
	}

	// The canceled poll must not remove the flow: the next GET finishes it.
	resp, body := doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/oauth/yandex/device/"+flowID, nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "done" {
		t.Fatalf("retry after client cancel: %d %v", resp.StatusCode, body)
	}
	if accounts := st.Accounts(); len(accounts) != 1 {
		t.Fatalf("accounts = %+v, want one", accounts)
	}
	if got := engine.count("config/create"); got != 1 {
		t.Fatalf("config/create calls = %d, want 1", got)
	}
}

func TestDeviceFlowKeepsFlowAfterUpstream5xx(t *testing.T) {
	fake := newFakeYandex(t, 300, 0)
	fake.failTokenPolls(1)
	server, st, _ := newTestServer(t)

	flowID, _ := startDeviceFlow(t, server, map[string]any{
		"name": "Яндекс", "clientId": "cid", "clientSecret": "secret",
	})

	resp, body := doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/oauth/yandex/device/"+flowID, nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "pending" {
		t.Fatalf("5xx poll: %d %v, want a retryable pending answer", resp.StatusCode, body)
	}
	if len(st.Accounts()) != 0 {
		t.Fatalf("a failed poll created accounts: %+v", st.Accounts())
	}

	resp, body = doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/oauth/yandex/device/"+flowID, nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "done" {
		t.Fatalf("retry after 5xx: %d %v", resp.StatusCode, body)
	}
	if accounts := st.Accounts(); len(accounts) != 1 {
		t.Fatalf("accounts = %+v, want one", accounts)
	}
	if got := len(fake.tokenForms()); got != 2 {
		t.Fatalf("token polls = %d, want 2", got)
	}
}

func TestDeviceFlowRetriesAccountCreationWithSameToken(t *testing.T) {
	fake := newFakeYandex(t, 300, 0)
	server, st, engine := newTestServer(t)
	engine.setError("config/create", errors.New("rclone config write failed"))

	flowID, _ := startDeviceFlow(t, server, map[string]any{
		"name": "Яндекс", "clientId": "cid", "clientSecret": "secret",
	})

	resp, body := doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/oauth/yandex/device/"+flowID, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("failed account creation: %d %v, want 502", resp.StatusCode, body)
	}
	if got := len(fake.tokenForms()); got != 1 {
		t.Fatalf("token polls = %d, want 1", got)
	}
	if len(st.Accounts()) != 0 {
		t.Fatalf("a failed config/create stored accounts: %+v", st.Accounts())
	}
	if got := engine.count("config/delete"); got != 1 {
		t.Fatalf("rollback calls = %d, want 1", got)
	}

	// The token is already issued; the retry must not poll the consumed device
	// code again or create a second account.
	engine.setError("config/create", nil)
	resp, body = doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/oauth/yandex/device/"+flowID, nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "done" {
		t.Fatalf("retry after config/create failure: %d %v", resp.StatusCode, body)
	}
	if got := len(fake.tokenForms()); got != 1 {
		t.Fatalf("retry polled Yandex again: %d token requests", got)
	}
	if got := engine.count("config/create"); got != 2 {
		t.Fatalf("config/create calls = %d, want 2", got)
	}
	if accounts := st.Accounts(); len(accounts) != 1 {
		t.Fatalf("accounts = %+v, want one", accounts)
	}
}

// lostResponseWriter makes the response fail after the handler has done its
// work, like a browser connection that dropped at the wrong moment.
type lostResponseWriter struct {
	header http.Header
}

func (w *lostResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *lostResponseWriter) WriteHeader(int) {}

func (w *lostResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("client went away")
}

func TestDeviceFlowReplaysAccountAfterLostResponse(t *testing.T) {
	newFakeYandex(t, 300, 0)
	server, st, engine, api, _ := newTestServerWith(t, withServerYandexCredentials)
	flowID, _ := startDeviceFlow(t, server, nil)

	// The account is created, but the browser never receives the answer.
	req := httptest.NewRequest(http.MethodGet, "/api/oauth/yandex/device/"+flowID, nil)
	api.Handler().ServeHTTP(&lostResponseWriter{}, req)
	if accounts := st.Accounts(); len(accounts) != 1 {
		t.Fatalf("accounts after a lost response = %+v, want one", accounts)
	}

	resp, body := doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/oauth/yandex/device/"+flowID, nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "done" {
		t.Fatalf("replay after lost response: %d %v", resp.StatusCode, body)
	}
	if accounts := st.Accounts(); len(accounts) != 1 {
		t.Fatalf("replay created a second account: %+v", accounts)
	}
	if got := engine.count("config/create"); got != 1 {
		t.Fatalf("config/create calls = %d, want 1", got)
	}
}

func TestCreateAccountRebuildsPrettyToken(t *testing.T) {
	server, _, engine := newTestServer(t)
	pretty := "{\n  \"access_token\": \"at\",\n  \"refresh_token\": \"rt\",\n  \"expiry\": \"2030-01-01T00:00:00Z\"\n}"

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "yandex-token", "token": pretty,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", resp.StatusCode, body)
	}
	call, ok := engine.find("config/create")
	if !ok {
		t.Fatal("config/create was not called")
	}
	params, _ := call.input["parameters"].(map[string]any)
	token, _ := params["token"].(string)
	if strings.ContainsAny(token, "\r\n") {
		t.Fatalf("token reached config/create with a newline: %q", token)
	}
	if !json.Valid([]byte(token)) {
		t.Fatalf("token is not JSON: %q", token)
	}
}

func TestCredentialFieldsRejectConfigBreakingCharacters(t *testing.T) {
	server, _, engine := newTestServer(t)

	for name, field := range map[string]map[string]any{
		"client id newline":     {"clientId": "cid\ninjected"},
		"client secret CR":      {"clientSecret": "sec\rret"},
		"client id NUL":         {"clientId": "cid\x00bad"},
		"client secret unicode": {"clientSecret": "sec\u2028ret"},
		"client id too long":    {"clientId": strings.Repeat("c", maxValidateUserLen+1)},
	} {
		body := map[string]any{
			"name": "Яндекс", "provider": "yandex-token", "token": validTokenJSON,
		}
		for key, value := range field {
			body[key] = value
		}
		resp, decoded := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, body = %v", name, resp.StatusCode, decoded)
		}
	}
	if got := engine.count("config/create"); got != 0 {
		t.Fatalf("invalid credentials reached config/create %d times", got)
	}

	// The device-flow start validates credentials it takes from the body too.
	fake := newFakeYandex(t, 300, 0)
	resp, decoded := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/oauth/yandex/device/start", map[string]any{
		"clientId": "cid\nbad", "clientSecret": "secret",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("device start: status = %d, body = %v", resp.StatusCode, decoded)
	}
	if got := len(fake.deviceForms()); got != 0 {
		t.Fatalf("invalid device credentials reached Yandex %d times", got)
	}
	resp, decoded = doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/oauth/yandex/device/start", map[string]any{
		"clientId": strings.Repeat("c", maxValidateUserLen+1), "clientSecret": "secret",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("long device clientId: status = %d, body = %v", resp.StatusCode, decoded)
	}

	// The code-finish endpoint writes the same values into rclone.conf.
	resp, decoded = doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/oauth/yandex/finish", map[string]any{
		"clientId": "cid\rbad", "clientSecret": "secret", "code": "1234567",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("yandex finish: status = %d, body = %v", resp.StatusCode, decoded)
	}
}

// breakStateWrites makes every store save fail by putting a directory where the
// atomic writer wants its temporary file. It is restored by the returned
// function or by test cleanup.
func breakStateWrites(t *testing.T, dir string) func() {
	t.Helper()
	tmp := filepath.Join(dir, "state.json.tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatalf("break state writes: %v", err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if err := os.RemoveAll(tmp); err != nil {
			t.Errorf("restore state writes: %v", err)
		}
	}
	t.Cleanup(restore)
	return restore
}

func TestCreateAccountStoreFailureIsShort500(t *testing.T) {
	var logs bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	server, st, engine, _, dir := newTestServerWith(t, nil)
	breakStateWrites(t, dir)

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "webdav",
		"url": "https://webdav.yandex.ru", "user": "user", "password": "app-password",
	})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %v, want 500", resp.StatusCode, body)
	}
	message, _ := body["error"].(string)
	for _, leak := range []string{dir, "state.json", "write state", "is a directory"} {
		if strings.Contains(message, leak) {
			t.Fatalf("raw store error leaked to the client: %q", message)
		}
	}
	if len(st.Accounts()) != 0 {
		t.Fatalf("a failed save stored accounts: %+v", st.Accounts())
	}
	if got := engine.count("config/delete"); got != 1 {
		t.Fatalf("rollback calls = %d, want 1", got)
	}
	if !strings.Contains(logs.String(), "state.json.tmp") {
		t.Fatalf("technical cause was not logged: %q", logs.String())
	}
}

func TestCreateJobStoreFailureIsShort500(t *testing.T) {
	server, st, engine, _, dir := newTestServerWith(t, nil)
	_, account := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "yandex-token", "token": validTokenJSON,
	})
	accountID, _ := account["id"].(string)
	breakStateWrites(t, dir)

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs", map[string]any{
		"accountId": accountID, "destPath": testDownload("/downloads/store-failure"),
	})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %v, want 500", resp.StatusCode, body)
	}
	if message, _ := body["error"].(string); strings.Contains(message, "state.json") || strings.Contains(message, dir) {
		t.Fatalf("raw store error leaked to the client: %q", message)
	}
	if got := engine.count("sync/copy"); got != 0 {
		t.Fatalf("a job that could not be stored was launched %d times", got)
	}
	if jobs := st.Jobs(); len(jobs) != 0 {
		t.Fatalf("jobs = %+v, want none", jobs)
	}
}

func TestStopJobStoreFailureIsShort500Not502(t *testing.T) {
	server, _, _, _, dir := newTestServerWith(t, nil)
	_, account := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "yandex-token", "token": validTokenJSON,
	})
	accountID, _ := account["id"].(string)
	_, job := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs", map[string]any{
		"accountId": accountID, "destPath": testDownload("/downloads/stop-store-failure"),
	})
	jobID, _ := job["id"].(string)
	breakStateWrites(t, dir)

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/"+jobID+"/stop", nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %v, want 500", resp.StatusCode, body)
	}
	if message, _ := body["error"].(string); strings.Contains(message, "state.json") || strings.Contains(message, dir) {
		t.Fatalf("raw store error leaked to the client: %q", message)
	}
}

func TestResumeJobStoreFailureIsShort500Not502(t *testing.T) {
	server, st, engine, _, dir := newTestServerWith(t, nil)
	_, account := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "yandex-token", "token": validTokenJSON,
	})
	accountID, _ := account["id"].(string)
	if err := st.AddJob(store.Job{
		ID: "paused-store", AccountID: accountID, Source: "cf_x:", Dest: testDownload("/downloads/paused-store"),
		Mode: "copy", Status: store.StatusInterrupted, Group: "g", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add job: %v", err)
	}
	breakStateWrites(t, dir)

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/paused-store/resume", map[string]any{})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %v, want 500", resp.StatusCode, body)
	}
	if message, _ := body["error"].(string); strings.Contains(message, "state.json") || strings.Contains(message, dir) {
		t.Fatalf("raw store error leaked to the client: %q", message)
	}
	if got := engine.count("sync/copy"); got != 0 {
		t.Fatalf("resume launched %d transfers despite a failed store write", got)
	}
}

func TestCheckJobStoreFailureIsShort500Not502(t *testing.T) {
	server, st, engine, _, dir := newTestServerWith(t, nil)
	_, account := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "yandex-token", "token": validTokenJSON,
	})
	accountID, _ := account["id"].(string)
	if err := st.AddJob(store.Job{
		ID: "checked-store", AccountID: accountID, Source: "cf_x:", Dest: testDownload("/downloads/checked-store"),
		Mode: "copy", Status: store.StatusDone, Group: "g", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add job: %v", err)
	}
	breakStateWrites(t, dir)

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/checked-store/check", nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %v, want 500", resp.StatusCode, body)
	}
	if message, _ := body["error"].(string); strings.Contains(message, "state.json") || strings.Contains(message, dir) {
		t.Fatalf("raw store error leaked to the client: %q", message)
	}
	if got := engine.count("operations/check"); got != 1 {
		t.Fatalf("operations/check calls = %d, want 1", got)
	}
}

func TestDeleteAccountStoreFailureKeepsRemote(t *testing.T) {
	server, st, engine, _, dir := newTestServerWith(t, nil)
	_, account := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "yandex-token", "token": validTokenJSON,
	})
	accountID, _ := account["id"].(string)
	stored, ok := st.Account(accountID)
	if !ok {
		t.Fatalf("account %q was not stored", accountID)
	}
	restore := breakStateWrites(t, dir)

	resp, body := doJSON(t, server.Client(), http.MethodDelete, server.URL+"/api/accounts/"+accountID, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %v, want 500", resp.StatusCode, body)
	}
	if message, _ := body["error"].(string); strings.Contains(message, "state.json") || strings.Contains(message, dir) {
		t.Fatalf("raw store error leaked to the client: %q", message)
	}
	// State is written first: when it fails, the remote must still be there,
	// so the user can retry instead of getting a zombie account.
	if _, ok := st.Account(accountID); !ok {
		t.Fatal("the account disappeared although the state write failed")
	}
	if got := engine.count("config/delete"); got != 0 {
		t.Fatalf("remote was deleted before state: %d config/delete calls", got)
	}

	restore()
	resp, body = doJSON(t, server.Client(), http.MethodDelete, server.URL+"/api/accounts/"+accountID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retry status = %d, body = %v", resp.StatusCode, body)
	}
	if _, ok := st.Account(accountID); ok {
		t.Fatal("the account is still in the state after a successful delete")
	}
	call, ok := engine.find("config/delete")
	if !ok {
		t.Fatal("config/delete was not called")
	}
	if call.input["name"] != stored.Remote {
		t.Fatalf("deleted remote = %v, want %q", call.input["name"], stored.Remote)
	}
}

func TestDeleteAccountRemoteFailureStillForgetsAccount(t *testing.T) {
	server, st, engine, _, _ := newTestServerWith(t, nil)
	_, account := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "yandex-token", "token": validTokenJSON,
	})
	accountID, _ := account["id"].(string)
	engine.setError("config/delete", errors.New("rclone is busy"))

	resp, body := doJSON(t, server.Client(), http.MethodDelete, server.URL+"/api/accounts/"+accountID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %v, want 200", resp.StatusCode, body)
	}
	if _, ok := st.Account(accountID); ok {
		t.Fatal("a best-effort remote failure left a zombie account")
	}
}

func TestStateDoesNotExposeRawJobErrors(t *testing.T) {
	server, st, _, _, _ := newTestServerWith(t, nil)
	raw := "rclone sync/copy: dial unix /run/rclone/rclone.sock: connect: connection refused"
	if err := st.AddJob(store.Job{
		ID: "titled", Status: store.StatusFailed, CreatedAt: time.Now().UTC(),
		Error: raw, ErrorTitle: "Нет связи с облаком",
	}); err != nil {
		t.Fatalf("add titled job: %v", err)
	}
	if err := st.AddJob(store.Job{
		ID: "untitled", Status: store.StatusFailed, CreatedAt: time.Now().UTC(),
		Error: raw,
	}); err != nil {
		t.Fatalf("add untitled job: %v", err)
	}

	resp, body := doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/state", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %v", resp.StatusCode, body)
	}
	jobs, _ := body["jobs"].([]any)
	if len(jobs) != 2 {
		t.Fatalf("jobs = %v, want 2", body["jobs"])
	}
	for _, item := range jobs {
		job, _ := item.(map[string]any)
		message, _ := job["error"].(string)
		for _, leak := range []string{"rclone", "unix", "/run/", "connection refused"} {
			if strings.Contains(message, leak) {
				t.Fatalf("job %v exposes raw rclone text: %q", job["id"], message)
			}
		}
		switch job["id"] {
		case "titled":
			if message != "Нет связи с облаком" {
				t.Fatalf("titled error = %q, want the user hint", message)
			}
		case "untitled":
			if message == "" {
				t.Fatal("untitled job lost its user-facing error")
			}
		}
	}
}

func TestTokenEndpointsRequireFullJSON(t *testing.T) {
	server, _, engine := newTestServer(t)
	rawToken := strings.Repeat("y0_AgAA", 8)
	cases := map[string]struct {
		token string
		want  string
	}{
		"raw access token":      {token: rawToken, want: "refresh_token"},
		"missing refresh_token": {token: `{"access_token":"at"}`, want: "refresh_token"},
		"empty refresh_token":   {token: `{"access_token":"at","refresh_token":"  "}`, want: "refresh_token"},
		"missing access_token":  {token: `{"refresh_token":"rt"}`, want: "access_token"},
	}
	for name, tc := range cases {
		t.Run("validate/"+name, func(t *testing.T) {
			resp, body := doValidate(t, server, tokenValidatePayload(tc.token))
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %v, want 400", resp.StatusCode, body)
			}
			if body["code"] != "invalid_request" || body["field"] != "token" {
				t.Fatalf("body = %v, want invalid_request on token", body)
			}
			message, _ := body["error"].(string)
			if !strings.Contains(message, tc.want) || !strings.Contains(message, "JSON") {
				t.Fatalf("error = %q, want a full-JSON hint naming %s", message, tc.want)
			}
		})
		t.Run("create/"+name, func(t *testing.T) {
			resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", tokenValidatePayload(tc.token))
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %v, want 400", resp.StatusCode, body)
			}
			message, _ := body["error"].(string)
			if !strings.Contains(message, tc.want) || !strings.Contains(message, "JSON") {
				t.Fatalf("error = %q, want a full-JSON hint naming %s", message, tc.want)
			}
		})
	}
	if got := engine.count("config/create"); got != 0 {
		t.Fatalf("invalid tokens reached config/create %d times", got)
	}
}

// TestMissingRcloneSocketIsEngineFailure covers the case where a missing unix
// socket wraps ENOENT: it is an engine outage, not a broken state file, and
// every job action must answer 502.
func TestMissingRcloneSocketIsEngineFailure(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	root := filepath.Join(dir, "downloads")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("create downloads root: %v", err)
	}
	// Keep the socket path short: unix sockets are limited to ~104 bytes, and
	// a too-long path fails with EINVAL instead of the ENOENT we want to test.
	socket := filepath.Join("/tmp", fmt.Sprintf("cf-missing-%d.sock", time.Now().UnixNano()))
	client := rc.NewClient(socket, "", "")
	manager := jobs.NewManager(st, client, jobs.Options{})
	api, err := New(Config{
		Store: st, Rclone: client, Jobs: manager,
		Downloads: root, DestRoots: []string{root}, Version: "test",
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	server := httptest.NewServer(api.Handler())
	t.Cleanup(server.Close)

	if err := st.AddAccount(store.Account{
		ID: "acc", Name: "Яндекс", Provider: "yandex-token", Remote: "cf_x", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add account: %v", err)
	}
	if err := client.Call(context.Background(), "core/version", nil, nil); err == nil {
		t.Fatal("a missing socket unexpectedly answered")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing socket error = %v, want ENOENT wrapping", err)
	} else if isStoreFailure(err) {
		t.Fatalf("a missing rclone socket is classified as a store failure: %v", err)
	}

	assertEngineFailure := func(name string, resp *http.Response, body map[string]any) {
		t.Helper()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%s: status = %d, body = %v, want 502", name, resp.StatusCode, body)
		}
		message, _ := body["error"].(string)
		if strings.Contains(message, "состояние") {
			t.Fatalf("%s: engine failure was reported as a state failure: %q", name, message)
		}
	}

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs", map[string]any{
		"accountId": "acc", "destPath": filepath.Join(root, "create"),
	})
	assertEngineFailure("create", resp, body)

	if err := st.AddJob(store.Job{
		ID: "running", AccountID: "acc", Source: "cf_x:", Dest: filepath.Join(root, "stop"),
		Mode: "copy", Status: store.StatusRunning, RcloneJobID: 1, Group: "g", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add running job: %v", err)
	}
	// Stop is accepted before the engine confirms it: with no socket the record
	// stays stopping and is polled later, so the request is 200, not 502.
	resp, body = doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/running/stop", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stop: status = %d, body = %v, want 200", resp.StatusCode, body)
	}
	if body["status"] != store.StatusStopping {
		t.Fatalf("stop: status = %v, want stopping", body["status"])
	}

	if err := st.AddJob(store.Job{
		ID: "paused", AccountID: "acc", Source: "cf_x:", Dest: filepath.Join(root, "resume"),
		Mode: "copy", Status: store.StatusInterrupted, Group: "g", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add interrupted job: %v", err)
	}
	resp, body = doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/paused/resume", map[string]any{})
	assertEngineFailure("resume", resp, body)

	if err := st.AddJob(store.Job{
		ID: "done", AccountID: "acc", Source: "cf_x:", Dest: filepath.Join(root, "check"),
		Mode: "copy", Status: store.StatusDone, Group: "g", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add done job: %v", err)
	}
	resp, body = doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/jobs/done/check", nil)
	assertEngineFailure("check", resp, body)
}

func TestWebDAVUserRejectsControlCharactersButAllowsSpaces(t *testing.T) {
	server, _, engine := newTestServer(t)
	payload := func(user string) map[string]any {
		return map[string]any{
			"name": "Яндекс", "provider": "webdav",
			"url": "https://webdav.yandex.ru", "user": user, "password": "app-password",
		}
	}

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", payload("user\ninjected"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("newline in user: status = %d, body = %v, want 400", resp.StatusCode, body)
	}
	if message, _ := body["error"].(string); strings.Contains(message, "injected") {
		t.Fatalf("raw user value leaked into the error: %q", message)
	}
	if got := engine.count("config/create"); got != 0 {
		t.Fatalf("control characters in user reached config/create %d times", got)
	}

	resp, body = doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", payload("user name"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("space in user: status = %d, body = %v, want 201", resp.StatusCode, body)
	}
}

func TestDeleteAccountBlocksLaunchUncertainJob(t *testing.T) {
	server, st, engine, _, _ := newTestServerWith(t, nil)
	_, account := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/accounts", map[string]any{
		"name": "Яндекс", "provider": "yandex-token", "token": validTokenJSON,
	})
	accountID, _ := account["id"].(string)
	stored, ok := st.Account(accountID)
	if !ok {
		t.Fatalf("account %q was not stored", accountID)
	}
	if err := st.AddJob(store.Job{
		ID: "uncertain", AccountID: accountID, Source: "cf_x:", Dest: testDownload("/downloads/uncertain"),
		Mode: "copy", Status: store.StatusFailed, Group: "migrate/uncertain",
		LaunchUncertain: true, IdempotencyKey: "uncertain-key", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("add uncertain job: %v", err)
	}

	resp, body := doJSON(t, server.Client(), http.MethodDelete, server.URL+"/api/accounts/"+accountID, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, body = %v, want 409", resp.StatusCode, body)
	}
	if _, ok := st.Account(accountID); !ok {
		t.Fatal("the account was deleted while its launch was uncertain")
	}
	if got := engine.count("config/delete"); got != 0 {
		t.Fatalf("remote was deleted before the uncertain job was resolved: %d config/delete calls", got)
	}

	// Resolving the marker (as Resume does after stopping the old attempt)
	// makes the account deletable again.
	if err := st.UpdateJob("uncertain", func(job *store.Job) bool {
		job.LaunchUncertain = false
		return true
	}); err != nil {
		t.Fatalf("resolve uncertain job: %v", err)
	}
	resp, body = doJSON(t, server.Client(), http.MethodDelete, server.URL+"/api/accounts/"+accountID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status after resolve = %d, body = %v", resp.StatusCode, body)
	}
	if _, ok := st.Account(accountID); ok {
		t.Fatal("the account is still present after a successful delete")
	}
	call, ok := engine.find("config/delete")
	if !ok {
		t.Fatal("config/delete was not called after the uncertain job was resolved")
	}
	if call.input["name"] != stored.Remote {
		t.Fatalf("deleted remote = %v, want %q", call.input["name"], stored.Remote)
	}
}
