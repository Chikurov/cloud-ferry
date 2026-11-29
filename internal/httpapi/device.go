package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"cloudferry/internal/store"
	"cloudferry/internal/yandex"
)

// deviceFlow is a pending device authorization: the user is entering userCode
// on Yandex while we poll for the token.
type deviceFlow struct {
	pollMu       sync.Mutex
	id           string
	clientID     string
	clientSecret string
	name         string
	deviceCode   string
	expiresAt    time.Time
	// token is the token Yandex already issued for this flow. It is kept so a
	// failed config/create can be retried without polling again: the device
	// code may already be consumed, and a retry must not create a second
	// account.
	token *yandex.Token
}

// deviceFlowResult is the account a completed flow created. It is kept for a
// short while so a repeated GET (a lost response, a browser retry) returns the
// same account instead of a 404 or a second one.
type deviceFlowResult struct {
	account   store.Account
	expiresAt time.Time
}

const deviceDeviceID = "umbrel-cloud-ferry"
const deviceDeviceName = "Umbrel"

// Each pending flow holds a Yandex device code and one of our slots until it is
// confirmed or expires, so an unbounded number of starts would let one caller
// exhaust the server. The lifetime cap also keeps an abandoned flow from
// occupying a slot for long.
const (
	maxDeviceFlows        = 5
	deviceFlowMaxLifetime = 10 * time.Minute
	// devicePollTimeout must stay below the UI's 15s read timeout: otherwise a
	// slow Yandex answer makes the browser abort a poll that the server would
	// have finished, and the user has to restart the login for no reason.
	devicePollTimeout = 12 * time.Second
	// completedFlowLifetime is long enough for a lost response to be retried
	// and short enough not to keep accounts in memory forever.
	completedFlowLifetime = 5 * time.Minute
)

