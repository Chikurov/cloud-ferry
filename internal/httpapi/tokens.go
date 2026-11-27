package httpapi

import (
	"encoding/json"
	"errors"
	"strings"
)

// normalizeTokenValue validates a full rclone token JSON and rebuilds it as
// compact JSON. A bare OAuth access token is rejected: rclone 1.76 needs a
// refresh_token, and the app would otherwise create an account that cannot
// renew access once the token expires.
//
// The value is written into rclone.conf as-is, so the rebuilt string must not
// contain a raw newline: pretty-printed JSON from rclone is compacted here.
func normalizeTokenValue(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if token == "" {
		return "", errors.New("Вставьте полный JSON токена: access_token и refresh_token.")
	}
	if !strings.HasPrefix(token, "{") {
		return "", errors.New("Нужен полный JSON токена из rclone: access_token и refresh_token. Одного access-токена недостаточно.")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(token), &fields); err != nil {
		return "", errors.New("Не удалось разобрать JSON токена. Вставьте полный JSON из rclone: access_token и refresh_token.")
	}
	var accessToken string
	if err := json.Unmarshal(fields["access_token"], &accessToken); err != nil || strings.TrimSpace(accessToken) == "" {
		return "", errors.New("В JSON нет поля access_token. Вставьте полный JSON из rclone: access_token и refresh_token.")
	}
	var refreshToken string
	if err := json.Unmarshal(fields["refresh_token"], &refreshToken); err != nil || strings.TrimSpace(refreshToken) == "" {
		return "", errors.New("В JSON нет поля refresh_token. Нужен полный JSON из rclone: без refresh_token доступ не обновится.")
	}
	compact, err := json.Marshal(fields)
	if err != nil {
		return "", errors.New("Не удалось разобрать JSON токена. Вставьте полный JSON из rclone: access_token и refresh_token.")
	}
	return string(compact), nil
}
