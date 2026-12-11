package oidc

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type issuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	is := &issuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"jwks_uri": is.srv.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	is.srv = httptest.NewServer(mux)
	t.Cleanup(is.srv.Close)
	return is
}

func (is *issuer) token(t *testing.T, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	p, _ := json.Marshal(claims)
	signing := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	d := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, is.key, crypto.SHA256, d[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (is *issuer) claims() map[string]any {
	now := time.Now()
	return map[string]any{
		"iss": is.srv.URL, "aud": "app-versions-controller",
		"exp": now.Add(5 * time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "iat": now.Unix(),
		"repository": "nifty-bytes/authy", "repository_owner": "nifty-bytes",
		"ref": "refs/heads/main", "sha": "abc",
	}
}

func TestVerify(t *testing.T) {
	is := newIssuer(t)
	v := &Verifier{Issuer: is.srv.URL, Audience: "app-versions-controller", AllowedOwners: []string{"Nifty-Bytes"}, AllowedRefs: []string{"refs/heads/main"}}
	ctx := context.Background()

	tok := is.token(t, is.claims())
	if !v.IsIssuer(tok) {
		t.Fatal("IsIssuer = false")
	}
	c, err := v.Verify(ctx, tok)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if c.Repository != "nifty-bytes/authy" {
		t.Fatalf("repository = %q", c.Repository)
	}

	cases := []struct {
		name string
		mut  func(map[string]any)
		want error
	}{
		{"expired", func(m map[string]any) { m["exp"] = time.Now().Add(-time.Hour).Unix() }, ErrInvalidToken},
		{"audience", func(m map[string]any) { m["aud"] = []string{"other"} }, ErrInvalidToken},
		{"issuer", func(m map[string]any) { m["iss"] = "https://evil" }, ErrInvalidToken},
		{"owner", func(m map[string]any) { m["repository_owner"] = "someone" }, ErrForbidden},
		{"ref", func(m map[string]any) { m["ref"] = "refs/heads/feature" }, ErrForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := is.claims()
			tc.mut(m)
			if _, err := v.Verify(ctx, is.token(t, m)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	t.Run("tampered", func(t *testing.T) {
		tok := is.token(t, is.claims())
		other := is.token(t, map[string]any{"iss": is.srv.URL})
		forged := tok[:len(tok)-10] + other[len(other)-10:]
		if _, err := v.Verify(ctx, forged); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("err = %v", err)
		}
	})
}
