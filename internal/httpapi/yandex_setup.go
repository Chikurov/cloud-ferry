package httpapi

import (
	"errors"
	"net/http"
	"strings"
)

type yandexSetupRequest struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

func (s *Server) handleYandexSetup(w http.ResponseWriter, r *http.Request) {
	var req yandexSetupRequest
	if err := decodeJSON(r, &req); err != nil {
		s.badRequest(w, err)
		return
	}
	req.ClientID = strings.TrimSpace(req.ClientID)
	req.ClientSecret = strings.TrimSpace(req.ClientSecret)
	if req.ClientID == "" {
		writeFieldError(w, http.StatusBadRequest, "clientId", "Вставьте ID OAuth-приложения.")
		return
	}
	if req.ClientSecret == "" {
		writeFieldError(w, http.StatusBadRequest, "clientSecret", "Вставьте секрет OAuth-приложения.")
		return
	}
	if fieldErr := validateCredentialField("clientId", "ID приложения", req.ClientID); fieldErr != nil {
		writeFieldError(w, http.StatusBadRequest, fieldErr.field, fieldErr.message)
		return
	}
	if fieldErr := validateCredentialField("clientSecret", "Секрет приложения", req.ClientSecret); fieldErr != nil {
		writeFieldError(w, http.StatusBadRequest, fieldErr.field, fieldErr.message)
		return
	}
	if err := s.yandexCreds.configure(req.ClientID, req.ClientSecret); err != nil {
		if errors.Is(err, errYandexCredentialsManaged) {
			writeError(w, http.StatusConflict, "Ключи уже заданы на сервере. Измените их в окружении Cloud Ferry.")
			return
		}
		s.fail(w, http.StatusInternalServerError, "Не удалось сохранить настройки входа. Попробуйте ещё раз.", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]bool{"available": true})
}

func (s *Server) handleYandexSetupClear(w http.ResponseWriter, r *http.Request) {
	if err := s.yandexCreds.clear(); err != nil {
		if errors.Is(err, errYandexCredentialsManaged) {
			writeError(w, http.StatusConflict, "Ключи заданы в окружении Cloud Ferry и не удаляются из приложения.")
			return
		}
		s.fail(w, http.StatusInternalServerError, "Не удалось удалить настройки входа. Попробуйте ещё раз.", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"available": false})
}
