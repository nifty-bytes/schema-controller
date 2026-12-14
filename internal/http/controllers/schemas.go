package controllers

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"

	"github.com/nifty-bytes/schema-controller/internal/http/middleware"
	"github.com/nifty-bytes/schema-controller/internal/models"
	"github.com/nifty-bytes/schema-controller/internal/services"
)

// maxBody fits a 1 MiB bundle after base64 plus the rest of the request.
const maxBody = 2 << 20

// Schemas serves /api/v1/schemas.
type Schemas struct {
	Service *services.Schemas
	Log     *slog.Logger
}

// List handles GET /api/v1/schemas.
func (c *Schemas) List(w http.ResponseWriter, r *http.Request) {
	states, err := c.Service.List(r.Context())
	if err != nil {
		writeError(w, r, c.Log, err)
		return
	}
	if states == nil {
		states = []*models.State{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": states})
}

// Get handles GET /api/v1/schemas/{app}, also <app>.<database> for an extra database.
func (c *Schemas) Get(w http.ResponseWriter, r *http.Request) {
	app, ok := stateName(w, r)
	if !ok {
		return
	}
	st, err := c.Service.Get(r.Context(), app)
	if err != nil {
		writeError(w, r, c.Log, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// Plan handles POST /api/v1/schemas/{app}/plan: a dry run against the live database.
func (c *Schemas) Plan(w http.ResponseWriter, r *http.Request) { c.run(w, r, false) }

// Apply handles PUT /api/v1/schemas/{app}.
func (c *Schemas) Apply(w http.ResponseWriter, r *http.Request) { c.run(w, r, true) }

func (c *Schemas) run(w http.ResponseWriter, r *http.Request, apply bool) {
	app, ok := appName(w, r)
	if !ok {
		return
	}
	var req models.Request
	if !decode(w, r, &req, true) {
		return
	}
	id, _ := middleware.IdentityFrom(r.Context())
	run := c.Service.Plan
	if apply {
		run = c.Service.Apply
	}
	res, err := run(r.Context(), id, app, req)
	if err != nil {
		writeError(w, r, c.Log, err)
		return
	}
	status := http.StatusOK
	if res.Failed() {
		status = http.StatusUnprocessableEntity
	}
	if wantsText(r) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(report(res)))
		return
	}
	writeJSON(w, status, res)
}

// Lock handles POST /api/v1/schemas/{app}/lock with an optional {"reason": "..."} body.
func (c *Schemas) Lock(w http.ResponseWriter, r *http.Request) { c.setLock(w, r, true) }

// Unlock handles POST /api/v1/schemas/{app}/unlock.
func (c *Schemas) Unlock(w http.ResponseWriter, r *http.Request) { c.setLock(w, r, false) }

func (c *Schemas) setLock(w http.ResponseWriter, r *http.Request, locked bool) {
	app, ok := stateName(w, r)
	if !ok {
		return
	}
	var req models.LockRequest
	if !decode(w, r, &req, false) {
		return
	}
	id, _ := middleware.IdentityFrom(r.Context())
	st, err := c.Service.SetLock(r.Context(), id, app, locked, req.Reason)
	if err != nil {
		writeError(w, r, c.Log, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// Publish handles PUT /api/v1/bundles/{app}/{tag}: an app's CI stores its db/
// folder so another app's blueprint can apply it to its own database.
func (c *Schemas) Publish(w http.ResponseWriter, r *http.Request) {
	app, ok := appName(w, r)
	if !ok {
		return
	}
	var req models.BundleRequest
	if !decode(w, r, &req, true) {
		return
	}
	id, _ := middleware.IdentityFrom(r.Context())
	info, err := c.Service.Publish(r.Context(), id, app, r.PathValue("tag"), req.Bundle)
	if err != nil {
		writeError(w, r, c.Log, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// stateName accepts an app, or <app>.<database> for one of its extra databases.
func stateName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("app")
	if !services.ValidStateName(name) {
		writeJSON(w, http.StatusBadRequest, errorBody{Error: "name must be an app (a lower-case DNS label) or <app>.<database>"})
		return "", false
	}
	return name, true
}

func appName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("app")
	if !services.ValidAppName(name) {
		writeJSON(w, http.StatusBadRequest, errorBody{Error: "app name must be a lower-case DNS label"})
		return "", false
	}
	return name, true
}

// decode reads a JSON body. An empty body is an error only when required.
func decode(w http.ResponseWriter, r *http.Request, out any, required bool) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, errorBody{Error: "request body too large"})
		return false
	}
	if len(body) == 0 {
		if required {
			writeJSON(w, http.StatusBadRequest, errorBody{Error: "request body is required"})
			return false
		}
		return true
	}
	if err := json.Unmarshal(body, out); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody{Error: "invalid JSON body: " + err.Error()})
		return false
	}
	return true
}
