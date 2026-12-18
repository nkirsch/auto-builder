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

// VISITOR_COOKIE's values: off (the default) issues nothing, domain shares
// the ID with the site domain's other sites, host keeps it to the one host.
const (
	visitorOff    = "off"
	visitorDomain = "domain"
	visitorHost   = "host"
)

// visitLog receives the "visitor" lines, which tie one browser's requests
// together across networks and sites; on Cloud Run a JSON stdout line is a
// structured log entry.
var visitLog io.Writer = os.Stdout

// withVisitor wraps h: in domain or host mode a browser's page request gets
// a visitor ID if it has none, and logs it with its IP and user agent. Any
// other mode returns h as it is.
func withVisitor(mode string, h http.Handler) http.Handler {
	if mode != visitorDomain && mode != visitorHost {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visitor(w, r, mode)
		h.ServeHTTP(w, r)
	})
}

// visitor handles one request for withVisitor. It leaves alone anything but
// a GET that accepts HTML (assets, APIs, health checks, scripts), hosts with
// no site domain, and browsers with a notrack cookie.
func visitor(w http.ResponseWriter, r *http.Request, mode string) {
	if r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Accept"), "text/html") || r.URL.Path == "/health" {
		return
	}
	host, name, domain := visitorSite(r.Host)
	if name == "" {
		return
	}
	if c, err := r.Cookie("notrack"); err == nil && c.Value == "1" {
		return
	}
	id, fresh := "", false
	if c, err := r.Cookie(name); err == nil && validVisitorID(c.Value) {
		id = c.Value
	} else {
		b := make([]byte, 6)
		rand.Read(b)
		id, fresh = hex.EncodeToString(b), true
		c := &http.Cookie{
			Name: name, Value: id, Path: "/", MaxAge: 400 * 24 * 3600,
			HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
		}
		if mode == visitorDomain {
			c.Domain = domain
		}
		http.SetCookie(w, c)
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

// visitorSite derives the cookie from a request's Host: host is it lowercased
// without its port, domain its last two labels and name the domain's first
// label plus "_v" ("-" becomes "_"). name is "" for an IP address, a host of
// one label, or a first label outside [a-z0-9-]. Two labels are wrong under
// a suffix like co.uk: such a hub uses host mode.
func visitorSite(hostport string) (host, name, domain string) {
	host = strings.ToLower(hostport)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		return host, "", ""
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return host, "", ""
	}
	first, last := labels[len(labels)-2], labels[len(labels)-1]
	if first == "" || last == "" {
		return host, "", ""
	}
	for _, c := range first {
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-') {
			return host, "", ""
		}
	}
	return host, strings.ReplaceAll(first, "-", "_") + "_v", first + "." + last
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
