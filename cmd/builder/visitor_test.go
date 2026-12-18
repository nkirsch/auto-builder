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
	h := withVisitor(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	do := func(method, target, accept, cookie string) *http.Response {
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
		h.ServeHTTP(w, r)
		return w.Result()
	}
	const page = "text/html,application/xhtml+xml"

	// A page request issues the ID for the whole domain and logs it.
	res := do("GET", "https://app.nick.org/some/page", page, "")
	c := res.Cookies()
	if len(c) != 1 || c[0].Name != visitorCookie || len(c[0].Value) != 12 || !validVisitorID(c[0].Value) ||
		c[0].Domain != "nick.org" || !c[0].HttpOnly || !c[0].Secure || c[0].MaxAge <= 0 {
		t.Fatalf("issued cookies %v", c)
	}
	for _, want := range []string{`"message":"visitor"`, `"v":"` + c[0].Value + `"`, `"new":true`, `"ip":"203.0.113.5"`, `"ua":"Mozilla/5.0 (test)"`, `"host":"app.nick.org"`} {
		if !strings.Contains(lines.String(), want) {
			t.Errorf("line %q lacks %s", lines.String(), want)
		}
	}

	// A returning browser keeps its ID.
	lines.Reset()
	if res := do("GET", "https://app.nick.org/", page, visitorCookie+"=0123456789ab"); len(res.Cookies()) != 0 {
		t.Errorf("returning browser got %v", res.Cookies())
	}
	if !strings.Contains(lines.String(), `"v":"0123456789ab"`) || !strings.Contains(lines.String(), `"new":false`) {
		t.Errorf("returning line %q", lines.String())
	}

	// Left alone: non-page requests, /health, other hosts, notrack browsers.
	lines.Reset()
	for _, q := range [][4]string{
		{"GET", "https://app.nick.org/api/x", "application/json", ""},
		{"GET", "https://app.nick.org/style.css", "text/css,*/*;q=0.1", ""},
		{"GET", "https://app.nick.org/", "", ""},
		{"POST", "https://app.nick.org/", page, ""},
		{"GET", "https://app.nick.org/health", page, ""},
		{"GET", "https://app-xyz.a.run.app/", page, ""},
		{"GET", "http://localhost:8080/", page, ""},
		{"GET", "https://app.nick.org/", page, "notrack=1"},
	} {
		if res := do(q[0], q[1], q[2], q[3]); len(res.Cookies()) != 0 {
			t.Errorf("%s %s (%s) set %v", q[0], q[1], q[3], res.Cookies())
		}
	}
	if lines.Len() != 0 {
		t.Errorf("lines for untracked requests: %q", lines.String())
	}

	// A fuzzed ID is replaced.
	if c := do("GET", "https://app.nick.org/", page, visitorCookie+"=<script>").Cookies(); len(c) != 1 || !validVisitorID(c[0].Value) {
		t.Errorf("fuzzed ID kept: %v", c)
	}
}