type deviceStartRequest struct {
	Name         string `json:"name"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

func (s *Server) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	var req deviceStartRequest
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}

	// The server's own OAuth app takes priority: with it configured the user
	// only enters the confirmation code. Credentials in the body are still
	// accepted when the server has none, so older clients keep working.
	clientID, clientSecret, serverCredentials := s.yandexServerCredentials()
	if !serverCredentials {
		clientID = strings.TrimSpace(req.ClientID)
		clientSecret = strings.TrimSpace(req.ClientSecret)
	}
	if clientID == "" || clientSecret == "" {
		writeError(w, http.StatusBadRequest, "Нужны ID и секрет приложения: без них Яндекс не выдаст код.")
		return
	}
	if fieldErr := validateCredentialField("clientId", "ID приложения", clientID); fieldErr != nil {
		if serverCredentials {
			s.fail(w, http.StatusInternalServerError, "Вход через Яндекс временно недоступен. Попробуйте другой способ.", fieldErr)
			return
		}
		writeError(w, http.StatusBadRequest, fieldErr.message)
		return
	}
	if fieldErr := validateCredentialField("clientSecret", "Секрет приложения", clientSecret); fieldErr != nil {
		if serverCredentials {
			s.fail(w, http.StatusInternalServerError, "Вход через Яндекс временно недоступен. Попробуйте другой способ.", fieldErr)
			return
		}
		writeError(w, http.StatusBadRequest, fieldErr.message)
		return
	}
	if !s.reserveDeviceFlow(time.Now()) {
		writeError(w, http.StatusTooManyRequests, "Слишком много одновременных входов. Завершите начатый или повторите через несколько минут.")
		return
	}
	// Only the public client id may be logged: the secret stays out of logs.
	log.Printf("yandex oauth: device flow started for client id %s", clientID)

	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()
	auth, err := yandex.RequestDeviceCode(ctx, clientID, deviceDeviceID, deviceDeviceName)
	if err != nil {
		s.releaseDeviceFlowReservation()
		s.fail(w, http.StatusBadGateway, oauthMessage(err), err)
		return
	}

	lifetime := deviceFlowLifetime(auth)
	flow := &deviceFlow{
		id:           randomID(),
		clientID:     clientID,
		clientSecret: clientSecret,
		name:         limitName(req.Name),
		deviceCode:   auth.DeviceCode,
		expiresAt:    time.Now().Add(lifetime),
	}
	s.storeDeviceFlow(flow)

	writeJSON(w, http.StatusOK, map[string]any{
		"flowId":          flow.id,
		"userCode":        auth.UserCode,
		"verificationUrl": auth.VerificationURL,
		"interval":        auth.Interval,
		"expiresIn":       int(lifetime / time.Second),
	})
}

// handleYandexStatus tells the UI whether the app has its own OAuth app, so it
// either hides the client credentials or asks for them. The credentials
// themselves are never returned.
func (s *Server) handleYandexStatus(w http.ResponseWriter, r *http.Request) {
	_, _, available := s.yandexServerCredentials()
	managed := s.yandexCreds != nil && s.yandexCreds.managedByEnv()
	writeJSON(w, http.StatusOK, map[string]bool{"available": available, "managed": managed})
}

// yandexServerCredentials reports the app's own OAuth app credentials. Both
// parts must be set: a lone client id cannot refresh a token later.
func (s *Server) yandexServerCredentials() (clientID, clientSecret string, ok bool) {
	if s.yandexCreds != nil {
		return s.yandexCreds.credentials()
	}
	return s.cfg.YandexClientID, s.cfg.YandexClientSecret,
		s.cfg.YandexClientID != "" && s.cfg.YandexClientSecret != ""
}

func (s *Server) handleDeviceStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	flow, ok := s.takeFlow(id)
	if !ok {
		if account, done := s.takeCompletedFlow(id); done {
			writeJSON(w, http.StatusOK, map[string]any{"status": "done", "account": account})
			return
		}
		writeError(w, http.StatusNotFound, "Код устарел. Начните вход заново.")
		return
	}
	flow.pollMu.Lock()
	defer flow.pollMu.Unlock()
	if _, live := s.takeFlow(flow.id); !live {
		if account, done := s.takeCompletedFlow(flow.id); done {
			writeJSON(w, http.StatusOK, map[string]any{"status": "done", "account": account})
			return
		}
		writeError(w, http.StatusNotFound, "Этот вход уже завершён.")
		return
	}

	token := flow.token
	if token == nil {
		// Keep the poll below the browser's read timeout and do not treat a
		// canceled request as a dead flow: the user may have already confirmed
		// the code in Yandex.
		ctx, cancel := contextWithTimeout(r, devicePollTimeout)
		polled, pending, err := yandex.PollDeviceToken(ctx, flow.clientID, flow.clientSecret, flow.deviceCode)
		cancel()
		if pending {
			writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
			return
		}
		if err != nil {
			if devicePollRetryable(err) {
				// A network failure, a 5xx or a canceled browser request says
				// nothing about the flow: the next poll may still get the token.
				log.Printf("yandex oauth: poll device flow %s: %v", flow.id, err)
				writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
				return
			}
			// A terminal OAuth denial means the code itself can never be
			// exchanged; unlike a transport failure it is safe to forget it.
			s.dropFlow(flow.id)
			writeJSON(w, http.StatusOK, map[string]string{"status": "error", "message": oauthMessage(err)})
			return
		}
		flow.token = &polled
		token = flow.token
	}

	// The token is already issued. Finishing the account must not depend on
	// the browser still waiting: the client gives up after 15s, while
	// config/create may take longer, and a retry must reuse this token instead
	// of polling the consumed device code again.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 35*time.Second)
	defer cancel()
	account, err := s.createYandexAccount(ctx, flow.name, flow.clientID, flow.clientSecret, *token)
	if err != nil {
		if isStoreFailure(err) {
			s.fail(w, http.StatusInternalServerError, "Не удалось сохранить подключение. Попробуйте ещё раз.", err)
		} else {
			s.fail(w, http.StatusBadGateway, "Не удалось сохранить подключение. Попробуйте ещё раз.", err)
		}
		return
	}
	// Only a real account completes the flow. A failed create leaves the flow
	// with its token in place, so the retry can finish the same account.
	s.completeFlow(flow, account)
	writeJSON(w, http.StatusOK, map[string]any{"status": "done", "account": account})
}

func (s *Server) handleDeviceCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Wait for an in-flight poll or account creation for this flow, so DELETE
	// cannot report a cancel while a new account is being written.
	if flow, ok := s.takeFlow(id); ok {
		flow.pollMu.Lock()
		s.dropFlow(id)
		flow.pollMu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "canceled"})
}

// takeFlow returns a live flow and removes expired ones.
func (s *Server) takeFlow(id string) (*deviceFlow, bool) {
	s.flowsMu.Lock()
	defer s.flowsMu.Unlock()

	flow, ok := s.flows[id]
	if !ok {
		return nil, false
	}
	if time.Now().After(flow.expiresAt) {
		delete(s.flows, id)
		return nil, false
	}
	return flow, true
}

// completeFlow replaces a live flow with its result. It runs only after the
// account was stored successfully: the flow must survive config/create and
// store failures so the next GET can retry without a second account.
func (s *Server) completeFlow(flow *deviceFlow, account store.Account) {
	s.flowsMu.Lock()
	defer s.flowsMu.Unlock()
	if s.flows[flow.id] == flow {
		delete(s.flows, flow.id)
	}
	s.completed[flow.id] = deviceFlowResult{
		account:   account,
		expiresAt: time.Now().Add(completedFlowLifetime),
	}
}

// takeCompletedFlow returns the account a just-finished flow created, so a
// repeated GET after a lost response is idempotent.
func (s *Server) takeCompletedFlow(id string) (store.Account, bool) {
	s.flowsMu.Lock()
	defer s.flowsMu.Unlock()
	result, ok := s.completed[id]
	if !ok {
		return store.Account{}, false
	}
	if time.Now().After(result.expiresAt) {
		delete(s.completed, id)
		return store.Account{}, false
	}
	return result.account, true
}

// devicePollRetryable tells a temporary poll failure from a final one. A 5xx,
// a network error or a canceled request leaves the flow alive; only Yandex
// saying the code is unusable ends it.
func devicePollRetryable(err error) bool {
	var oauthErr *yandex.OAuthError
	if errors.As(err, &oauthErr) {
		switch oauthErr.Code {
		case "authorization_pending", "slow_down", "server_error", "temporarily_unavailable":
			return true
		default:
			return false
		}
	}
	return true
}

func (s *Server) dropFlow(id string) {
	s.flowsMu.Lock()
	defer s.flowsMu.Unlock()
	delete(s.flows, id)
}

// reserveDeviceFlow claims one of the limited concurrent-flow slots. Expired
// flows are pruned first, so an abandoned flow never blocks a new start. The
// reservation is held while Yandex issues the device code, so simultaneous
// starts cannot overshoot the limit.
func (s *Server) reserveDeviceFlow(now time.Time) bool {
	s.flowsMu.Lock()
	defer s.flowsMu.Unlock()
	s.pruneFlowsLocked(now)
	if len(s.flows)+s.flowReservations >= maxDeviceFlows {
		return false
	}
	s.flowReservations++
	return true
}

// storeDeviceFlow records a started flow and consumes its reservation.
func (s *Server) storeDeviceFlow(flow *deviceFlow) {
	s.flowsMu.Lock()
	defer s.flowsMu.Unlock()
	if s.flowReservations > 0 {
		s.flowReservations--
	}
	s.flows[flow.id] = flow
}

// releaseDeviceFlowReservation gives the slot back when Yandex rejected the
// start, so a failed request does not count against the limit.
func (s *Server) releaseDeviceFlowReservation() {
	s.flowsMu.Lock()
	defer s.flowsMu.Unlock()
	if s.flowReservations > 0 {
		s.flowReservations--
	}
}

func (s *Server) pruneFlowsLocked(now time.Time) {
	for id, flow := range s.flows {
		if now.After(flow.expiresAt) {
			delete(s.flows, id)
		}
	}
	for id, result := range s.completed {
		if now.After(result.expiresAt) {
			delete(s.completed, id)
		}
	}
}

// deviceFlowLifetime keeps a pending flow for at most ten minutes, even when
// Yandex offers a longer window: a slot must not be held indefinitely.
func deviceFlowLifetime(auth yandex.DeviceAuth) time.Duration {
	lifetime := time.Duration(auth.ExpiresIn) * time.Second
	if lifetime <= 0 || lifetime > deviceFlowMaxLifetime {
		return deviceFlowMaxLifetime
	}
	return lifetime
}

// createYandexAccount writes the token into rclone and records the account.
func (s *Server) createYandexAccount(ctx context.Context, name, clientID, clientSecret string, token yandex.Token) (store.Account, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	// Defence in depth: every caller validates the form, but these values are
	// written into rclone.conf and must never carry a newline or control char.
	if fieldErr := validateCredentialField("clientId", "ID приложения", clientID); fieldErr != nil {
		return store.Account{}, fieldErr
	}
	if clientSecret != "" {
		if fieldErr := validateCredentialField("clientSecret", "Секрет приложения", clientSecret); fieldErr != nil {
			return store.Account{}, fieldErr
		}
	}
	tokenJSON, err := token.RcloneToken(time.Now())
	if err != nil {
		return store.Account{}, err
	}
	id, err := newID()
	if err != nil {
		return store.Account{}, err
	}
	remote := "cf_" + id

	parameters := map[string]any{"client_id": clientID, "token": tokenJSON}
	if clientSecret != "" {
		parameters["client_secret"] = clientSecret
	}
	call := map[string]any{
		"name":       remote,
		"type":       "yandex",
		"parameters": parameters,
		"opt":        map[string]any{"nonInteractive": true},
	}
	if err := s.cfg.Rclone.Call(ctx, "config/create", call, nil); err != nil {
		// The call may have written the section before it failed. Removing the
		// unique remote is safe when it is absent and prevents an orphan that a
		// retry would duplicate.
		s.rollbackRemote(remote)
		return store.Account{}, err
	}

	if name = limitName(name); name == "" {
		name = "Яндекс Диск"
	}
	account := store.Account{
		ID:        id,
		Name:      name,
		Provider:  "yandex-oauth",
		Remote:    remote,
		CreatedAt: time.Now().UTC(),
		Status:    store.AccountStatusUnknown,
	}
	if err := s.cfg.Store.AddAccount(account); err != nil {
		s.rollbackRemote(remote)
		return store.Account{}, err
	}
	return account, nil
}

func randomID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return time.Now().UTC().Format("20060102150405")
	}
	return hex.EncodeToString(buf)
}
