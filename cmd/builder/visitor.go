package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
)

// visitorCookie is the browser ID every nick.org site shares (Domain=nick.org):
// 12 lowercase hex, issued by whichever site the browser reaches first.
const visitorCookie = "nick_v"

// visitLog receives the "visitor" lines whois.nick.org reads to tie one
// browser's rows together across networks and sites; on Cloud Run a JSON
// stdout line is a structured log entry.
var visitLog io.Writer = os.Stdout

// withVisitor wraps h: a browser's page request on a nick.org host gets the
// shared ID if it has none, and logs it with its IP and user agent.
func withVisitor(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visitor(w, r)
		h.ServeHTTP(w, r)
	})
}

// visitor handles one request for withVisitor. It leaves alone anything but
// a GET that accepts HTML (assets, APIs, health checks, scripts), hosts
// outside nick.org, and browsers with www's notrack cookie.
func visitor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Accept"), "text/html") || r.URL.Path == "/health" {
		return
	}
	host, _, _ := strings.Cut(r.Host, ":")
	host = strings.ToLower(host)
	if host != "nick.org" && !strings.HasSuffix(host, ".nick.org") {
		return
	}
	if c, err := r.Cookie("notrack"); err == nil && c.Value == "1" {
		return
	}
	id, fresh := "", false
	if c, err := r.Cookie(visitorCookie); err == nil && validVisitorID(c.Value) {
		id = c.Value
	} else {
		b := make([]byte, 6)
		rand.Read(b)
		id, fresh = hex.EncodeToString(b), true
		http.SetCookie(w, &http.Cookie{
			Name: visitorCookie, Value: id, Path: "/", Domain: "nick.org", MaxAge: 400 * 24 * 3600,
			HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
		})
	}
	ua := r.UserAgent()
	if len(ua) > 300 {
		ua = ua[:300]
	}
	json.NewEncoder(visitLog).Encode(map[string]any{
		"severity": "INFO", "message": "visitor", "v": id, "new": fresh,
		"ip": visitorIP(r), "ua": ua, "host": host, "path": r.URL.Path,
	})
}

// validVisitorID accepts IDs the sites issue: 8-32 lowercase hex.
func validVisitorID(s string) bool {
	if len(s) < 8 || len(s) > 32 {
		return false
	}
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// visitorIP is the address Cloud Run's front end saw: the first of
// X-Forwarded-For, or the connection's peer.
func visitorIP(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		ip, _, _ := strings.Cut(f, ",")
		return strings.TrimSpace(ip)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
