// Package httpapi is the browser-facing layer. It never exposes rclone's rc
// API: every call goes through typed handlers and the rc allowlist.
package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"cloudferry/internal/fsbrowse"
	"cloudferry/internal/health"
	"cloudferry/internal/jobs"
	"cloudferry/internal/rc"
	"cloudferry/internal/store"
	"cloudferry/internal/yandex"
)

//go:embed all:web
var webAssets embed.FS

// sevenDigits matches the confirmation code Yandex shows in the browser.
var sevenDigits = regexp.MustCompile(`^\d{7}$`)

// Engine is the rclone surface used by the HTTP layer. It is an interface so
// handlers can be tested without a running rclone.
type Engine interface {
	Call(ctx context.Context, method string, in, out any) error
	Ping(ctx context.Context) (rc.Version, error)
}

// Config holds server wiring.
type Config struct {
	Store     *store.Store
	Rclone    Engine
	Jobs      *jobs.Manager
	Downloads string   // default destination root, e.g. /downloads
	DestRoots []string // allowed destination roots
	Version   string
	BasicUser string // optional HTTP basic auth for standalone installs
	BasicPass string
	// YandexClientID and YandexClientSecret are the app's own OAuth app
	// credentials. When both are set, the device flow runs on them and the
	// user only enters the confirmation code.
	YandexClientID     string
	YandexClientSecret string
	// YandexCredentialsPath is where a one-time in-app setup stores the OAuth
	// app credentials. Environment credentials take priority and are never
	// written to this file.
	YandexCredentialsPath string
}

// Server serves the UI and the JSON API.
type Server struct {
	accountJobsMu sync.RWMutex
	cfg           Config
	mux           *http.ServeMux

	yandexCreds *yandexCredentials

	flowsMu          sync.Mutex
	flows            map[string]*deviceFlow
	completed        map[string]deviceFlowResult
	flowReservations int

	preflight preflightFlights

	cloud   *cloudInformer
	folders *cloudFoldersCache
	sizes   *cloudSizesCache
	files   *cloudFilesCache
}

// New builds the HTTP handler.
func New(cfg Config) (*Server, error) {
	if cfg.Downloads == "" {
		cfg.Downloads = "/downloads"
	}
	if len(cfg.DestRoots) == 0 {
		cfg.DestRoots = []string{cfg.Downloads}
	}
	cfg.YandexClientID = strings.TrimSpace(cfg.YandexClientID)
	cfg.YandexClientSecret = strings.TrimSpace(cfg.YandexClientSecret)
	s := &Server{
		cfg:         cfg,
		yandexCreds: newYandexCredentials(cfg.YandexCredentialsPath, cfg.YandexClientID, cfg.YandexClientSecret),
		mux:         http.NewServeMux(),
		flows:       map[string]*deviceFlow{},
		completed:   map[string]deviceFlowResult{},
		cloud:       newCloudInformer(cfg.Store, cfg.Rclone, time.Now),
		folders:     newCloudFoldersCache(time.Now),
		sizes:       newCloudSizesCache(time.Now),
		files:       newCloudFilesCache(time.Now),
	}
	if err := s.routes(); err != nil {
		return nil, err
	}
	return s, nil
}

// Handler returns the root handler with security headers and a JSON-only
// guard for mutating requests.
func (s *Server) Handler() http.Handler {
	var handler http.Handler = securityHeaders(requireJSON(s.mux))
	if s.cfg.BasicUser != "" {
		handler = basicAuth(s.cfg.BasicUser, s.cfg.BasicPass, handler)
	}
	return handler
}

// basicAuth protects a standalone install that is reachable over the LAN
// without Umbrel's gateway in front.
func basicAuth(user, pass string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser, gotPass, ok := r.BasicAuth()
		userOK := subtle.ConstantTimeCompare([]byte(gotUser), []byte(user)) == 1
		passOK := subtle.ConstantTimeCompare([]byte(gotPass), []byte(pass)) == 1
		if !ok || !userOK || !passOK {
			w.Header().Set("WWW-Authenticate", `Basic realm="Cloud Ferry", charset="UTF-8"`)
			writeError(w, http.StatusUnauthorized, "Нужен вход в приложение.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		next.ServeHTTP(w, r)
	})
}

