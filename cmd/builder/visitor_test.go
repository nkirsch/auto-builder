package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestWithVisitor(t *testing.T) {
	var lines strings.Builder
	visitLog = &lines
	defer func() { visitLog = os.Stdout }()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	do := func(mode, method, target, accept, cookie string) *http.Response {
		r := httptest.NewRequest(method, target, nil)
		r.Header.Set("X-Forwarded-For", "203.0.113.5, 10.0.0.1")
		r.Header.Set("User-Agent", "Mozilla/5.0 (test)")
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		if cookie != "" {
			r.Header.Set("Cookie", cookie)
		}
		w := httptest.NewRecorder()
		withVisitor(mode, ok).ServeHTTP(w, r)
		return w.Result()
	}
	const page = "text/html,application/xhtml+xml"

	// Domain mode issues the ID for the whole site domain and logs it.
	res := do(visitorDomain, "GET", "https://app.example.org/some/page", page, "")
	c := res.Cookies()
	if len(c) != 1 || c[0].Name != "example_v" || len(c[0].Value) != 12 || !validVisitorID(c[0].Value) ||
		c[0].Domain != "example.org" || !c[0].HttpOnly || !c[0].Secure || c[0].SameSite != http.SameSiteLaxMode || c[0].MaxAge != 400*24*3600 {
		t.Fatalf("issued cookies %v", c)
	}
	for _, want := range []string{`"severity":"INFO"`, `"message":"visitor"`, `"v":"` + c[0].Value + `"`, `"new":true`, `"ip":"203.0.113.5"`, `"ua":"Mozilla/5.0 (test)"`, `"host":"app.example.org"`, `"path":"/some/page"`} {
		if !strings.Contains(lines.String(), want) {
			t.Errorf("line %q lacks %s", lines.String(), want)
		}
	}

	// Host mode: the same name, no Domain attribute.
	lines.Reset()
	c = do(visitorHost, "GET", "https://app.example.org/", page, "").Cookies()
	if len(c) != 1 || c[0].Name != "example_v" || c[0].Domain != "" || !validVisitorID(c[0].Value) {
		t.Fatalf("host mode cookies %v", c)
	}
	if h := do(visitorHost, "GET", "https://example.org/", page, "").Header.Get("Set-Cookie"); !strings.HasPrefix(h, "example_v=") || strings.Contains(strings.ToLower(h), "domain") {
		t.Errorf("host mode Set-Cookie %q", h)
	}
	if !strings.Contains(lines.String(), `"new":true`) {
		t.Errorf("host mode line %q", lines.String())
	}

	// A returning browser keeps its ID.
	lines.Reset()
	if res := do(visitorDomain, "GET", "https://app.example.org/", page, "example_v=0123456789ab"); len(res.Cookies()) != 0 {
		t.Errorf("returning browser got %v", res.Cookies())
	}
	if !strings.Contains(lines.String(), `"v":"0123456789ab"`) || !strings.Contains(lines.String(), `"new":false`) {
		t.Errorf("returning line %q", lines.String())
	}

	// Left alone: non-page requests, /health, hosts with no site domain,
	// notrack browsers, and every request when the setting is off.
	lines.Reset()
	for _, q := range [][5]string{
		{visitorDomain, "GET", "https://app.example.org/api/x", "application/json", ""},
		{visitorDomain, "GET", "https://app.example.org/style.css", "text/css,*/*;q=0.1", ""},
		{visitorDomain, "GET", "https://app.example.org/", "", ""},
		{visitorDomain, "POST", "https://app.example.org/", page, ""},
		{visitorDomain, "GET", "https://app.example.org/health", page, ""},
		{visitorDomain, "GET", "http://localhost:8080/", page, ""},
		{visitorDomain, "GET", "http://192.0.2.7:8080/", page, ""},
		{visitorHost, "GET", "http://[2001:db8::1]:8080/", page, ""},
		{visitorDomain, "GET", "https://app.example.org/", page, "notrack=1"},
		{visitorHost, "GET", "https://app.example.org/", page, "notrack=1"},
		{visitorOff, "GET", "https://app.example.org/", page, ""},
		{"", "GET", "https://app.example.org/", page, ""},
		{"on", "GET", "https://app.example.org/", page, ""},
	} {
		if res := do(q[0], q[1], q[2], q[3], q[4]); len(res.Cookies()) != 0 {
			t.Errorf("%s: %s %s (%s) set %v", q[0], q[1], q[2], q[4], res.Cookies())
		}
	}
	if lines.Len() != 0 {
		t.Errorf("lines for untracked requests: %q", lines.String())
	}

	// A fuzzed ID is replaced.
	if c := do(visitorDomain, "GET", "https://app.example.org/", page, "example_v=<script>").Cookies(); len(c) != 1 || !validVisitorID(c[0].Value) {
		t.Errorf("fuzzed ID kept: %v", c)
	}
}

func TestVisitorSite(t *testing.T) {
	for _, q := range [][4]string{
		// Host header, host, cookie name, domain
		{"example.org", "example.org", "example_v", "example.org"},
		{"Iterate.Example.ORG:8443", "iterate.example.org", "example_v", "example.org"},
		{"a.b.my-site.example", "a.b.my-site.example", "my_site_v", "my-site.example"},
		{"example.org.", "example.org", "example_v", "example.org"},
		{"localhost", "localhost", "", ""},
		{"192.0.2.7", "192.0.2.7", "", ""},
		{"192.0.2.7:8080", "192.0.2.7", "", ""},
		{"[2001:db8::1]:8080", "2001:db8::1", "", ""},
		{"[2001:db8::1]", "[2001:db8::1]", "", ""},
		{"ex_ample.org", "ex_ample.org", "", ""},
		{"app..org", "app..org", "", ""},
		{"", "", "", ""},
	} {
		if host, name, domain := visitorSite(q[0]); host != q[1] || name != q[2] || domain != q[3] {
			t.Errorf("visitorSite(%q) = %q %q %q, want %q %q %q", q[0], host, name, domain, q[1], q[2], q[3])
		}
	}
}
