// Package owners asks app-versions-controller which repository owns an app, so
// ownership is recorded in one place.
package owners

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// Client reads GET /api/v1/apps/{app} from app-versions-controller.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// Owner returns the repository (owner/name) that registered the app, or ""
// when the app is not registered yet.
func (c *Client) Owner(ctx context.Context, app string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/apps/"+url.PathEscape(app), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("app-versions-controller: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", nil
	default:
		return "", fmt.Errorf("app-versions-controller: GET app %s: HTTP %d", app, resp.StatusCode)
	}
	var out struct {
		Repository string `json:"repository"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("app-versions-controller: decode app %s: %w", app, err)
	}
	return out.Repository, nil
}