// requireJSON rejects mutating requests that are not JSON. It also blocks the
// simplest cross-site form posts, as a defence-in-depth layer behind Umbrel's
// gateway auth.
func requireJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			contentType := r.Header.Get("Content-Type")
			if !strings.HasPrefix(contentType, "application/json") {
				writeError(w, http.StatusUnsupportedMediaType, "Ожидается JSON.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() error {
	sub, err := fs.Sub(webAssets, "web")
	if err != nil {
		return fmt.Errorf("embedded web assets: %w", err)
	}
	s.mux.HandleFunc("GET /api/healthz", s.handleHealth)
	s.mux.HandleFunc("GET /api/readyz", s.handleReady)
	s.mux.HandleFunc("GET /api/widget", s.handleWidget)
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("POST /api/settings/language", s.handleSetLanguage)
	s.mux.HandleFunc("GET /api/system", s.handleSystem)
	s.mux.HandleFunc("GET /api/fs/dirs", s.handleFSDirs)
	s.mux.HandleFunc("GET /api/fs/folders", s.handleFSDirs)
	s.mux.HandleFunc("POST /api/fs/dirs", s.handleFSCreateDir)
	s.mux.HandleFunc("POST /api/accounts", s.handleCreateAccount)
	s.mux.HandleFunc("POST /api/accounts/validate", s.handleValidateAccount)
	s.mux.HandleFunc("GET /api/accounts/validate", s.handleValidateAccountMethodGuard)
	s.mux.HandleFunc("POST /api/oauth/yandex/start", s.handleYandexAuthURL)
	s.mux.HandleFunc("POST /api/oauth/yandex/finish", s.handleYandexFinish)
	s.mux.HandleFunc("GET /api/oauth/yandex/status", s.handleYandexStatus)
	s.mux.HandleFunc("POST /api/oauth/yandex/setup", s.handleYandexSetup)
	s.mux.HandleFunc("DELETE /api/oauth/yandex/setup", s.handleYandexSetupClear)
	s.mux.HandleFunc("POST /api/oauth/yandex/device/start", s.handleDeviceStart)
	s.mux.HandleFunc("GET /api/oauth/yandex/device/{id}", s.handleDeviceStatus)
	s.mux.HandleFunc("DELETE /api/oauth/yandex/device/{id}", s.handleDeviceCancel)
	s.mux.HandleFunc("DELETE /api/accounts/{id}", s.handleDeleteAccount)
	s.mux.HandleFunc("POST /api/accounts/{id}/probe", s.handleProbe)
	s.mux.HandleFunc("GET /api/accounts/{id}/folders", s.handleCloudFolders)
	s.mux.HandleFunc("GET /api/accounts/{id}/files", s.handleCloudFiles)
	s.mux.HandleFunc("POST /api/cloud/sizes", s.handleCloudSizes)
	s.mux.HandleFunc("POST /api/preflight", s.handlePreflight)
	s.mux.HandleFunc("POST /api/jobs/preflight", s.handlePreflight)
	s.mux.HandleFunc("POST /api/jobs/existing", s.handleExistingFolders)
	s.mux.HandleFunc("POST /api/jobs", s.handleCreateJob)
	s.mux.HandleFunc("POST /api/jobs/{id}/stop", s.handleStopJob)
	s.mux.HandleFunc("POST /api/jobs/{id}/resume", s.handleResumeJob)
	s.mux.HandleFunc("GET /api/jobs/{id}/files", s.handleJobFiles)
	s.mux.HandleFunc("POST /api/jobs/{id}/check", s.handleCheckJob)
	s.mux.Handle("GET /", staticHandler(sub))
	return nil
}

func staticHandler(sub fs.FS) http.Handler {
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.ServeFileFS(w, r, sub, "index.html")
			return
		}
		files.ServeHTTP(w, r)
	})
}

