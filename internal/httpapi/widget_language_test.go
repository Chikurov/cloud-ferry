package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"cloudferry/internal/store"
)

func TestWidgetLanguage(t *testing.T) {
	server, st, _ := newTestServer(t)

	readWidget := func() map[string]any {
		t.Helper()
		resp, err := server.Client().Get(server.URL + "/api/widget")
		if err != nil {
			t.Fatalf("get widget: %v", err)
		}
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode widget: %v", err)
		}
		return body
	}

	if body := readWidget(); body["state"] != "idle" || body["text"] != "Нет активных скачиваний" {
		t.Fatalf("initial widget = %#v", body)
	}
	if resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/settings/language", map[string]any{"language": "en"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("set language = %d, %#v", resp.StatusCode, body)
	}
	if got := st.Language(); got != "en" {
		t.Fatalf("stored language = %q", got)
	}
	if body := readWidget(); body["state"] != "idle" || body["text"] != "No active downloads" {
		t.Fatalf("english widget = %#v", body)
	}

	if err := st.AddJob(storeJobForWidget()); err != nil {
		t.Fatalf("add job: %v", err)
	}
	if body := readWidget(); body["state"] != "running" || body["progressLabel"] != "Downloading" ||
		body["text"] != "512 B of 1.0 KB · 500 B/s" {
		t.Fatalf("running widget = %#v", body)
	}

	if err := st.UpdateJob("widget-job", func(j *store.Job) bool { j.Status = store.StatusStopping; return true }); err != nil {
		t.Fatalf("set stopping: %v", err)
	}
	if body := readWidget(); body["state"] != "stopping" || body["progressLabel"] != "Stopping" || body["text"] != "Stopping…" {
		t.Fatalf("stopping widget = %#v", body)
	}
	if err := st.UpdateJob("widget-job", func(j *store.Job) bool { j.Status = store.StatusVerifying; return true }); err != nil {
		t.Fatalf("set verifying: %v", err)
	}
	if body := readWidget(); body["state"] != "verifying" || body["progressLabel"] != "Verifying" || body["text"] != "Verifying files…" {
		t.Fatalf("verifying widget = %#v", body)
	}

	if resp, _ := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/settings/language", map[string]any{"language": "de"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unsupported language status = %d, want 400", resp.StatusCode)
	}
}
