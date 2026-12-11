// Package repositories persists schema state and history in the S3 bucket.
package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/nifty-bytes/schema-controller/internal/models"
	"github.com/nifty-bytes/schema-controller/internal/s3"
)

// ObjectStore is the subset of the S3 client the repository needs.
type ObjectStore interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Put(ctx context.Context, key string, body []byte, contentType string) error
	List(ctx context.Context, prefix string) ([]string, error)
}

// Schemas stores apps/<app>.json (state) and history/<app>/<time>-<tag>/ (one
// folder per plan or apply: bundle.tar.gz, plan.json, plan.txt, result.json).
type Schemas struct {
	store  ObjectStore
	prefix string
}

// NewSchemas returns a schema repository.
func NewSchemas(store ObjectStore, prefix string) *Schemas {
	return &Schemas{store: store, prefix: prefix}
}

func (r *Schemas) stateKey(app string) string { return r.prefix + "apps/" + app + ".json" }

// State loads an app's state; an unknown app has an empty state.
func (r *Schemas) State(ctx context.Context, app string) (*models.State, error) {
	b, err := r.store.Get(ctx, r.stateKey(app))
	if errors.Is(err, s3.ErrNotFound) {
		return &models.State{App: app}, nil
	}
	if err != nil {
		return nil, err
	}
	var s models.State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("decode %s: %w", r.stateKey(app), err)
	}
	s.App = app
	return &s, nil
}

// SaveState writes an app's state.
func (r *Schemas) SaveState(ctx context.Context, s *models.State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return r.store.Put(ctx, r.stateKey(s.App), b, "application/json")
}

// List loads every app's state.
func (r *Schemas) List(ctx context.Context) ([]*models.State, error) {
	keys, err := r.store.List(ctx, r.prefix+"apps/")
	if err != nil {
		return nil, err
	}
	var out []*models.State
	for _, k := range keys {
		app, ok := strings.CutSuffix(strings.TrimPrefix(k, r.prefix+"apps/"), ".json")
		if !ok || app == "" || strings.Contains(app, "/") {
			continue
		}
		s, err := r.State(ctx, app)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// HistoryDir returns the folder for one plan or apply.
func (r *Schemas) HistoryDir(app, stamp, tag string) string {
	if tag == "" {
		tag = "untagged"
	}
	return r.prefix + "history/" + app + "/" + stamp + "-" + tag + "/"
}

// PutHistory writes one file into a history folder.
func (r *Schemas) PutHistory(ctx context.Context, dir, name string, body []byte, contentType string) error {
	return r.store.Put(ctx, dir+name, body, contentType)
}
