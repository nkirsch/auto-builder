package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// refusedPlainly checks what someone turned away is told: that they're not
// authorized, and nothing about who they are, the board, or what to do.
func refusedPlainly(t *testing.T, identity, body string) {
	t.Helper()
	if strings.TrimSpace(body) != "You're not authorized." {
		t.Errorf("%s refused with %q", identity, body)
	}
	low := strings.ToLower(body)
	for _, word := range []string{"board", "member", "admin", strings.ToLower(identity)} {
		if strings.Contains(low, word) {
			t.Errorf("%s: refusal %q says %q", identity, body, word)
		}
	}
	if !strings.Contains(low, "not authorized") {
		t.Errorf("%s: refusal %q doesn't say not authorized", identity, body)
	}
}

// A sign-in whose state cookie is gone or doesn't match fails without detail.
func TestSignInStateFailsPlainly(t *testing.T) {
	a, err := New(Config{BaseURL: "https://builder.example", SessionKey: []byte("0123456789abcdef"), ClientID: "id", ClientSecret: "secret"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, cookie := range map[string]string{"expired": "", "tampered": "other|/"} {
		r := httptest.NewRequest(http.MethodGet, "/auth/callback?state=abc&code=x", nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: stateCookie, Value: cookie})
		}
		w := httptest.NewRecorder()
		a.handleCallback(w, r)
		if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != "Sign-in failed. Try again." {
			t.Errorf("%s: %d %q", name, w.Code, w.Body)
		}
	}
}