// --- handlers ---------------------------------------------------------------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{"ok": true, "version": s.cfg.Version}
	ctx, cancel := contextWithTimeout(r, 4*time.Second)
	defer cancel()
	if v, err := s.cfg.Rclone.Ping(ctx); err != nil {
		// The liveness probe is public: rclone's error text can name sockets,
		// hosts and paths, so the details go to the log and the answer stays a
		// short phrase.
		log.Printf("healthz: rclone ping: %v", err)
		resp["ok"] = false
		resp["rclone"] = nil
		resp["error"] = "rclone недоступен"
	} else {
		resp["rclone"] = v.Version
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleReady is the readiness probe: 200 only when the engine answers rc.
// /api/healthz stays a liveness check that always returns 200 with "ok": false
// when rclone is down, so a restarting engine does not flap the web server;
// /api/readyz uses the HTTP status for orchestration and uptime checks.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 4*time.Second)
	defer cancel()
	version, err := s.cfg.Rclone.Ping(ctx)
	if err != nil {
		log.Printf("readyz: rclone is not ready: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":      false,
			"version": s.cfg.Version,
			"error":   "rclone недоступен",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": s.cfg.Version,
		"rclone":  version.Version,
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	accounts, _ := s.cfg.Store.Snapshot()
	jobList := s.cfg.Store.Jobs()
	for i := range jobList {
		jobList[i] = publicJob(jobList[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":  accounts,
		"jobs":      jobList,
		"downloads": s.cfg.Downloads,
		"roots":     s.cfg.DestRoots,
		"language":  s.cfg.Store.Language(),
	})
}

type languageRequest struct {
	Language string `json:"language"`
}

// handleSetLanguage persists the UI language for server-rendered surfaces such
// as the Umbrel widget. The browser keeps its own copy for immediate reloads.
func (s *Server) handleSetLanguage(w http.ResponseWriter, r *http.Request) {
	var req languageRequest
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}
	if req.Language != "ru" && req.Language != "en" {
		writeError(w, http.StatusBadRequest, "Поддерживаются только русский и английский языки.")
		return
	}
	if err := s.cfg.Store.SetLanguage(req.Language); err != nil {
		s.fail(w, http.StatusInternalServerError, "Не удалось сохранить язык. Попробуйте ещё раз.", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"language": req.Language})
}

// publicJob replaces a technical failure text with the short user phrase.
// rclone's raw error names sockets, remotes and paths; the state file keeps it
// for diagnostics, while the API answers with what the user can act on.
func publicJob(job store.Job) store.Job {
	if job.Error == "" {
		return job
	}
	if job.ErrorTitle != "" {
		job.Error = job.ErrorTitle
	} else {
		job.Error = "Скачивание не завершилось. Попробуйте продолжить или начать заново."
	}
	return job
}

type createAccountRequest struct {
	Name         string `json:"name"`
	Provider     string `json:"provider"` // webdav | yandex-token
	URL          string `json:"url"`
	User         string `json:"user"`
	Password     string `json:"password"`
	Token        string `json:"token"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var req createAccountRequest
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}
	// The create endpoint runs the same form checks as the "check connection"
	// endpoint: scheme, host, allowed lengths and the local-network ban must not
	// depend on which of the two the UI calls.
	if fieldErr := validateAccountInput(&req); fieldErr != nil {
		writeFieldError(w, http.StatusBadRequest, fieldErr.field, fieldErr.message)
		return
	}
	req.Name = limitName(req.Name)
	if req.Name == "" {
		req.Name = "Облако"
	}

	id, err := newID()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, "Не удалось подготовить подключение. Попробуйте ещё раз.", err)
		return
	}
	remote := "cf_" + id

	params, opt, login, err := accountRemoteParams(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()
	call := map[string]any{"name": remote, "type": providerType(req.Provider), "parameters": params, "opt": opt}
	if err := s.cfg.Rclone.Call(ctx, "config/create", call, nil); err != nil {
		s.fail(w, http.StatusBadGateway, "Не удалось подключиться к облаку. Проверьте адрес, логин и пароль.", err)
		return
	}

	account := store.Account{
		ID:        id,
		Name:      req.Name,
		Provider:  req.Provider,
		Remote:    remote,
		CreatedAt: time.Now().UTC(),
	}
	// For WebDAV the login is the only human identity the provider gives us,
	// so it becomes the account name the UI shows. Token and OAuth flows keep
	// the name the client passed.
	if login != "" {
		account.Login = login
		account.Name = login
	}
	if err := s.cfg.Store.AddAccount(account); err != nil {
		s.rollbackRemote(remote)
		s.fail(w, http.StatusInternalServerError, "Не удалось сохранить подключение. Попробуйте ещё раз.", err)
		return
	}
	writeJSON(w, http.StatusCreated, account)
}

// accountRemoteParams maps the account form to rclone's config/create
// arguments. Creating a real account and validating a temporary one must send
// the same parameters, so both go through this single mapping.
func accountRemoteParams(req createAccountRequest) (params, opt map[string]any, login string, err error) {
	switch req.Provider {
	case "webdav":
		user := strings.TrimSpace(req.User)
		if req.URL == "" || user == "" || req.Password == "" {
			return nil, nil, "", errors.New("Заполните адрес, логин и пароль приложения.")
		}
		if fieldErr := validateCredentialField("user", "Логин", user); fieldErr != nil {
			return nil, nil, "", fieldErr
		}
		params = map[string]any{
			"url":    req.URL,
			"vendor": "other",
			"user":   user,
			"pass":   req.Password,
		}
		opt = map[string]any{"nonInteractive": true, "obscure": true}
		return params, opt, limitName(user), nil
	case "yandex-token":
		token := strings.TrimSpace(req.Token)
		if token == "" {
			return nil, nil, "", errors.New("Вставьте полный JSON токена: access_token и refresh_token.")
		}
		normalized, err := normalizeTokenValue(token)
		if err != nil {
			return nil, nil, "", err
		}
		params = map[string]any{"token": normalized}
		if clientID := strings.TrimSpace(req.ClientID); clientID != "" {
			if fieldErr := validateCredentialField("clientId", "ID приложения", clientID); fieldErr != nil {
				return nil, nil, "", fieldErr
			}
			params["client_id"] = clientID
		}
		if secret := strings.TrimSpace(req.ClientSecret); secret != "" {
			if fieldErr := validateCredentialField("clientSecret", "Секрет приложения", secret); fieldErr != nil {
				return nil, nil, "", fieldErr
			}
			params["client_secret"] = secret
		}
		return params, map[string]any{"nonInteractive": true}, "", nil
	default:
		return nil, nil, "", errors.New("Этот способ подключения пока не поддерживается.")
	}
}

// limitName trims and caps a user-supplied cloud name so it cannot break the
// layout or the state file.
func limitName(name string) string {
	name = strings.TrimSpace(name)
	runes := []rune(name)
	if len(runes) > 64 {
		name = strings.TrimSpace(string(runes[:64]))
	}
	return name
}

// rollbackRemote removes a remote that was created but never recorded, so
// rclone.conf does not collect orphans.
func (s *Server) rollbackRemote(remote string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.cfg.Rclone.Call(ctx, "config/delete", map[string]any{"name": remote}, nil); err != nil {
		log.Printf("rollback %s: %v", remote, err)
	}
}

type oauthStartRequest struct {
	ClientID string `json:"clientId"`
}

func (s *Server) handleYandexAuthURL(w http.ResponseWriter, r *http.Request) {
	var req oauthStartRequest
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}
	if strings.TrimSpace(req.ClientID) == "" {
		writeError(w, http.StatusBadRequest, "Укажите ID приложения.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": yandex.AuthURL(req.ClientID)})
}

type oauthFinishRequest struct {
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
	Code         string `json:"code"`
}

func (s *Server) handleYandexFinish(w http.ResponseWriter, r *http.Request) {
	var req oauthFinishRequest
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}
	code := strings.TrimSpace(req.Code)
	clientID := strings.TrimSpace(req.ClientID)
	clientSecret := strings.TrimSpace(req.ClientSecret)
	if clientID == "" || code == "" {
		writeError(w, http.StatusBadRequest, "Укажите ID приложения и код из браузера.")
		return
	}
	if !sevenDigits.MatchString(code) {
		writeError(w, http.StatusBadRequest, "Код из браузера состоит из семи цифр.")
		return
	}
	if fieldErr := validateCredentialField("clientId", "ID приложения", clientID); fieldErr != nil {
		writeError(w, http.StatusBadRequest, fieldErr.message)
		return
	}
	if fieldErr := validateCredentialField("clientSecret", "Секрет приложения", clientSecret); fieldErr != nil {
		writeError(w, http.StatusBadRequest, fieldErr.message)
		return
	}

	exchangeCtx, exchangeCancel := contextWithTimeout(r, 40*time.Second)
	defer exchangeCancel()
	token, err := yandex.Exchange(exchangeCtx, clientID, clientSecret, code)
	if err != nil {
		s.fail(w, http.StatusBadGateway, oauthMessage(err), err)
		return
	}

	createCtx, createCancel := contextWithTimeout(r, 30*time.Second)
	defer createCancel()
	account, err := s.createYandexAccount(createCtx, req.Name, clientID, clientSecret, token)
	if err != nil {
		if isStoreFailure(err) {
			s.fail(w, http.StatusInternalServerError, "Не удалось сохранить подключение. Попробуйте ещё раз.", err)
		} else {
			s.fail(w, http.StatusBadGateway, "Не удалось сохранить подключение. Попробуйте ещё раз.", err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, account)
}

func providerType(provider string) string {
	if provider == "yandex-token" {
		return "yandex"
	}
	return "webdav"
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	s.accountJobsMu.Lock()
	defer s.accountJobsMu.Unlock()
	id := r.PathValue("id")
	account, ok := s.cfg.Store.Account(id)
	if !ok {
		writeError(w, http.StatusNotFound, "Подключение не найдено. Возможно, оно уже отключено.")
		return
	}
	for _, job := range s.cfg.Store.Jobs() {
		// LaunchUncertain means an earlier engine call was not confirmed: it may
		// still be running and keeps the destination blocked. Deleting the
		// account would orphan that marker and make Resume answer 404 for ever.
		active := job.Status == store.StatusRunning || job.Status == store.StatusQueued ||
			job.Status == store.StatusStopping || job.Status == store.StatusVerifying
		if job.AccountID == id && (active || job.LaunchUncertain) {
			writeError(w, http.StatusConflict, "Сначала остановите скачивание из этого облака.")
			return
		}
	}

	// Forget the account before touching rclone. The other order is what
	// creates a zombie: a failed state write would leave an account whose
	// remote is already gone, and every later action would answer 502.
	removed, err := s.cfg.Store.DeleteAccount(id)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, "Не удалось отключить облако. Попробуйте ещё раз.", err)
		return
	}
	if !removed {
		writeError(w, http.StatusNotFound, "Подключение не найдено. Возможно, оно уже отключено.")
		return
	}

	// The account is already forgotten. Remove its rclone section best-effort:
	// a failure leaves an orphan in rclone.conf (logged), which is safer than a
	// zombie account and can no longer be reached through the API.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	if err := s.cfg.Rclone.Call(ctx, "config/delete", map[string]any{"name": account.Remote}, nil); err != nil {
		log.Printf("delete account %s: remove remote %s: %v", id, account.Remote, err)
	}

	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	account, ok := s.cfg.Store.Account(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "Подключение не найдено. Возможно, оно уже отключено.")
		return
	}

	ctx, cancel := contextWithTimeout(r, 40*time.Second)
	defer cancel()

	var about struct {
		Total int64 `json:"total"`
		Used  int64 `json:"used"`
		Free  int64 `json:"free"`
	}
	if err := s.cfg.Rclone.Call(ctx, "operations/about", map[string]any{"fs": account.Remote + ":"}, &about); err != nil {
		if health.IsAuthError(err.Error()) {
			_ = s.cfg.Store.UpdateAccount(account.ID, func(a *store.Account) bool {
				a.Status = store.AccountStatusAuth
				a.StatusNote = "Нужно подключить облако заново"
				a.CheckedAt = time.Now().UTC()
				return true
			})
		}
		s.fail(w, http.StatusBadGateway, "Не удалось узнать занятое место в облаке. Попробуйте ещё раз.", err)
		return
	}
	_ = s.cfg.Store.UpdateAccount(account.ID, func(a *store.Account) bool {
		a.Status = store.AccountStatusOK
		a.StatusNote = ""
		a.CheckedAt = time.Now().UTC()
		return true
	})

	var listing struct {
		List []struct {
			Path  string `json:"Path"`
			Name  string `json:"Name"`
			IsDir bool   `json:"IsDir"`
			Size  int64  `json:"Size"`
		} `json:"list"`
	}
	listCtx, listCancel := contextWithTimeout(r, 40*time.Second)
	defer listCancel()
	warning := ""
	if err := s.cfg.Rclone.Call(listCtx, "operations/list", map[string]any{
		"fs":     account.Remote + ":",
		"remote": "",
		"opt":    map[string]any{"dirsOnly": true},
	}, &listing); err != nil {
		warning = "Не удалось прочитать список папок. Попробуйте проверить подключение ещё раз."
	}

	names := make([]string, 0, len(listing.List))
	for _, item := range listing.List {
		names = append(names, item.Name)
	}

	loginCtx, loginCancel := contextWithTimeout(r, 10*time.Second)
	defer loginCancel()
	login := s.accountLogin(loginCtx, account)

	writeJSON(w, http.StatusOK, map[string]any{
		"about":     about,
		"dirs":      names,
		"warning":   warning,
		"knownUser": login != "",
		"login":     login,
	})
}

// accountLogin reports the login shown in the UI: the WebDAV user name. New
// accounts store it at creation; for accounts saved by older versions rclone's
// own config is the only source. Providers without a login (Yandex OAuth and
// tokens) return an empty string instead of a guessed value.
func (s *Server) accountLogin(ctx context.Context, account store.Account) string {
	if account.Login != "" {
		return account.Login
	}
	if account.Provider != "webdav" {
		return ""
	}
	var stored struct {
		User string `json:"user"`
	}
	if err := s.cfg.Rclone.Call(ctx, "config/get", map[string]any{"name": account.Remote}, &stored); err != nil {
		return ""
	}
	return strings.TrimSpace(stored.User)
}

type preflightRequest struct {
	AccountID       string    `json:"accountId"`
	SourcePath      string    `json:"sourcePath"`
	SourcePaths     *[]string `json:"sourcePaths"`
	SourceFiles     *[]string `json:"sourceFiles"`
	ExcludedFolders []string  `json:"excludedFolders"`
	DestPath        string    `json:"destPath"`
	// Refresh starts a new count instead of joining the one already running
	// for this selection.
	Refresh bool `json:"refresh"`
}

// handlePreflight counts files and bytes in the cloud before a transfer starts.
// It can take a while on large accounts: rclone has to list the tree.
func (s *Server) handlePreflight(w http.ResponseWriter, r *http.Request) {
	var req preflightRequest
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}
	account, ok := s.cfg.Store.Account(req.AccountID)
	if !ok {
		writeError(w, http.StatusNotFound, "Подключение не найдено. Возможно, оно уже отключено.")
		return
	}
	src, err := parseSelection(req.SourcePath, req.SourcePaths, req.SourceFiles, req.ExcludedFolders)
	if err != nil {
		s.sourceError(w, err)
		return
	}
	dst, err := s.cleanDestPath(req.DestPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	key := preflightSelectionKey(account.ID, src, dst)
	call, leader := s.preflight.begin(key, req.Refresh)
	if leader {
		go func() {
			call.result = s.measurePreflight(account, src, dst)
			s.preflight.finish(key, call)
		}()
	}
	select {
	case <-call.done:
		writeJSON(w, call.result.status, call.result.body)
	case <-r.Context().Done():
	}
}

func destinationMayContainFiles(path string) bool {
	dir, err := os.Open(path)
	if err != nil {
		return !os.IsNotExist(err)
	}
	defer dir.Close()
	_, err = dir.Readdirnames(1)
	return err != io.EOF
}

type createJobRequest struct {
	AccountID       string    `json:"accountId"`
	SourcePath      string    `json:"sourcePath"`
	SourcePaths     *[]string `json:"sourcePaths"`
	SourceFiles     *[]string `json:"sourceFiles"`
	ExcludedFolders []string  `json:"excludedFolders"`
	DestPath        string    `json:"destPath"`
	Mode            string    `json:"mode"`
	// ExpectedBytes is the source volume measured by preflight. The manager
	// stores it with the job and uses it to cap the transfer budget; zero
	// means the size is unknown.
	ExpectedBytes int64 `json:"expectedBytes"`
	// ClientToken is an optional client-generated key that makes a retry safe:
	// the same key returns the job it already created instead of starting a
	// second download. The Idempotency-Key header wins over this field.
	ClientToken string `json:"clientToken"`
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	s.accountJobsMu.RLock()
	defer s.accountJobsMu.RUnlock()
	var req createJobRequest
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}
	key, keyField, err := requestIdempotencyKey(r, req.ClientToken)
	if err != nil {
		writeIdempotencyError(w, http.StatusBadRequest, "invalid_request", keyField, err.Error())
		return
	}
	account, ok := s.cfg.Store.Account(req.AccountID)
	if !ok {
		writeError(w, http.StatusNotFound, "Подключение не найдено. Возможно, оно уже отключено.")
		return
	}

	src, err := parseSelection(req.SourcePath, req.SourcePaths, req.SourceFiles, req.ExcludedFolders)
	if err != nil {
		s.sourceError(w, err)
		return
	}
	if req.ExpectedBytes < 0 {
		writeError(w, http.StatusBadRequest, "Объём скачивания не может быть отрицательным.")
		return
	}
	src.ExpectedBytes = req.ExpectedBytes
	dst, err := s.cleanDestPath(req.DestPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode := req.Mode
	if mode == "" {
		mode = "copy"
	}
	if mode != "copy" {
		writeError(w, http.StatusBadRequest, "Скачивание только добавляет файлы. Файлы на Яндекс Диске не удаляются.")
		return
	}

	ctx, cancel := contextWithTimeout(r, 90*time.Second)
	defer cancel()
	job, replayed, err := s.cfg.Jobs.StartIdempotent(ctx, account, src, dst, mode, key)
	switch {
	case errors.Is(err, jobs.ErrIdempotencyConflict):
		writeIdempotencyError(w, http.StatusConflict, "idempotency_conflict", keyField,
			"Этот ключ уже использован для другого скачивания. Возьмите новый ключ.")
		return
	case errors.Is(err, jobs.ErrLaunchUncertain):
		writeError(w, http.StatusConflict, "Предыдущая попытка не подтверждена. Дождитесь связи с движком и продолжите скачивание.")
		return
	case errors.Is(err, jobs.ErrConflict):
		writeError(w, http.StatusConflict, "По этому пути уже идёт скачивание. Дождитесь окончания или остановите его.")
		return
	case errors.Is(err, jobs.ErrInvalidMode):
		writeError(w, http.StatusBadRequest, "Скачивание только добавляет файлы. Файлы на Яндекс Диске не удаляются.")
		return
	case errors.Is(err, jobs.ErrSourceFileNotFound):
		sourceFileNotFound(w, err)
		return
	case errors.Is(err, jobs.ErrSourceNotFound):
		sourceNotFound(w, sourceField(src), err)
		return
	case isLaunchDiskError(err):
		s.failLaunchDisk(w, err)
		return
	case err != nil:
		s.failJob(w, err, "Не удалось начать скачивание. Попробуйте ещё раз.")
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
		writeJSON(w, http.StatusOK, publicJob(job))
		return
	}
	writeJSON(w, http.StatusCreated, publicJob(job))
}

func (s *Server) handleStopJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.cfg.Store.Job(id); !ok {
		writeError(w, http.StatusNotFound, "Скачивание не найдено. Обновите страницу.")
		return
	}
	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()
	_, err := s.cfg.Jobs.Stop(ctx, id)
	if err != nil {
		if _, still := s.cfg.Store.Job(id); !still {
			writeError(w, http.StatusNotFound, "Скачивание не найдено. Обновите страницу.")
			return
		}
	}
	if errors.Is(err, jobs.ErrConflict) {
		writeError(w, http.StatusConflict, "Состояние скачивания изменилось. Обновите список и попробуйте ещё раз.")
		return
	}
	if err != nil {
		// Stop answers as soon as the request is recorded. An engine that cannot
		// confirm the stop does not fail the request: the job stays stopping and
		// the poll loop settles it. A write of that record is a local state
		// failure, so it is always 500 and never 502.
		s.fail(w, http.StatusInternalServerError, "Не удалось сохранить состояние. Обновите страницу и попробуйте снова.", err)
		return
	}
	// The operation is accepted even when the engine has not stopped the
	// transfer yet. The answer names the current record so the UI can keep
	// polling instead of pretending the job is already paused.
	payload := map[string]any{"stopped": id, "warning": ""}
	if current, ok := s.cfg.Store.Job(id); ok {
		mergePublicJob(payload, current)
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleResumeJob(w http.ResponseWriter, r *http.Request) {
	s.accountJobsMu.RLock()
	defer s.accountJobsMu.RUnlock()
	stored, ok := s.cfg.Store.Job(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "Скачивание не найдено. Обновите страницу.")
		return
	}
	// The saved destination may have become unavailable or outside the allowed
	// roots since the job was created (roots can change between restarts).
	// Validate it before the job is claimed or rclone is launched.
	var req struct {
		DestPath string `json:"destPath"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}
	raw := req.DestPath
	if raw == "" {
		raw = stored.Dest
	}
	dest, err := s.cleanDestPath(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := contextWithTimeout(r, 90*time.Second)
	defer cancel()
	if stored.AccountID != "" {
		if _, ok := s.cfg.Store.Account(stored.AccountID); !ok {
			writeError(w, http.StatusNotFound, "Диск этой загрузки отключён.")
			return
		}
	}
	job, err := s.cfg.Jobs.ResumeTo(ctx, stored.ID, dest)
	if errors.Is(err, jobs.ErrLaunchUncertain) {
		writeError(w, http.StatusConflict, "Не удалось подтвердить, что прошлая попытка остановлена. Проверьте связь с движком и повторите.")
		return
	}
	if errors.Is(err, jobs.ErrConflict) {
		writeError(w, http.StatusConflict, "Не удалось продолжить. Проверьте состояние загрузки и выберите свободную папку.")
		return
	}
	if errors.Is(err, jobs.ErrSourceNotFound) {
		sourceNotFound(w, sourceFieldForPaths(stored.SourcePaths), err)
		return
	}
	if errors.Is(err, jobs.ErrSourceFileNotFound) {
		sourceFileNotFound(w, err)
		return
	}
	if isLaunchDiskError(err) {
		s.failLaunchDisk(w, err)
		return
	}
	if err != nil {
		s.failJob(w, err, "Не удалось продолжить скачивание. Возможно, облако отключено — подключите его заново.")
		return
	}
	writeJSON(w, http.StatusOK, publicJob(job))
}

func (s *Server) handleCheckJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.cfg.Store.Job(r.PathValue("id")); !ok {
		writeError(w, http.StatusNotFound, "Скачивание не найдено. Обновите страницу.")
		return
	}
	ctx, cancel := contextWithTimeout(r, 2*time.Hour)
	defer cancel()
	result, err := s.cfg.Jobs.Check(ctx, r.PathValue("id"))
	if errors.Is(err, jobs.ErrConflict) {
		writeError(w, http.StatusConflict, "Проверить можно только завершённое, частичное или прерванное скачивание, и только один раз.")
		return
	}
	if err != nil {
		s.failJob(w, err, "Не удалось проверить файлы. Попробуйте ещё раз.")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleWidget(w http.ResponseWriter, r *http.Request) {
	lang := s.cfg.Store.Language()
	_, jobList := s.cfg.Store.Snapshot()
	strings := widgetStringsFor(lang)
	widget := map[string]any{
		"type":          "text-with-progress",
		"refresh":       "5s",
		"link":          "",
		"title":         "Cloud Ferry",
		"state":         "idle",
		"text":          strings.idle,
		"progressLabel": "",
		"progress":      0,
	}
	for _, job := range jobList {
		if job.Status != store.StatusRunning && job.Status != store.StatusStopping && job.Status != store.StatusVerifying {
			continue
		}
		progress := 0.0
		if job.Stats.TotalBytes > 0 {
			progress = float64(job.Stats.Bytes) / float64(job.Stats.TotalBytes)
			if progress > 1 {
				progress = 1
			}
		}
		switch job.Status {
		case store.StatusStopping:
			widget["state"] = "stopping"
			widget["text"] = strings.stopping
			widget["progressLabel"] = strings.stoppingLabel
		case store.StatusVerifying:
			widget["state"] = "verifying"
			widget["text"] = strings.verifying
			widget["progressLabel"] = strings.verifyingLabel
		default:
			widget["state"] = "running"
			widget["text"] = fmt.Sprintf(strings.running, humanBytesFor(lang, job.Stats.Bytes),
				humanBytesFor(lang, job.Stats.TotalBytes), humanBytesFor(lang, int64(job.Stats.Speed)))
			widget["progressLabel"] = strings.runningLabel
		}
		widget["progress"] = progress
		break
	}
	writeJSON(w, http.StatusOK, widget)
}

type widgetStrings struct {
	idle           string
	running        string
	runningLabel   string
	stopping       string
	stoppingLabel  string
	verifying      string
	verifyingLabel string
}

func widgetStringsFor(lang string) widgetStrings {
	if lang == "en" {
		return widgetStrings{
			idle:           "No active downloads",
			running:        "%s of %s · %s/s",
			runningLabel:   "Downloading",
			stopping:       "Stopping…",
			stoppingLabel:  "Stopping",
			verifying:      "Verifying files…",
			verifyingLabel: "Verifying",
		}
	}
	return widgetStrings{
		idle:           "Нет активных скачиваний",
		running:        "%s из %s · %s/с",
		runningLabel:   "Скачивание",
		stopping:       "Останавливаем…",
		stoppingLabel:  "Остановка",
		verifying:      "Проверяем файлы…",
		verifyingLabel: "Проверка",
	}
}

// --- validation -------------------------------------------------------------

func cleanSourcePath(p string) (string, error) {
	// Only surrounding slashes are noise. A space at either end, including a
	// trailing one, can be part of the real cloud folder name.
	p = strings.Trim(p, "/")
	if p == "" {
		return "", nil
	}
	cleaned := path.Clean(p)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", errors.New("Проверьте путь в облаке.")
	}
	if strings.HasPrefix(cleaned, "/") {
		return "", errors.New("Укажите папку в облаке без косой черты в начале.")
	}
	return cleaned, nil
}

func (s *Server) cleanDestPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		p = s.cfg.Downloads
	}
	cleaned, err := fsbrowse.ValidateDest(s.cfg.DestRoots, p)
	if err != nil {
		return "", s.destError(err)
	}
	return cleaned, nil
}

