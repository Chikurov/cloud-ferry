package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var errYandexCredentialsManaged = errors.New("yandex credentials are managed by the environment")

// yandexCredentials is the app-level OAuth client used by the device flow.
// The secret never leaves the server and is never returned by an API.
type yandexCredentials struct {
	mu       sync.RWMutex
	path     string
	managed  bool
	clientID string
	secret   string
}

type yandexCredentialsFile struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

func newYandexCredentials(path, clientID, clientSecret string) *yandexCredentials {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	c := &yandexCredentials{path: path}
	if clientID != "" && clientSecret != "" {
		c.managed = true
		c.clientID = clientID
		c.secret = clientSecret
		return c
	}
	c.load()
	return c
}

func (c *yandexCredentials) load() {
	if c == nil || c.path == "" {
		return
	}
	data, err := os.ReadFile(c.path)
	if err != nil {
		return
	}
	if info, statErr := os.Stat(c.path); statErr == nil && info.Mode().Perm()&0o077 != 0 {
		_ = os.Chmod(c.path, 0o600)
	}
	var stored yandexCredentialsFile
	if json.Unmarshal(data, &stored) != nil {
		return
	}
	stored.ClientID = strings.TrimSpace(stored.ClientID)
	stored.ClientSecret = strings.TrimSpace(stored.ClientSecret)
	if stored.ClientID == "" || stored.ClientSecret == "" {
		return
	}
	c.clientID = stored.ClientID
	c.secret = stored.ClientSecret
}

func (c *yandexCredentials) managedByEnv() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.managed
}

func (c *yandexCredentials) credentials() (string, string, bool) {
	if c == nil {
		return "", "", false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.clientID, c.secret, c.clientID != "" && c.secret != ""
}

func (c *yandexCredentials) configure(clientID, clientSecret string) error {
	if c == nil {
		return errors.New("yandex credentials storage is not configured")
	}
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" || clientSecret == "" {
		return errors.New("нужны ID и секрет OAuth-приложения")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.managed {
		return errYandexCredentialsManaged
	}
	if c.path == "" {
		return errors.New("yandex credentials storage is not configured")
	}
	if err := writeYandexCredentialsFile(c.path, clientID, clientSecret); err != nil {
		return err
	}
	c.clientID = clientID
	c.secret = clientSecret
	return nil
}

func (c *yandexCredentials) clear() error {
	if c == nil {
		return errors.New("yandex credentials storage is not configured")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.managed {
		return errYandexCredentialsManaged
	}
	if c.path != "" {
		if err := os.Remove(c.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	c.clientID = ""
	c.secret = ""
	return nil
}

func writeYandexCredentialsFile(path, clientID, clientSecret string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create credentials directory: %w", err)
	}
	payload, err := json.Marshal(yandexCredentialsFile{ClientID: clientID, ClientSecret: clientSecret})
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".yandex-oauth-*.tmp")
	if err != nil {
		return fmt.Errorf("create credentials temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("secure credentials temp file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		tmp.Close()
		return fmt.Errorf("write credentials: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync credentials: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close credentials: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("secure credentials: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace credentials: %w", err)
	}
	return nil
}
