package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func consoleBundle() fstest.MapFS {
	return fstest.MapFS{
		"index.html":             {Data: []byte("<!doctype html><div id=app></div>")},
		"assets/index-abc123.js": {Data: []byte("console.log(1)")},
		"favicon.svg":            {Data: []byte("<svg/>")},
	}
}

func TestConsoleHandler_ServesBundledFiles(t *testing.T) {
	h := NewConsoleHandler(consoleBundle())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/index-abc123.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Body.String() != "console.log(1)" {
		t.Errorf("expected the asset's bytes, got %q", rec.Body.String())
	}
	// Vite fingerprints everything under assets/, so those URLs can never mean
	// different bytes later.
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Errorf("expected assets to be cached immutably, got %q", cc)
	}

	// Nothing else in the bundle is hashed, so nothing else may be cached that way.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/favicon.svg", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "" {
		t.Errorf("did not expect an immutable cache header on an unhashed file, got %q", cc)
	}
}

// The console owns its own routes, so a deep link or a reload has to reach the
// shell rather than a 404 — that is the whole reason this is not a bare
// http.FileServer.
func TestConsoleHandler_FallsBackToIndexForConsoleRoutes(t *testing.T) {
	h := NewConsoleHandler(consoleBundle())

	for _, target := range []string{"/", "/tools", "/mcp", "/settings", "/no/such/route"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: expected 200, got %d", target, rec.Code)
			continue
		}
		if rec.Body.String() != "<!doctype html><div id=app></div>" {
			t.Errorf("%s: expected the shell, got %q", target, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Errorf("%s: expected an HTML content type, got %q", target, ct)
		}
		// index.html names the hashed asset files, so a stale copy asks for chunks
		// an upgraded binary no longer has.
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: expected no-store on the shell, got %q", target, cc)
		}
	}
}

// A bare `go build` produces a binary with no console in it, because web/embed.go
// anchors on the parent directory so the Go toolchain works without Node. That
// case must explain itself rather than serve a blank page.
func TestConsoleHandler_ExplainsAMissingBundle(t *testing.T) {
	h := NewConsoleHandler(fstest.MapFS{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "make console") {
		t.Errorf("expected the response to name the command that fixes it, got %q", body)
	}
}
