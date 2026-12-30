package sso_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/sso"
	"github.com/coreos/go-oidc/v3/oidc"
)

const logoutEvent = "http://schemas.openid.net/event/backchannel-logout"

func TestVerifyLogoutToken(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var issuer string
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
				"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
				"kty": "RSA", "alg": "RS256", "kid": "fixture",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB",
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	issuer = idp.URL
	client := sso.NewKySignOnClient(config.SSOConfig{KySignOnIssuer: issuer, KySignOnClientID: "client"}, nil)
	ctx := oidc.ClientContext(context.Background(), idp.Client())

	valid := func() map[string]any {
		return map[string]any{
			"iss": issuer, "aud": "client", "sub": "subject", "sid": "sid-1", "jti": "jti-1",
			"iat": time.Now().Unix(), "exp": time.Now().Add(2 * time.Minute).Unix(),
			"events": map[string]any{logoutEvent: map[string]any{}},
		}
	}
	logoutHeader := map[string]string{"alg": "RS256", "kid": "fixture", "typ": "logout+jwt"}

	got, err := client.VerifyLogoutToken(ctx, signJWT(t, key, logoutHeader, valid()))
	if err != nil || got.SessionID != "sid-1" || got.Subject != "subject" || got.IssuedAt.IsZero() {
		t.Fatalf("valid token: claims=%+v error=%v", got, err)
	}
	subOnly := valid()
	delete(subOnly, "sid")
	if got, err := client.VerifyLogoutToken(ctx, signJWT(t, key, map[string]string{"alg": "RS256", "kid": "fixture"}, subOnly)); err != nil || got.SessionID != "" || got.Subject != "subject" {
		t.Fatalf("untyped subject-wide token: claims=%+v error=%v", got, err)
	}

	// ky_reason: a known value is read, and anything else is no reason, never a refusal.
	for raw, want := range map[any]string{"org_not_active": sso.ReasonOrgNotActive, "sign_in_again": sso.ReasonSignInAgain, "access_revoked": sso.ReasonAccessRevoked, "access_ended": "", "ORG_NOT_ACTIVE": "", "": "", 7: "", true: "", nil: ""} {
		c := valid()
		c["ky_reason"] = raw
		if got, err := client.VerifyLogoutToken(ctx, signJWT(t, key, logoutHeader, c)); err != nil || got.Reason != want || got.SessionID != "sid-1" {
			t.Fatalf("ky_reason %v: claims=%+v error=%v, want %q", raw, got, err, want)
		}
	}

	// ky_restored: only true counts, and anything else is no, never a refusal.
	for _, tc := range []struct {
		restored, reason any
		want             bool
	}{
		{true, nil, true}, {true, "sign_in_again", true}, {true, "something_new", true}, {true, "access_revoked", false},
		{false, nil, false}, {nil, nil, false}, {"true", nil, false}, {1, nil, false}, {[]bool{true}, nil, false}, {map[string]any{"at": 1}, nil, false},
	} {
		c := valid()
		c["ky_restored"], c["ky_reason"] = tc.restored, tc.reason
		if got, err := client.VerifyLogoutToken(ctx, signJWT(t, key, logoutHeader, c)); err != nil || got.Restored != tc.want || got.SessionID != "sid-1" {
			t.Fatalf("ky_restored %v, ky_reason %v: claims=%+v error=%v, want %v", tc.restored, tc.reason, got, err, tc.want)
		}
	}
	if got, err := client.VerifyLogoutToken(ctx, signJWT(t, key, logoutHeader, valid())); err != nil || got.Restored {
		t.Fatalf("no ky_restored: claims=%+v error=%v", got, err)
	}

	cases := map[string]func(h map[string]string, c map[string]any) *rsa.PrivateKey{
		"foreign key":    func(h map[string]string, c map[string]any) *rsa.PrivateKey { return other },
		"wrong audience": func(h map[string]string, c map[string]any) *rsa.PrivateKey { c["aud"] = "other"; return key },
		"wrong issuer": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["iss"] = "https://evil.example"
			return key
		},
		"expired": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["exp"] = time.Now().Add(-time.Minute).Unix()
			return key
		},
		"no exp":           func(h map[string]string, c map[string]any) *rsa.PrivateKey { delete(c, "exp"); return key },
		"no iat":           func(h map[string]string, c map[string]any) *rsa.PrivateKey { delete(c, "iat"); return key },
		"nonce (ID token)": func(h map[string]string, c map[string]any) *rsa.PrivateKey { c["nonce"] = "n"; return key },
		"no events":        func(h map[string]string, c map[string]any) *rsa.PrivateKey { delete(c, "events"); return key },
		"other event": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["events"] = map[string]any{"x": map[string]any{}}
			return key
		},
		"event not object": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["events"] = map[string]any{logoutEvent: "x"}
			return key
		},
		"event null": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["events"] = map[string]any{logoutEvent: nil}
			return key
		},
		"no jti": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			delete(c, "jti")
			return key
		},
		"no sid or sub": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			delete(c, "sid")
			delete(c, "sub")
			return key
		},
		"JWT typ":   func(h map[string]string, c map[string]any) *rsa.PrivateKey { h["typ"] = "JWT"; return key },
		"alg none":  func(h map[string]string, c map[string]any) *rsa.PrivateKey { h["alg"] = "none"; return key },
		"garbage":   nil,
		"empty":     nil,
		"ID token":  nil,
		"two parts": nil,
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var raw string
			switch name {
			case "garbage":
				raw = "not.a.jwt"
			case "empty":
				raw = ""
			case "two parts":
				raw = "a.b"
			case "ID token":
				raw = signJWT(t, key, map[string]string{"alg": "RS256", "kid": "fixture"}, map[string]any{
					"iss": issuer, "aud": "client", "sub": "subject", "sid": "sid-1", "nonce": "nonce",
					"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
				})
			default:
				h := map[string]string{"alg": "RS256", "kid": "fixture", "typ": "logout+jwt"}
				c := valid()
				raw = signJWT(t, mutate(h, c), h, c)
			}
			if got, err := client.VerifyLogoutToken(ctx, raw); !errors.Is(err, sso.ErrInvalidLogoutToken) || got != nil {
				t.Fatalf("accepted: claims=%+v error=%v", got, err)
			}
		})
	}
}

