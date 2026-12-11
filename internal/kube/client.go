// Package kube is a tiny Kubernetes API client using the pod's service account:
// it reads Secrets and reviews bearer tokens.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// ErrSecretUnavailable means the Secret is missing or the controller may not read it.
var ErrSecretUnavailable = errors.New("secret unavailable")

// Client calls the API server.
type Client struct {
	base      string
	tokenFile string
	http      *http.Client
}

// NewInCluster builds a client from the pod environment. wrap may add
// instrumentation around the TLS transport.
func NewInCluster(wrap func(http.RoundTripper) http.RoundTripper) (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("kube: not running in a cluster (KUBERNETES_SERVICE_HOST unset)")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("kube: no certificates in ca.crt")
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	var rt http.RoundTripper = t
	if wrap != nil {
		rt = wrap(rt)
	}
	return &Client{
		base:      "https://" + net.JoinHostPort(host, port),
		tokenFile: saDir + "/token",
		http:      &http.Client{Transport: rt, Timeout: 30 * time.Second},
	}, nil
}

// Secret returns a Secret's data. A missing or forbidden Secret is ErrSecretUnavailable.
func (c *Client) Secret(ctx context.Context, namespace, name string) (map[string][]byte, error) {
	path := fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", url.PathEscape(namespace), url.PathEscape(name))
	resp, err := c.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusForbidden:
		return nil, fmt.Errorf("%w: %s/%s: %v", ErrSecretUnavailable, namespace, name, apiError("get secret", resp))
	default:
		return nil, apiError("get secret", resp)
	}
	var out struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("kube: decode secret: %w", err)
	}
	return out.Data, nil
}

// ReviewToken validates a bearer token with the TokenReview API and returns
// the authenticated username, e.g. system:serviceaccount:ns:name.
func (c *Client) ReviewToken(ctx context.Context, token string) (string, bool, error) {
	body, _ := json.Marshal(map[string]any{
		"apiVersion": "authentication.k8s.io/v1",
		"kind":       "TokenReview",
		"spec":       map[string]any{"token": token},
	})
	resp, err := c.do(ctx, http.MethodPost, "/apis/authentication.k8s.io/v1/tokenreviews", "application/json", body)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", false, apiError("token review", resp)
	}
	var out struct {
		Status struct {
			Authenticated bool `json:"authenticated"`
			User          struct {
				Username string `json:"username"`
			} `json:"user"`
		} `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", false, fmt.Errorf("kube: decode token review: %w", err)
	}
	return out.Status.User.Username, out.Status.Authenticated, nil
}

func (c *Client) do(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, error) {
	token, err := os.ReadFile(c.tokenFile) // re-read: projected tokens rotate
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	return c.http.Do(req)
}

func apiError(op string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var st struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &st) == nil && st.Message != "" {
		return fmt.Errorf("kube: %s: %s (HTTP %d)", op, st.Message, resp.StatusCode)
	}
	return fmt.Errorf("kube: %s: HTTP %d", op, resp.StatusCode)
}

// FileSecrets reads Secrets from <dir>/<namespace>/<name>.json, a JSON object of
// string values, for local development without a cluster.
type FileSecrets struct{ Dir string }

// Secret implements the same lookup as Client.Secret.
func (f FileSecrets) Secret(_ context.Context, namespace, name string) (map[string][]byte, error) {
	b, err := os.ReadFile(filepath.Join(f.Dir, filepath.Base(namespace), filepath.Base(name)+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s/%s not found in %s", ErrSecretUnavailable, namespace, name, f.Dir)
	}
	if err != nil {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s/%s: %w", namespace, name, err)
	}
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = []byte(v)
	}
	return out, nil
}
