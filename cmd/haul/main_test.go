package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A path missing from rootHandler is answered by the web UI with its
// index page and a 200, which a scraper or health check would accept.
func TestRootHandler_SendsAPIPathsToTheRouter(t *testing.T) {
	name := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) })
	}
	h := rootHandler(name("router"), name("ui"))
	for path, want := range map[string]string{
		"/metrics":      "router",
		"/health":       "router",
		"/api/v1/stats": "router",
		"/":             "ui",
		"/torrents/abc": "ui",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Body.String(); got != want {
			t.Errorf("GET %s went to %s, want %s", path, got, want)
		}
	}
}
