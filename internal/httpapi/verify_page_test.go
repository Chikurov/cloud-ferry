package httpapi

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// The verification page is embedded next to the app UI and must be reachable
// without rebuilding the frontend bundle.
func TestVerifyPageIsServed(t *testing.T) {
	server, _, _ := newTestServer(t)

	for _, test := range []struct {
		path string
		want string
	}{
		{"/verify.html", "Проверка Cloud Ferry"},
		{"/verify.js", "run-safe"},
		{"/qr.js", "CloudFerryQR"},
		{"/app.js", "startYandexDevice"},
	} {
		resp, err := server.Client().Get(server.URL + test.path)
		if err != nil {
			t.Fatalf("GET %s: %v", test.path, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", test.path, readErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", test.path, resp.StatusCode)
		}
		if !strings.Contains(string(body), test.want) {
			t.Fatalf("GET %s does not contain %q", test.path, test.want)
		}
	}
}