// destPathError keeps the short user sentence while preserving the fsbrowse
// sentinel, so a handler can pick the HTTP status without parsing the message.
type destPathError struct {
	message string
	cause   error
}

func (e *destPathError) Error() string { return e.message }

func (e *destPathError) Unwrap() error { return e.cause }

// destError turns a validation sentinel into a short user sentence.
func (s *Server) destError(err error) error {
	var message string
	switch {
	case errors.Is(err, fsbrowse.ErrInvalidPath):
		message = "Укажите полный путь на сервере, например /downloads."
	case errors.Is(err, fsbrowse.ErrOutsideRoots):
		message = fmt.Sprintf("В эту папку сохранять нельзя. Доступные папки: %s.", strings.Join(s.cfg.DestRoots, ", "))
	case errors.Is(err, fsbrowse.ErrSymlink):
		message = "Эта папка ведёт за пределы доступной. Выберите другую."
	case errors.Is(err, fsbrowse.ErrNotDir):
		message = "Это файл, а не папка."
	default:
		message = "Не удалось проверить папку на сервере. Попробуйте ещё раз."
	}
	return &destPathError{message: message, cause: err}
}

// --- helpers ----------------------------------------------------------------

// ErrBodyTooLarge is returned for requests above the size limit.
var ErrBodyTooLarge = errors.New("body too large")

