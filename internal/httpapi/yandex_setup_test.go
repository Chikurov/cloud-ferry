package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestYandexCredentialsPersistAndStayPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "yandex-oauth.json")
	first := newYandexCredentials(path, "", "")
	if _, _, ok := first.credentials(); ok {
		t.Fatal("empty credentials reported available")
	}
	if err := first.configure("client-id", "client-secret"); err != nil {
		t.Fatalf("configure: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat credentials: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mode = %o, want 600", mode)
	}
	second := newYandexCredentials(path, "", "")
	id, secret, ok := second.credentials()
	if !ok || id != "client-id" || secret != "client-secret" {
		t.Fatalf("reloaded credentials = %q/%q, ok=%v", id, secret, ok)
	}
	if err := second.clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("credentials file still exists: %v", err)
	}
}

func TestYandexCredentialsEnvironmentWins(t *testing.T) {
	store := newYandexCredentials(filepath.Join(t.TempDir(), "yandex.json"), "env-id", "env-secret")
	if err := store.configure("new-id", "new-secret"); !errors.Is(err, errYandexCredentialsManaged) {
		t.Fatalf("configure error = %v, want managed", err)
	}
	if id, secret, ok := store.credentials(); !ok || id != "env-id" || secret != "env-secret" {
		t.Fatalf("environment credentials changed: %q/%q", id, secret)
	}
}

func TestYandexSetupEndpointPersistsWithoutReturningSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "yandex-oauth.json")
	server, _, _, _, _ := newTestServerWith(t, func(cfg *Config) {
		cfg.YandexCredentialsPath = path
	})

	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/oauth/yandex/setup", map[string]any{
		"clientId": "client-id", "clientSecret": "client-secret",
	})
	if resp.StatusCode != http.StatusCreated || body["available"] != true {
		t.Fatalf("setup: status=%d body=%v", resp.StatusCode, body)
	}
	if _, ok := body["clientSecret"]; ok {
		t.Fatal("setup response exposed the secret")
	}
	resp, body = doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/oauth/yandex/status", nil)
	if resp.StatusCode != http.StatusOK || body["available"] != true {
		t.Fatalf("status: code=%d body=%v", resp.StatusCode, body)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	var file yandexCredentialsFile
	if err := json.Unmarshal(raw, &file); err != nil || file.ClientID != "client-id" || file.ClientSecret != "client-secret" {
		t.Fatalf("stored credentials = %+v, err=%v", file, err)
	}
}

func TestYandexSetupRejectsControlCharacters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "yandex-oauth.json")
	server, _, _, _, _ := newTestServerWith(t, func(cfg *Config) {
		cfg.YandexCredentialsPath = path
	})
	resp, body := doJSON(t, server.Client(), http.MethodPost, server.URL+"/api/oauth/yandex/setup", map[string]any{
		"clientId": "client\nid", "clientSecret": "secret",
	})
	if resp.StatusCode != http.StatusBadRequest || body["field"] != "clientId" {
		t.Fatalf("invalid setup: status=%d body=%v", resp.StatusCode, body)
	}
}
