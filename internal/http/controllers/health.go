package controllers

import (
	"net/http"
	"sync/atomic"
)

// Health serves the probes. Ready flips to true once the plan database answers.
type Health struct {
	Version string
	Ready   *atomic.Bool
}

// Liveness handles GET /healthz.
func (h *Health) Liveness(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Readiness handles GET /readyz.
func (h *Health) Readiness(w http.ResponseWriter, _ *http.Request) {
	if !h.Ready.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "starting"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// VersionInfo handles GET /version.
func (h *Health) VersionInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": h.Version})
}