func decodeJSON(r *http.Request, dst any) error {
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(body) > maxBody {
		return ErrBodyTooLarge
	}
	if len(body) == 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("bad json: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("http: write response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// fail logs the technical cause and shows a human sentence to the user.
func (s *Server) fail(w http.ResponseWriter, status int, msg string, err error) {
	if err != nil {
		log.Printf("%s: %v", msg, err)
	}
	writeError(w, status, msg)
}

// failJob tells a local state failure from an engine failure. Store errors are
// not an upstream outage: the user gets 500 and a short phrase, while the
// technical cause (which may name a path) stays in the log.
func (s *Server) failJob(w http.ResponseWriter, err error, message string) {
	if isStoreFailure(err) {
		s.fail(w, http.StatusInternalServerError, "Не удалось сохранить состояние. Обновите страницу и попробуйте снова.", err)
		return
	}
	s.fail(w, http.StatusBadGateway, message, err)
}

// isLaunchDiskError reports whether a launch failed because of the local
// destination volume. These are not engine outages: the user can free space or
// pick another folder.
func isLaunchDiskError(err error) bool {
	return errors.Is(err, jobs.ErrNoSpace) || errors.Is(err, jobs.ErrDiskUnknown)
}

func (s *Server) failLaunchDisk(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, jobs.ErrNoSpace):
		s.fail(w, http.StatusInsufficientStorage,
			"В папке назначения не хватает свободного места. Освободите место или выберите другую папку.", err)
	case errors.Is(err, jobs.ErrDiskUnknown):
		s.fail(w, http.StatusServiceUnavailable,
			"Не удалось определить свободное место в папке назначения. Попробуйте ещё раз.", err)
	default:
		s.failJob(w, err, "Не удалось начать скачивание. Попробуйте ещё раз.")
	}
}

