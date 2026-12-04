package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func testAppleKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func unsignedJWT(claims map[string]any) string {
	enc := base64.RawURLEncoding
	b, _ := json.Marshal(claims)
	return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString(b) + ".sig"
}

// fakeApple serves Apple's token endpoint, checking the client secret, and
// returns an ID token with claims.
func fakeApple(t *testing.T, key *ecdsa.PrivateKey, claims map[string]any) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		parts := strings.Split(r.PostForm.Get("client_secret"), ".")
		if r.PostForm.Get("client_id") != "org.example.hub" || len(parts) != 3 {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if len(sig) != 64 || !ecdsa.Verify(&key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		var c map[string]any
		p, _ := base64.RawURLEncoding.DecodeString(parts[1])
		json.Unmarshal(p, &c)
		if c["iss"] != "TEAM" || c["sub"] != "org.example.hub" || c["aud"] != appleIssuer {
			http.Error(w, "bad claims", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"access_token": "tok", "token_type": "Bearer", "id_token": unsignedJWT(claims)})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func appleAuth(t *testing.T, claims map[string]any) (*Auth, fakeUsers) {
	t.Helper()
	key, p8 := testAppleKey(t)
	users := fakeUsers{"kat@example.com": "Kat Old"}
	a, err := New(Config{BaseURL: "https://hub.example", SessionKey: []byte("0123456789abcdef"),
		AppleClientID: "org.example.hub", AppleTeamID: "TEAM", AppleKeyID: "KID", AppleKey: p8,
		Multi: true, Users: users}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.apple.Endpoint.TokenURL = fakeApple(t, key, claims).URL + "/token"
	return a, users
}

func applePost(a *Auth, form url.Values) *httptest.ResponseRecorder {
	form.Set("state", "abc")
	form.Set("code", "c")
	r := httptest.NewRequest(http.MethodPost, "/auth/apple/callback", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: stateCookie, Value: "abc|/items/1"})
	w := httptest.NewRecorder()
	a.handleAppleCallback(w, r)
	return w
}

func TestAppleSignIn(t *testing.T) {
	exp := time.Now().Add(time.Minute).Unix()
	claims := map[string]any{"iss": appleIssuer, "aud": "org.example.hub", "exp": exp,
		"email": "Kat@Example.com", "email_verified": "true"}
	a, users := appleAuth(t, claims)

	// First sign-in posts the name.
	w := applePost(a, url.Values{"user": {`{"name":{"firstName":"Kat","lastName":"Lee"}}`}})
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/items/1" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var id string
	for _, c := range w.Result().Cookies() {
		if c.Name == hostCookie {
			id, _, _ = a.verify(c.Value, time.Now())
		}
	}
	if id != "kat@example.com" || users[id] != "Kat Lee" {
		t.Fatalf("identity %q users %v", id, users)
	}
	// Later sign-ins have no name and keep the one on file.
	if w := applePost(a, url.Values{}); w.Code != http.StatusFound || users["kat@example.com"] != "Kat Lee" {
		t.Fatalf("%d users %v", w.Code, users)
	}
}

func TestAppleRefusals(t *testing.T) {
	exp := time.Now().Add(time.Minute).Unix()
	for name, c := range map[string]map[string]any{
		"relay":      {"iss": appleIssuer, "aud": "org.example.hub", "exp": exp, "email": "x1@privaterelay.appleid.com", "email_verified": true, "is_private_email": "true"},
		"unverified": {"iss": appleIssuer, "aud": "org.example.hub", "exp": exp, "email": "kat@example.com", "email_verified": "false"},
		"audience":   {"iss": appleIssuer, "aud": "someone.else", "exp": exp, "email": "kat@example.com", "email_verified": true},
		"expired":    {"iss": appleIssuer, "aud": "org.example.hub", "exp": exp - 120, "email": "kat@example.com", "email_verified": true},
	} {
		a, _ := appleAuth(t, c)
		w := applePost(a, url.Values{})
		if w.Code == http.StatusFound {
			t.Errorf("%s: signed in", name)
		}
		if name == "relay" && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Share My Email")) {
			t.Errorf("relay: %d %s", w.Code, w.Body)
		}
	}
}

// The state cookie must survive Apple's cross-site POST back.
func TestAppleStart(t *testing.T) {
	a, _ := appleAuth(t, nil)
	w := httptest.NewRecorder()
	a.handleApple(w, httptest.NewRequest(http.MethodGet, "/auth/apple?next=/items/3", nil))
	c := w.Result().Cookies()[0]
	if c.Name != stateCookie || c.SameSite != http.SameSiteNoneMode || !c.Secure {
		t.Errorf("state cookie %+v", c)
	}
	loc := w.Header().Get("Location")
	if !strings.Contains(loc, "response_mode=form_post") || !strings.Contains(loc, "scope=name+email") {
		t.Errorf("redirect %q", loc)
	}
}
