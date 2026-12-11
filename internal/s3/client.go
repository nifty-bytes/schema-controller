// Package s3 is a minimal S3 client (get, put, delete, list) built on net/http
// with Signature V4 and path-style addressing, as used by RustFS and MinIO.
package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrNotFound is returned when an object does not exist.
var ErrNotFound = errors.New("s3: object not found")

// Client talks to one bucket.
type Client struct {
	endpoint *url.URL
	bucket   string
	signer   Signer
	http     *http.Client
	now      func() time.Time
}

// New returns a client for bucket at endpoint (for example http://rustfs.rustfs:9000).
func New(endpoint, region, bucket, accessKey, secretKey string, transport http.RoundTripper) (*Client, error) {
	u, err := url.Parse(strings.TrimSuffix(endpoint, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("s3: invalid endpoint %q", endpoint)
	}
	return &Client{
		endpoint: u,
		bucket:   bucket,
		signer:   Signer{AccessKey: accessKey, SecretKey: secretKey, Region: region},
		http:     &http.Client{Transport: transport, Timeout: 30 * time.Second},
		now:      time.Now,
	}, nil
}

// Get returns the object's content, or ErrNotFound.
func (c *Client) Get(ctx context.Context, key string) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, key, nil, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiError("get", key, resp)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}

// Put stores body under key.
func (c *Client) Put(ctx context.Context, key string, body []byte, contentType string) error {
	resp, err := c.do(ctx, http.MethodPut, key, nil, body, contentType)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return apiError("put", key, resp)
	}
	return nil
}

// Delete removes key. Deleting a missing key is not an error.
func (c *Client) Delete(ctx context.Context, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, key, nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return apiError("delete", key, resp)
	}
	return nil
}

// List returns all keys with the given prefix.
func (c *Client) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.do(ctx, http.MethodGet, "", q, nil, "")
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			err := apiError("list", prefix, resp)
			resp.Body.Close()
			return nil, err
		}
		var out struct {
			Contents []struct {
				Key string `xml:"Key"`
			} `xml:"Contents"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&out)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("s3: decode list: %w", err)
		}
		for _, o := range out.Contents {
			keys = append(keys, o.Key)
		}
		if !out.IsTruncated || out.NextContinuationToken == "" {
			return keys, nil
		}
		token = out.NextContinuationToken
	}
}

func (c *Client) do(ctx context.Context, method, key string, q url.Values, body []byte, contentType string) (*http.Response, error) {
	u := *c.endpoint
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + c.bucket + "/" + key
	u.RawPath = ""
	u.RawQuery = canonicalQuery(q)

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	c.signer.Sign(req, hexSHA256(body), c.now())
	return c.http.Do(req)
}

func apiError(op, key string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(b, &e) == nil && e.Code != "" {
		return fmt.Errorf("s3: %s %q: %s: %s (HTTP %d)", op, key, e.Code, e.Message, resp.StatusCode)
	}
	return fmt.Errorf("s3: %s %q: HTTP %d", op, key, resp.StatusCode)
}