// mergePublicJob flattens the public job fields into payload without replacing
// keys that already describe the operation (stopped, warning).
func mergePublicJob(payload map[string]any, job store.Job) {
	raw, err := json.Marshal(publicJob(job))
	if err != nil {
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return
	}
	for key, value := range fields {
		if _, exists := payload[key]; !exists {
			payload[key] = value
		}
	}
	payload["job"] = publicJob(job)
}

// isStoreFailure reports whether err came from writing state.json rather than
// from rclone. store.saveLocked wraps filesystem errors in *fs.PathError or
// *os.LinkError, and an update of an unknown record returns os.ErrNotExist;
// rclone failures are rc.APIError, network or context errors. Classifying the
// error shape here keeps jobs and store untouched.
func isStoreFailure(err error) bool {
	if err == nil {
		return false
	}
	// Engine transport and cancellation failures are never state writes.
	// A dial to a missing unix socket wraps ENOENT, so the os.ErrNotExist
	// check below would otherwise misclassify it as a broken state file.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// Use the concrete *net.OpError: *fs.PathError also implements net.Error
	// through Timeout/Temporary, and a state-file failure must stay a store
	// failure.
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return false
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return true
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return true
	}
	return errors.Is(err, os.ErrNotExist)
}

func (s *Server) badRequest(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrBodyTooLarge) {
		s.fail(w, http.StatusRequestEntityTooLarge, "Запрос слишком большой.", err)
		return
	}
	s.fail(w, http.StatusBadRequest, "Не удалось прочитать запрос. Обновите страницу и попробуйте снова.", err)
}

