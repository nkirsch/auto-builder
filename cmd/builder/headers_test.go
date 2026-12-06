package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSecurityHeaders(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	w := httptest.NewRecorder()
	hsts("https://extreme.org", noFrame(ok)).ServeHTTP(w, httptest.NewRequest("GET", "/alpha/items/1", nil))
	h := w.Header()
	if h.Get("X-Frame-Options") != "DENY" || h.Get("Content-Security-Policy") != "frame-ancestors 'none'" ||
		h.Get("Strict-Transport-Security") == "" {
		t.Errorf("headers %v", h)
	}
	// No HSTS for a local http board.
	w = httptest.NewRecorder()
	hsts("http://localhost:8080", ok).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Header().Get("Strict-Transport-Security") != "" {
		t.Errorf("HSTS over http: %v", w.Header())
	}
}
