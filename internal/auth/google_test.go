package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nkirsch/auto-builder/internal/db"
)

// dbAuth needs TEST_DATABASE_URL (a disposable database; members are truncated).
func dbAuth(t *testing.T) (*Auth, *db.Store) {
	t.Helper()
	u := os.Getenv("TEST_DATABASE_URL")
	if u == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `TRUNCATE members, signins CASCADE`); err != nil {
		t.Fatal(err)
	}
	st := &db.Store{Pool: pool}
	a, err := New(Config{BaseURL: "https://builder.example", SessionKey: []byte("0123456789abcdef0123"),
		ClientID: "gh", GoogleClientID: "goog", GoogleClientSecret: "x"}, st)
	if err != nil {
		t.Fatal(err)
	}
	return a, st
}

// fakeProvider serves a token endpoint and a user endpoint returning user.
func fakeProvider(t *testing.T, user any) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			json.NewEncoder(w).Encode(map[string]string{"access_token": "tok", "token_type": "Bearer"})
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(user)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// callback runs a provider callback with a matching state cookie.
// stateFor is the state cookie start would set for payload; identity is the
// session linking an account, "" for a sign-in.
func stateFor(a *Auth, identity, payload string) *http.Cookie {
	return &http.Cookie{Name: a.stateName(), Value: a.stateSig(identity, payload) + "." + payload}
}

func callback(a *Auth, h http.HandlerFunc, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path+"?state=abc&code=c", nil)
	r.AddCookie(stateFor(a, "", "abc|/items/1"))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func sessionLogin(a *Auth, w *httptest.ResponseRecorder) string {
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			login, _, _ := a.verify(c.Value, time.Now())
			return login
		}
	}
	return ""
}

func TestGoogleSignInByEmail(t *testing.T) {
	ctx := context.Background()
	a, st := dbAuth(t)
	st.UpsertMember(ctx, "juniper", "member", "test")
	if err := st.SetMemberEmail(ctx, "juniper", "Juniper@example.com"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		email    string
		verified bool
		code     int
		login    string
	}{
		{"juniper@example.com", true, http.StatusFound, "juniper"},
		{"juniper@example.com", false, http.StatusBadGateway, ""},
		{"stranger@example.com", true, http.StatusForbidden, ""},
	} {
		srv := fakeProvider(t, map[string]any{"email": c.email, "email_verified": c.verified,
			"name": "Juniper", "picture": "https://lh3.googleusercontent.com/a/x=s96-c"})
		a.google.Endpoint.TokenURL = srv.URL + "/token"
		a.userinfo = srv.URL + "/userinfo"
		w := callback(a, a.handleGoogleCallback, "/auth/google/callback")
		if w.Code != c.code || sessionLogin(a, w) != c.login {
			t.Errorf("%s verified=%v: %d login %q, want %d %q", c.email, c.verified, w.Code, sessionLogin(a, w), c.code, c.login)
		}
		if c.login != "" && w.Header().Get("Location") != "/items/1" {
			t.Errorf("redirect %q", w.Header().Get("Location"))
		}
	}
	m, _ := st.Member(ctx, "juniper")
	if m.Name != "Juniper" || m.LastSeen == nil {
		t.Errorf("member not touched: %+v", m)
	}
}

// A member with an email signs in with GitHub only when marked GitHub too.
func TestGitHubSignInRefusedForEmailMember(t *testing.T) {
	ctx := context.Background()
	a, st := dbAuth(t)
	st.UpsertMember(ctx, "juniper", "member", "test")
	st.SetMemberEmail(ctx, "juniper", "juniper@example.com")
	st.UpsertMember(ctx, "octocat", "member", "test")
	// nkirsch's login is his GitHub account too, so either works.
	st.UpsertMember(ctx, "nkirsch", "admin", "test")
	st.SetMemberEmail(ctx, "nkirsch", "nick@example.com")
	st.SetMemberGitHub(ctx, "nkirsch", true)
	for login, want := range map[string]int{"juniper": http.StatusForbidden, "octocat": http.StatusFound, "nkirsch": http.StatusFound} {
		srv := fakeProvider(t, map[string]string{"login": login})
		a.oauth.Endpoint.TokenURL = srv.URL + "/token"
		a.api = srv.URL
		w := callback(a, a.handleCallback, "/auth/callback")
		if w.Code != want {
			t.Errorf("%s: %d, want %d", login, w.Code, want)
		}
		if want == http.StatusForbidden && sessionLogin(a, w) != "" {
			t.Errorf("%s: session issued", login)
		}
	}
}