func signJWT(t *testing.T, key *rsa.PrivateKey, header map[string]string, claims map[string]any) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	c, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// Logout tokens share the ID-token verifier, so a weak signing key cannot end sessions.
func TestVerifyLogoutTokenRSAKeyFloor(t *testing.T) {
	t.Parallel()
	for _, bits := range []int{2047, 2048} {
		key, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		var issuer string
		idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
					"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
					"id_token_signing_alg_values_supported": []string{"RS256"},
				})
			case "/keys":
				_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
					"kty": "RSA", "alg": "RS256", "kid": "fixture",
					"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB",
				}}})
			default:
				http.NotFound(w, r)
			}
		}))
		issuer = idp.URL
		client := sso.NewKySignOnClient(config.SSOConfig{KySignOnIssuer: issuer, KySignOnClientID: "client"}, nil)
		ctx := oidc.ClientContext(context.Background(), idp.Client())
		token := signJWT(t, key, map[string]string{"alg": "RS256", "kid": "fixture", "typ": "logout+jwt"}, map[string]any{
			"iss": issuer, "aud": "client", "sub": "subject", "sid": "sid-1", "jti": "jti-1",
			"iat": time.Now().Unix(), "exp": time.Now().Add(2 * time.Minute).Unix(),
			"events": map[string]any{logoutEvent: map[string]any{}},
		})
		got, err := client.VerifyLogoutToken(ctx, token)
		idp.Close()
		if bits < 2048 && (err == nil || got != nil) {
			t.Fatalf("accepted RSA-%d logout token: %+v", bits, got)
		}
		if bits >= 2048 && (err != nil || got.SessionID != "sid-1") {
			t.Fatalf("RSA-%d logout token: claims=%+v err=%v", bits, got, err)
		}
	}
}