func oauthMessage(err error) string {
	var oauthErr *yandex.OAuthError
	if errors.As(err, &oauthErr) {
		switch oauthErr.Code {
		case "invalid_grant", "expired_token":
			return "Код не подошёл или уже истёк. Получите новый код и попробуйте снова."
		case "invalid_client", "invalid_request":
			return "ID или секрет приложения не подошли. Проверьте их в настройках приложения на oauth.yandex.ru."
		case "unauthorized_client":
			return "У приложения не включён вход через Яндекс ID. Включите его в настройках приложения."
		}
	}
	return "Яндекс не принял код. Получите новый код и попробуйте снова."
}

func newID() (string, error) {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func contextWithTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}

func humanBytes(n int64) string {
	return humanBytesFor("ru", n)
}

// humanBytesFor formats the widget's byte counts in the selected language.
// The rest of the app formats sizes in the browser, so this is the only
// server-side formatter and it must keep the units in sync with the widget.
func humanBytesFor(lang string, n int64) string {
	const unit = 1024
	if n < unit {
		if lang == "en" {
			return fmt.Sprintf("%d B", n)
		}
		return fmt.Sprintf("%d Б", n)
	}
	units := []string{"К", "М", "Г", "Т", "П", "Э"}
	suffix := "Б"
	if lang == "en" {
		units = []string{"K", "M", "G", "T", "P", "E"}
		suffix = "B"
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < len(units)-1; v /= unit {
		div *= unit
		exp++
	}
	value := fmt.Sprintf("%.1f", float64(n)/float64(div))
	if lang != "en" {
		value = strings.Replace(value, ".", ",", 1)
	}
	return value + " " + units[exp] + suffix
}
