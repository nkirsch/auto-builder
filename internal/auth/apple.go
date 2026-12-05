package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/nkirsch/auto-builder/internal/db"
)

// Sign in with Apple: like Google, an identity is the verified address. The
// callback is a cross-site form POST, the client secret a short-lived ES256
// JWT signed with the .p8 key, and the name arrives only on the first sign-in.

const appleIssuer = "https://appleid.apple.com"

var apple = oauth2.Endpoint{
	AuthURL:   appleIssuer + "/auth/authorize",
	TokenURL:  appleIssuer + "/auth/token",
	AuthStyle: oauth2.AuthStyleInParams,
}

// AppleShareHint goes under the Apple button.
const AppleShareHint = "With Apple, choose Share My Email so it matches your invite."

// AppleRelayHelp is what someone who hid their email is told.
const AppleRelayHelp = "Sign in with Apple hid your email, so it can't be matched to your invite. " +
	"In your Apple Account settings, under Sign in with Apple, stop using it for this site; " +
	"then sign in with Apple again and choose Share My Email."

// parseAppleKey reads the .p8 key (PKCS#8 PEM, P-256).
func parseAppleKey(p8 string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(p8)))
	if block == nil {
		return nil, errors.New("APPLE_PRIVATE_KEY: no PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("APPLE_PRIVATE_KEY: %w", err)
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("APPLE_PRIVATE_KEY: not an EC key")
	}
	return ec, nil
}

// appleSecret is the client secret Apple's token endpoint wants: an ES256 JWT
// from the team, made fresh for each exchange so nothing needs rotating.
func (a *Auth) appleSecret(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": a.cfg.AppleKeyID})
	claims, _ := json.Marshal(map[string]any{
		"iss": a.cfg.AppleTeamID, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		"aud": appleIssuer, "sub": a.apple.ClientID,
	})
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, a.appleKey, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + enc.EncodeToString(sig), nil
}

// Apple reports whether Sign in with Apple is offered.
func (a *Auth) Apple() bool { return a.apple.ClientID != "" && a.appleKey != nil }

func (a *Auth) handleApple(w http.ResponseWriter, r *http.Request) {
	if !a.Apple() && !a.dev {
		http.Error(w, "Apple sign-in is not configured (APPLE_CLIENT_ID)", http.StatusServiceUnavailable)
		return
	}
	a.start(w, r, a.apple, oauth2.SetAuthURLParam("response_mode", "form_post"))
}

// boolish is a claim Apple sends as either true or "true".
type boolish bool

func (b *boolish) UnmarshalJSON(p []byte) error {
	*b = boolish(string(p) == "true" || string(p) == `"true"`)
	return nil
}

type appleClaims struct {
	Iss           string  `json:"iss"`
	Aud           string  `json:"aud"`
	Exp           int64   `json:"exp"`
	Email         string  `json:"email"`
	EmailVerified boolish `json:"email_verified"`
	Private       boolish `json:"is_private_email"`
}

// appleIDToken reads the ID token from Apple's token endpoint. It came
// straight from Apple over TLS, so its signature needn't be checked (OpenID
// Connect Core 3.1.3.7); its issuer, audience and expiry still are.
func (a *Auth) appleIDToken(tok *oauth2.Token) (appleClaims, error) {
	var c appleClaims
	raw, _ := tok.Extra("id_token").(string)
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return c, errors.New("apple: no id_token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return c, fmt.Errorf("apple id_token: %w", err)
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return c, fmt.Errorf("apple id_token: %w", err)
	}
	if c.Iss != appleIssuer || c.Aud != a.apple.ClientID || time.Now().Unix() > c.Exp {
		return c, errors.New("apple id_token: wrong issuer, audience or expired")
	}
	if c.Email == "" || !c.EmailVerified {
		return c, errUnverified
	}
	return c, nil
}

// appleName is the name Apple posts on someone's first sign-in only.
func appleName(user string) string {
	var u struct {
		Name struct {
			First string `json:"firstName"`
			Last  string `json:"lastName"`
		} `json:"name"`
	}
	if json.Unmarshal([]byte(user), &u) != nil {
		return ""
	}
	return strings.TrimSpace(u.Name.First + " " + u.Name.Last)
}

func (a *Auth) handleAppleCallback(w http.ResponseWriter, r *http.Request) {
	next, ok := a.checkState(w, r, "apple")
	if !ok {
		return
	}
	if e := r.FormValue("error"); e != "" {
		// user_cancelled_authorize: back to where they started.
		http.Redirect(w, r, "/auth/login?next="+safeNext(next), http.StatusSeeOther)
		return
	}
	secret, err := a.appleSecret(time.Now())
	if err != nil {
		slog.Error("apple client secret", "err", err)
		http.Error(w, "Apple sign-in failed", http.StatusInternalServerError)
		return
	}
	oc := *a.apple
	oc.ClientSecret = secret
	tok, err := oc.Exchange(r.Context(), r.FormValue("code"))
	if err != nil {
		slog.Warn("apple exchange", "err", err)
		a.record(r, "apple", "", db.SignInExchange, next)
		http.Error(w, "Apple sign-in failed", http.StatusBadGateway)
		return
	}
	c, err := a.appleIDToken(tok)
	email := strings.ToLower(c.Email)
	if err != nil {
		slog.Warn("apple id token", "err", err)
		result := db.SignInProfile
		if errors.Is(err, errUnverified) {
			result = db.SignInUnverified
		}
		a.record(r, "apple", email, result, next)
		http.Error(w, "Apple sign-in failed", http.StatusBadGateway)
		return
	}
	if bool(c.Private) || strings.HasSuffix(email, "@privaterelay.appleid.com") {
		a.record(r, "apple", email, db.SignInHiddenEmail, next)
		http.Error(w, AppleRelayHelp, http.StatusForbidden)
		return
	}
	a.emailSignIn(w, r, "apple", email, appleName(r.FormValue("user")), "", next)
}

// keepProfile fills a missing name or avatar from what identity already has,
// since Apple sends no picture and its name only once.
func (a *Auth) keepProfile(ctx context.Context, identity, name, avatar string) (string, string) {
	if a.cfg.Users == nil || (name != "" && avatar != "") {
		return name, avatar
	}
	n, av, err := a.cfg.Users.User(ctx, identity)
	if err != nil {
		return name, avatar
	}
	if name == "" {
		name = n
	}
	if avatar == "" {
		avatar = av
	}
	return name, avatar
}