func TestProvidersOffered(t *testing.T) {
	a, _ := New(Config{BaseURL: "https://builder.example", SessionKey: []byte("0123456789abcdef"), GoogleClientID: "g"}, nil)
	if a.GitHub() || !a.Google() {
		t.Fatalf("GitHub=%v Google=%v", a.GitHub(), a.Google())
	}
	w := httptest.NewRecorder()
	a.handleGoogle(w, httptest.NewRequest(http.MethodGet, "/auth/google?next=/x", nil))
	if loc := w.Header().Get("Location"); w.Code != http.StatusFound || !strings.Contains(loc, "accounts.google.com") ||
		!strings.Contains(loc, "scope=openid+email+profile") {
		t.Fatalf("%d %q", w.Code, loc)
	}
}

// With GitHub sign-in off, the GitHub app still connects a signed-in
// member's account, and only that.
func TestLinkGitHub(t *testing.T) {
	ctx := context.Background()
	a, st := dbAuth(t)
	a.cfg.GitHubLinkOnly = true
	st.UpsertMember(ctx, "juniper", "member", "test")
	st.SetMemberEmail(ctx, "juniper", "juniper@example.com")
	srv := fakeProvider(t, map[string]string{"login": "kat-gh"})
	a.oauth.Endpoint.TokenURL = srv.URL + "/token"
	a.api = srv.URL
	if a.GitHub() || !a.CanLinkGitHub() {
		t.Fatalf("GitHub=%v CanLinkGitHub=%v", a.GitHub(), a.CanLinkGitHub())
	}
	w := httptest.NewRecorder()
	a.handleGitHub(w, httptest.NewRequest(http.MethodGet, "/auth/github", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("GitHub sign-in start: %d", w.Code)
	}
	if w := callback(a, a.handleCallback, "/auth/callback"); w.Code != http.StatusForbidden || sessionLogin(a, w) != "" {
		t.Errorf("GitHub sign-in callback: %d", w.Code)
	}

	// Starting a link needs a session and marks the state.
	w = httptest.NewRecorder()
	a.handleLink(w, httptest.NewRequest(http.MethodGet, "/auth/github/link?next=/items/1", nil))
	if loc := w.Header().Get("Location"); loc != "/auth/login" {
		t.Errorf("signed-out link went to %q", loc)
	}
	r := httptest.NewRequest(http.MethodGet, "/auth/github/link?next=/items/1", nil)
	r.AddCookie(a.SessionCookie("juniper"))
	w = httptest.NewRecorder()
	a.handleLink(w, r)
	var state string
	for _, c := range w.Result().Cookies() {
		if c.Name == a.stateName() {
			state = c.Value
		}
	}
	if _, next, _ := strings.Cut(state, "|"); w.Code != http.StatusFound || next != "link|/items/1" {
		t.Fatalf("link start: %d state %q", w.Code, state)
	}

	r = httptest.NewRequest(http.MethodGet, "/auth/callback?state=abc&code=c", nil)
	// A link started by another session, or planted unsigned, is refused.
	for _, c := range []*http.Cookie{stateFor(a, "mallory", "abc|link|/items/1"), stateFor(a, "", "abc|link|/items/1"),
		{Name: a.stateName(), Value: "abc|link|/items/1"}} {
		r = httptest.NewRequest(http.MethodGet, "/auth/callback?state=abc&code=c", nil)
		r.AddCookie(c)
		r.AddCookie(a.SessionCookie("juniper"))
		w = httptest.NewRecorder()
		a.handleCallback(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("forged link state %q: %d", c.Value, w.Code)
		}
	}

	r = httptest.NewRequest(http.MethodGet, "/auth/callback?state=abc&code=c", nil)
	r.AddCookie(stateFor(a, "juniper", "abc|link|/items/1"))
	r.AddCookie(a.SessionCookie("juniper"))
	w = httptest.NewRecorder()
	a.handleCallback(w, r)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/items/1" || sessionLogin(a, w) != "" {
		t.Fatalf("link callback: %d %q", w.Code, w.Header().Get("Location"))
	}
	if m, _ := st.Member(ctx, "juniper"); m.GitHubLogin != "kat-gh" {
		t.Fatalf("not linked: %+v", m)
	}

	r = httptest.NewRequest(http.MethodPost, "/auth/github/unlink", strings.NewReader("next=/admin"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(a.SessionCookie("juniper"))
	w = httptest.NewRecorder()
	a.handleUnlink(w, r)
	if m, _ := st.Member(ctx, "juniper"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin" || m.GitHubLogin != "" {
		t.Fatalf("unlink: %d %+v", w.Code, m)
	}
}
