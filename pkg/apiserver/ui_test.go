package apiserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func uiTestMux(t *testing.T, dir string) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	registerUI(mux, dir)
	return mux
}

func uiGet(h http.Handler, method, p string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, p, nil))
	return rec
}

func TestUI(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"index.html":       "<html>console</html>",
		"assets/app-1.js":  "console.log(1)",
		"assets/app-1.css": "body{}",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A file outside the UI directory, for the traversal check.
	if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "secret.txt"), []byte("OUTSIDE-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	mux := uiTestMux(t, dir)

	cases := []struct {
		method, path string
		code         int
		body, ctype  string
	}{
		{"GET", "/ui/", 200, "console", "text/html"},
		{"HEAD", "/ui/", 200, "", "text/html"},
		{"GET", "/ui/assets/app-1.js", 200, "console.log(1)", "javascript"},
		{"GET", "/ui/assets/app-1.css", 200, "body{}", "text/css"},
		{"GET", "/ui/assets/", 404, "", ""}, // no listing
		{"GET", "/ui/missing.js", 404, "", ""},
		{"GET", "/ui/../secret.txt", 0, "", ""}, // cleaned by the mux: never the file outside
		{"GET", "/ui/%2e%2e/secret.txt", 0, "", ""},
		{"POST", "/ui/", 405, "", ""},
	}
	for _, c := range cases {
		rec := uiGet(mux, c.method, c.path)
		if strings.Contains(rec.Body.String(), "OUTSIDE-CONTENT") { // a redirect body may name the path, not the content
			t.Errorf("%s %s: served a file outside the UI directory", c.method, c.path)
		}
		if c.code != 0 && rec.Code != c.code {
			t.Errorf("%s %s: code %d, want %d", c.method, c.path, rec.Code, c.code)
		}
		if c.body != "" && !strings.Contains(rec.Body.String(), c.body) {
			t.Errorf("%s %s: body %q, want %q", c.method, c.path, rec.Body.String(), c.body)
		}
		if c.ctype != "" && !strings.Contains(rec.Header().Get("Content-Type"), c.ctype) {
			t.Errorf("%s %s: Content-Type %q, want %q", c.method, c.path, rec.Header().Get("Content-Type"), c.ctype)
		}
	}
}

func TestUIBareRedirectIsRelative(t *testing.T) {
	rec := uiGet(uiTestMux(t, t.TempDir()), "GET", "/ui")
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "ui/" {
		t.Fatalf("GET /ui: %d Location %q, want 301 ui/", rec.Code, rec.Header().Get("Location"))
	}
}

func TestUIMissingDir(t *testing.T) {
	mux := uiTestMux(t, filepath.Join(t.TempDir(), "nope"))
	for _, p := range []string{"/ui/", "/ui/assets/app.js"} {
		if rec := uiGet(mux, "GET", p); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s with no UI directory: %d, want 404", p, rec.Code)
		}
	}
}
