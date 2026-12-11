package http

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nifty-bytes/schema-controller/internal/http/controllers"
	"github.com/nifty-bytes/schema-controller/internal/http/middleware"
	"github.com/nifty-bytes/schema-controller/internal/oidc"
)

func TestRoutes(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var ready atomic.Bool
	h := Routes(
		&controllers.Schemas{Log: log},
		&controllers.Health{Version: "test", Ready: &ready},
		&middleware.Authenticator{GitHub: &oidc.Verifier{Issuer: "https://token.actions.githubusercontent.com"}, Log: log},
		log,
	)
	cases := []struct {
		method, path, auth string
		want               int
	}{
		{"GET", "/healthz", "", 200},
		{"GET", "/readyz", "", 503},
		{"GET", "/version", "", 200},
		{"PUT", "/api/v1/schemas/shop", "", 401},
		{"POST", "/api/v1/schemas/shop/plan", "", 401},
		{"POST", "/api/v1/schemas/shop/lock", "Bearer not-a-jwt", 401},
		{"GET", "/api/v1/schemas/Bad_Name", "", 400},
		{"DELETE", "/api/v1/schemas/shop", "", 405},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s: got %d, want %d (%s)", c.method, c.path, rec.Code, c.want, rec.Body)
		}
	}
	ready.Store(true)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != 200 {
		t.Errorf("readyz after ready: %d", rec.Code)
	}
}
