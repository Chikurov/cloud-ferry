package httpapi

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeTokenValueRejectsRawAccessToken(t *testing.T) {
	raw := strings.Repeat("y0_AgAA", 8)
	out, err := normalizeTokenValue(" " + raw + " ")
	if err == nil {
		t.Fatalf("a bare access token was accepted: %q", out)
	}
	if !strings.Contains(err.Error(), "JSON") || !strings.Contains(err.Error(), "refresh_token") {
		t.Fatalf("error = %q, want a full-JSON hint", err)
	}
}

func TestNormalizeTokenValueRequiresRefreshToken(t *testing.T) {
	for _, in := range []string{
		`{"access_token":"abc"}`,
		`{"access_token":"abc","refresh_token":""}`,
		`{"access_token":"abc","refresh_token":"   "}`,
		`{"access_token":"abc","refresh_token":123}`,
	} {
		_, err := normalizeTokenValue(in)
		if err == nil {
			t.Fatalf("token without a usable refresh_token was accepted: %s", in)
		}
		if !strings.Contains(err.Error(), "refresh_token") {
			t.Fatalf("error for %s = %q, want a refresh_token hint", in, err)
		}
	}
}

func TestNormalizeTokenValueRequiresAccessToken(t *testing.T) {
	for _, in := range []string{
		`{"refresh_token":"r"}`,
		`{"access_token":"","refresh_token":"r"}`,
		`{"access_token":123,"refresh_token":"r"}`,
	} {
		if _, err := normalizeTokenValue(in); err == nil {
			t.Fatalf("token without access_token was accepted: %s", in)
		}
	}
}

func TestNormalizeTokenValueJSON(t *testing.T) {
	in := "{\n  \"access_token\": \"abc\",\n  \"refresh_token\": \"r\",\n  \"expiry\": \"2030-01-01T00:00:00Z\"\n}"
	out, err := normalizeTokenValue(in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.ContainsAny(out, "\r\n") {
		t.Fatalf("JSON token is not compact: %q", out)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("output is not JSON: %v", err)
	}
	if parsed["access_token"] != "abc" || parsed["refresh_token"] != "r" {
		t.Fatalf("token fields were lost: %v", parsed)
	}
}

func TestNormalizeTokenValueRejectsGarbage(t *testing.T) {
	for _, in := range []string{"", "   ", "short", "{\"foo\":\"bar\"}", "token with spaces inside value ok but too short"} {
		if _, err := normalizeTokenValue(in); err == nil {
			t.Fatalf("expected error for %q", in)
		}
	}
}
