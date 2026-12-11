package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/nifty-bytes/schema-controller/internal/metrics"
	"github.com/nifty-bytes/schema-controller/internal/models"
	"github.com/nifty-bytes/schema-controller/internal/oidc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// GitHubVerifier verifies GitHub Actions OIDC tokens.
type GitHubVerifier interface {
	IsIssuer(token string) bool
	Verify(ctx context.Context, token string) (*oidc.Claims, error)
}

// TokenReviewer validates Kubernetes service account tokens. May be nil.
type TokenReviewer interface {
	ReviewToken(ctx context.Context, token string) (username string, authenticated bool, err error)
}

// Authenticator resolves the bearer token into an Identity.
type Authenticator struct {
	GitHub               GitHubVerifier
	Kube                 TokenReviewer
	AdminRepositories    []string
	AdminServiceAccounts []string
	Log                  *slog.Logger
}

type identityKey struct{}

// IdentityFrom returns the identity stored by Require.
func IdentityFrom(ctx context.Context) (models.Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(models.Identity)
	return id, ok
}

// Require rejects requests without a valid bearer token and stores the identity in the context.
func (a *Authenticator) Require(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			a.reject(w, r, http.StatusUnauthorized, "missing", "a bearer token is required")
			return
		}
		id, status, reason, err := a.identify(ctx, token)
		if err != nil {
			a.Log.WarnContext(ctx, "authentication rejected", "reason", reason, "err", err)
			a.reject(w, r, status, reason, err.Error())
			return
		}
		trace.SpanFromContext(ctx).SetAttributes(
			attribute.String("enduser.id", id.String()),
			attribute.Bool("enduser.admin", id.Admin),
		)
		next(w, r.WithContext(context.WithValue(ctx, identityKey{}, id)))
	}
}

func (a *Authenticator) identify(ctx context.Context, token string) (models.Identity, int, string, error) {
	if a.GitHub.IsIssuer(token) {
		c, err := a.GitHub.Verify(ctx, token)
		if err != nil {
			if errors.Is(err, oidc.ErrForbidden) {
				return models.Identity{}, http.StatusForbidden, "policy", err
			}
			if errors.Is(err, oidc.ErrInvalidToken) {
				return models.Identity{}, http.StatusUnauthorized, "invalid", err
			}
			return models.Identity{}, http.StatusServiceUnavailable, "verifier", err
		}
		return models.Identity{
			Kind:       "github",
			Subject:    c.Repository,
			Repository: c.Repository,
			Ref:        c.Ref,
			SHA:        c.SHA,
			Workflow:   c.WorkflowRef,
			Admin:      containsFold(a.AdminRepositories, c.Repository),
		}, 0, "", nil
	}
	if a.Kube != nil {
		user, ok, err := a.Kube.ReviewToken(ctx, token)
		if err != nil {
			return models.Identity{}, http.StatusServiceUnavailable, "verifier", err
		}
		if ok {
			return models.Identity{
				Kind:    "kubernetes",
				Subject: user,
				Admin:   slices.Contains(a.AdminServiceAccounts, user),
			}, 0, "", nil
		}
	}
	return models.Identity{}, http.StatusUnauthorized, "invalid", errors.New("token is not a valid GitHub Actions or Kubernetes token")
}

func (a *Authenticator) reject(w http.ResponseWriter, r *http.Request, status int, reason, msg string) {
	metrics.Get().AuthFailure(r.Context(), reason)
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="schema-controller"`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":` + quote(msg) + `}`))
}

func containsFold(list []string, s string) bool {
	return slices.ContainsFunc(list, func(v string) bool { return strings.EqualFold(v, s) })
}
