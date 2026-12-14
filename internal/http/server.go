// Package http wires the routes and the HTTP server.
package http

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/nifty-bytes/schema-controller/internal/http/controllers"
	"github.com/nifty-bytes/schema-controller/internal/http/middleware"
)

// Routes returns the full handler.
func Routes(schemas *controllers.Schemas, health *controllers.Health, auth *middleware.Authenticator, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health.Liveness)
	mux.HandleFunc("GET /readyz", health.Readiness)
	mux.HandleFunc("GET /version", health.VersionInfo)

	mux.HandleFunc("GET /api/v1/schemas", schemas.List)
	mux.HandleFunc("GET /api/v1/schemas/{app}", schemas.Get)
	mux.HandleFunc("PUT /api/v1/schemas/{app}", auth.Require(schemas.Apply))
	mux.HandleFunc("POST /api/v1/schemas/{app}/plan", auth.Require(schemas.Plan))
	mux.HandleFunc("POST /api/v1/schemas/{app}/lock", auth.Require(schemas.Lock))
	mux.HandleFunc("POST /api/v1/schemas/{app}/unlock", auth.Require(schemas.Unlock))
	mux.HandleFunc("PUT /api/v1/bundles/{app}/{tag}", auth.Require(schemas.Publish))

	return middleware.Observe(mux, log)
}

// NewServer returns an http.Server. Applies can wait on table locks, so the
// write timeout is long; requests are bounded by APPLY_TIMEOUT in the service.
func NewServer(addr string, h http.Handler, applyTimeout time.Duration) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      applyTimeout + time.Minute,
		IdleTimeout:       120 * time.Second,
	}
}
