// Package oidc verifies GitHub Actions OIDC tokens (RS256 JWTs) against the
// issuer's public JWKS. No shared secret is needed.
package oidc

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// Errors returned by Verify. ErrForbidden means the token is valid but not allowed.
var (
	ErrInvalidToken = errors.New("invalid token")
	ErrForbidden    = errors.New("token not allowed")
)

// Claims are the GitHub Actions token claims the controller uses.
type Claims struct {
	Issuer          string   `json:"iss"`
	Subject         string   `json:"sub"`
	Audience        audience `json:"aud"`
	ExpiresAt       int64    `json:"exp"`
	NotBefore       int64    `json:"nbf"`
	IssuedAt        int64    `json:"iat"`
	Repository      string   `json:"repository"`
	RepositoryOwner string   `json:"repository_owner"`
	Ref             string   `json:"ref"`
	SHA             string   `json:"sha"`
	Workflow        string   `json:"workflow"`
	WorkflowRef     string   `json:"workflow_ref"`
	Actor           string   `json:"actor"`
	RunID           string   `json:"run_id"`
}

type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

// Verifier checks tokens from one issuer.
type Verifier struct {
	Issuer        string
	Audience      string
	AllowedOwners []string
	// AllowedRefs are path.Match patterns, e.g. refs/heads/main or refs/tags/*. Empty allows any ref.
	AllowedRefs []string

	HTTP *http.Client
	Now  func() time.Time

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

const (
	leeway     = time.Minute
	jwksTTL    = time.Hour
	minRefetch = time.Minute
)

// IsIssuer reports whether the token's unverified issuer is this verifier's.
// It is only used to route a token to the right verifier.
func (v *Verifier) IsIssuer(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var c struct {
		Iss string `json:"iss"`
	}
	return json.Unmarshal(payload, &c) == nil && c.Iss == v.Issuer
}

// Verify checks signature, issuer, audience, lifetime and the owner and ref policy.
func (v *Verifier) Verify(ctx context.Context, token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: malformed", ErrInvalidToken)
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("%w: header encoding", ErrInvalidToken)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hb, &header); err != nil {
		return nil, fmt.Errorf("%w: header", ErrInvalidToken)
	}
	if header.Alg != "RS256" {
		return nil, fmt.Errorf("%w: unsupported alg %q", ErrInvalidToken, header.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: signature encoding", ErrInvalidToken)
	}
	key, err := v.key(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return nil, fmt.Errorf("%w: bad signature", ErrInvalidToken)
	}

	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: payload encoding", ErrInvalidToken)
	}
	var c Claims
	if err := json.Unmarshal(pb, &c); err != nil {
		return nil, fmt.Errorf("%w: payload", ErrInvalidToken)
	}
	now := v.now()
	switch {
	case c.Issuer != v.Issuer:
		return nil, fmt.Errorf("%w: issuer %q", ErrInvalidToken, c.Issuer)
	case !slices.Contains(c.Audience, v.Audience):
		return nil, fmt.Errorf("%w: audience", ErrInvalidToken)
	case c.ExpiresAt == 0 || now.After(time.Unix(c.ExpiresAt, 0).Add(leeway)):
		return nil, fmt.Errorf("%w: expired", ErrInvalidToken)
	case c.NotBefore != 0 && now.Add(leeway).Before(time.Unix(c.NotBefore, 0)):
		return nil, fmt.Errorf("%w: not yet valid", ErrInvalidToken)
	case c.Repository == "" || c.RepositoryOwner == "":
		return nil, fmt.Errorf("%w: missing repository claims", ErrInvalidToken)
	}

	if !slices.ContainsFunc(v.AllowedOwners, func(o string) bool { return strings.EqualFold(o, c.RepositoryOwner) }) {
		return nil, fmt.Errorf("%w: owner %q", ErrForbidden, c.RepositoryOwner)
	}
	if len(v.AllowedRefs) > 0 && !slices.ContainsFunc(v.AllowedRefs, func(p string) bool {
		ok, _ := path.Match(p, c.Ref)
		return ok
	}) {
		return nil, fmt.Errorf("%w: ref %q", ErrForbidden, c.Ref)
	}
	return &c, nil
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// key returns the public key for kid, refreshing the JWKS when stale or when kid is unknown.
func (v *Verifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	age := v.now().Sub(v.fetchedAt)
	if k, ok := v.keys[kid]; ok && age < jwksTTL {
		return k, nil
	}
	if v.keys == nil || age >= minRefetch {
		if err := v.refresh(ctx); err != nil {
			if k, ok := v.keys[kid]; ok {
				return k, nil // keep serving a cached key if GitHub is briefly unreachable
			}
			return nil, err
		}
	}
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("%w: unknown key id %q", ErrInvalidToken, kid)
}

func (v *Verifier) refresh(ctx context.Context) error {
	client := v.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	var disc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := getJSON(ctx, client, strings.TrimSuffix(v.Issuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
		return err
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := getJSON(ctx, client, disc.JWKSURI, &set); err != nil {
		return err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(keys) == 0 {
		return errors.New("oidc: no RSA keys in JWKS")
	}
	v.keys, v.fetchedAt = keys, v.now()
	return nil
}

func getJSON(ctx context.Context, client *http.Client, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("oidc: fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("oidc: fetch %s: HTTP %d", url, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
