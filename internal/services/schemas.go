// Package services holds the schema plan and apply logic.
package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nifty-bytes/schema-controller/internal/bundle"
	"github.com/nifty-bytes/schema-controller/internal/config"
	"github.com/nifty-bytes/schema-controller/internal/kube"
	"github.com/nifty-bytes/schema-controller/internal/metrics"
	"github.com/nifty-bytes/schema-controller/internal/models"
	"github.com/nifty-bytes/schema-controller/internal/pgschema"
	"github.com/nifty-bytes/schema-controller/internal/postgres"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var (
	// ErrForbidden means the caller may not change this app.
	ErrForbidden = errors.New("forbidden")
	// ErrLocked means schema changes for the app are frozen.
	ErrLocked = errors.New("app schema is locked")
	// ErrUnavailable means a dependency (app-versions-controller, Kubernetes) did not answer.
	ErrUnavailable = errors.New("dependency unavailable")
)

// ValidationError lists problems with a request, reported to CI as HTTP 422.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "validation failed: " + strings.Join(e.Problems, "; ")
}

// SecretReader reads a Secret's data.
type SecretReader interface {
	Secret(ctx context.Context, namespace, name string) (map[string][]byte, error)
}

// OwnerLookup returns the repository that owns an app ("" when unregistered).
type OwnerLookup interface {
	Owner(ctx context.Context, app string) (string, error)
}

// Store persists state, history and published bundles.
type Store interface {
	PutBundle(ctx context.Context, app, tag string, body []byte) error
	Bundle(ctx context.Context, app, tag string) ([]byte, bool, error)
	State(ctx context.Context, app string) (*models.State, error)
	SaveState(ctx context.Context, s *models.State) error
	List(ctx context.Context) ([]*models.State, error)
	HistoryDir(app, stamp, tag string) string
	PutHistory(ctx context.Context, dir, name string, body []byte, contentType string) error
}

// Planner plans and applies with pgschema.
type Planner interface {
	Plan(ctx context.Context, dir, entry string, target, planDB config.Postgres) (*pgschema.Plan, error)
	Apply(ctx context.Context, dir string, p *pgschema.Plan, target config.Postgres, lockTimeout string) (string, error)
}

// Database runs the controller's own SQL.
type Database interface {
	PreparePlan(ctx context.Context, target config.Postgres) (config.Postgres, error)
	Timescale(ctx context.Context, target config.Postgres, sql, lockTimeout string) error
	Record(ctx context.Context, target config.Postgres, tag string) error
}

// Schemas plans and applies app schemas.
type Schemas struct {
	cfg     *config.Config
	store   Store
	secrets SecretReader
	owners  OwnerLookup // nil: no ownership check
	planner Planner
	db      Database
	log     *slog.Logger
	tracer  trace.Tracer
	now     func() time.Time

	// planMu serialises use of the shared plan database.
	planMu sync.Mutex
	// appMu serialises applies (and lock changes) per app.
	appMu sync.Map
}

// NewSchemas returns the service. owners may be nil.
func NewSchemas(cfg *config.Config, store Store, secrets SecretReader, owners OwnerLookup, planner Planner, db Database, log *slog.Logger) *Schemas {
	return &Schemas{
		cfg: cfg, store: store, secrets: secrets, owners: owners, planner: planner, db: db, log: log,
		tracer: otel.Tracer("github.com/nifty-bytes/schema-controller/services"),
		now:    time.Now,
	}
}

var (
	dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	dnsName  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	tagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

// ValidAppName reports whether name is a DNS label (the app's namespace).
func ValidAppName(name string) bool { return dnsLabel.MatchString(name) }

// ValidStateName reports whether name is an app, or <app>.<name> for one of
// its extra databases: what the state, history and lock endpoints take.
func ValidStateName(name string) bool {
	app, db, extra := strings.Cut(name, ".")
	return dnsLabel.MatchString(app) && (!extra || dnsLabel.MatchString(db))
}

// Get returns an app's state.
func (s *Schemas) Get(ctx context.Context, app string) (*models.State, error) {
	return s.store.State(ctx, app)
}

// List returns every app's state.
func (s *Schemas) List(ctx context.Context) ([]*models.State, error) {
	return s.store.List(ctx)
}

// SetLock freezes or unfreezes applies for an app. Admins only.
func (s *Schemas) SetLock(ctx context.Context, id models.Identity, app string, locked bool, reason string) (*models.State, error) {
	if !id.Admin {
		return nil, fmt.Errorf("%w: only admins can lock or unlock", ErrForbidden)
	}
	mu := s.appLock(app)
	mu.Lock()
	defer mu.Unlock()
	st, err := s.store.State(ctx, app)
	if err != nil {
		return nil, err
	}
	st.Locked = locked
	if locked {
		now := s.now().UTC()
		st.LockedBy, st.LockedAt, st.LockReason = id.String(), &now, reason
	} else {
		st.LockedBy, st.LockedAt, st.LockReason = "", nil, ""
	}
	if err := s.store.SaveState(ctx, st); err != nil {
		return nil, err
	}
	op := "unlock"
	if locked {
		op = "lock"
	}
	metrics.Get().Lock(ctx, app, op)
	return st, nil
}

// Plan plans the bundle against the live database and changes nothing.
func (s *Schemas) Plan(ctx context.Context, id models.Identity, app string, req models.Request) (*models.Result, error) {
	return s.run(ctx, id, app, req, false)
}

// Apply plans, refuses destructive plans, applies, runs timescale.sql and records the tag.
func (s *Schemas) Apply(ctx context.Context, id models.Identity, app string, req models.Request) (*models.Result, error) {
	return s.run(ctx, id, app, req, true)
}

func (s *Schemas) run(ctx context.Context, id models.Identity, app string, req models.Request, apply bool) (res *models.Result, err error) {
	op := "plan"
	if apply {
		op = "apply"
	}
	start := s.now()
	// A client that goes away (a cancelled CI job) must not kill an apply
	// halfway: the request runs to the end, bounded by APPLY_TIMEOUT.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ApplyTimeout)
	defer cancel()
	ctx, span := s.tracer.Start(ctx, "schema."+op, trace.WithAttributes(
		attribute.String("app", app), attribute.String("tag", req.Tag)))
	defer func() {
		status := "error"
		if res != nil {
			status = res.Status
			if res.Failed() {
				status = models.StatusFailed
			}
			span.SetAttributes(attribute.String("schema.status", status))
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
		metrics.Get().Run(ctx, op, app, status, s.now().Sub(start).Seconds())
	}()

	if len(req.Blueprint) > 0 {
		bp, err := readBlueprint(req.Blueprint)
		if err != nil {
			return nil, &ValidationError{Problems: []string{err.Error()}}
		}
		if req.Database.Cluster == "" {
			if bp.Database == nil {
				return nil, &ValidationError{Problems: []string{"blueprint.yaml has no database: section"}}
			}
			req.Database = *bp.Database
		}
		if len(req.Databases) == 0 {
			req.Databases = bp.Databases
		}
	}
	if err := s.validate(app, req, apply); err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, id, app); err != nil {
		return nil, err
	}
	extras, err := s.extras(ctx, app, req, apply)
	if err != nil {
		return nil, err
	}

	res, err = s.runOne(ctx, id, job{state: app, ns: app, tag: req.Tag, db: req.Database, bundle: req.Bundle}, apply)
	if err != nil {
		return nil, err
	}
	// An extra database runs only once the main one is in place: a deploy that
	// stops halfway is retried as a whole, and the main schema goes first.
	if res.Failed() {
		return res, nil
	}
	for _, j := range extras {
		r, err := s.runOne(ctx, id, j, apply)
		if err != nil {
			r = &models.Result{App: app, Database: j.db.Name, Tag: j.tag, Status: models.StatusFailed, Error: err.Error(), At: s.now().UTC(), By: id.String()}
		}
		res.Databases = append(res.Databases, r)
		if r.Failed() && apply {
			break
		}
	}
	return res, nil
}

// job is one database to plan or apply: the main one or an extra.
type job struct {
	state  string // state and history name: <app> or <app>.<name>
	ns     string // namespace of the database's Secret: always the app's
	tag    string // recorded in pgschema_meta.applied
	db     models.Database
	bundle []byte
}

// extras resolves the `databases:` entries: their tag and their published bundle.
func (s *Schemas) extras(ctx context.Context, app string, req models.Request, apply bool) ([]job, error) {
	if len(req.Databases) == 0 {
		return nil, nil
	}
	tags := map[string]string{}
	if len(req.Components) > 0 {
		var err error
		if tags, err = componentTags(req.Components); err != nil {
			return nil, &ValidationError{Problems: []string{err.Error()}}
		}
	}
	var p []string
	var jobs []job
	seen := map[string]bool{}
	for i, d := range req.Databases {
		where := fmt.Sprintf("databases[%d]", i)
		if !dnsLabel.MatchString(d.Name) {
			p = append(p, where+".name must be a lower-case DNS label")
			continue
		}
		where = "databases." + d.Name
		if seen[d.Name] {
			p = append(p, where+": the name is used twice")
			continue
		}
		seen[d.Name] = true
		p = append(p, checkDatabase(where, d)...)
		if d.Schema == nil || !dnsLabel.MatchString(d.Schema.App) {
			p = append(p, where+".schema.app must name the app that publishes this schema")
			continue
		}
		tag := d.Schema.Tag
		if tag == "" && d.Schema.Component != "" {
			tag = tags[d.Schema.Component]
		}
		if tag == "" {
			if d.Schema.Component != "" {
				p = append(p, fmt.Sprintf("%s: the deploy gives component %q no tag; send components with its tag, or set schema.tag", where, d.Schema.Component))
			} else {
				p = append(p, where+".schema needs a tag or a component")
			}
			continue
		}
		if !tagRe.MatchString(tag) {
			p = append(p, where+": tag may only contain letters, digits, '.', '_' and '-' (at most 128)")
			continue
		}
		b, ok, err := s.store.Bundle(ctx, d.Schema.App, tag)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		if !ok {
			p = append(p, fmt.Sprintf("%s: %s has not published a schema for tag %s (its CI does that with PUT /api/v1/bundles/%s/%s)", where, d.Schema.App, tag, d.Schema.App, tag))
			continue
		}
		jobs = append(jobs, job{state: app + "." + d.Name, ns: app, tag: tag, db: d, bundle: b})
	}
	if len(p) > 0 {
		return nil, &ValidationError{Problems: p}
	}
	return jobs, nil
}

func (s *Schemas) runOne(ctx context.Context, id models.Identity, j job, apply bool) (*models.Result, error) {
	if apply {
		mu := s.appLock(j.state)
		mu.Lock()
		defer mu.Unlock()
		st, err := s.store.State(ctx, j.state)
		if err != nil {
			return nil, err
		}
		if st.Locked {
			return nil, fmt.Errorf("%w (%s) by %s: %s", ErrLocked, j.state, st.LockedBy, st.LockReason)
		}
	}

	dir, err := os.MkdirTemp("", "schema-"+j.state+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	b, err := bundle.Extract(j.bundle, dir, s.cfg.MaxExtractedBytes)
	if err != nil {
		var be *bundle.Error
		if errors.As(err, &be) {
			return nil, &ValidationError{Problems: be.Problems}
		}
		return nil, err
	}

	target, err := s.target(ctx, j.ns, j.db)
	if err != nil {
		return nil, err
	}

	res := &models.Result{App: j.ns, Database: j.db.Name, Tag: j.tag, At: s.now().UTC(), By: id.String(), Revision: id.SHA}
	lockTimeout := j.db.LockTimeout
	if lockTimeout == "" {
		lockTimeout = s.cfg.DefaultLockTimeout
	}

	plan, err := s.plan(ctx, b, target)
	if err != nil {
		s.fail(res, "plan", err)
		return s.finish(ctx, j, res, plan, apply, nil), nil
	}
	res.Plan = &models.Plan{Human: plan.Human, SQL: plan.SQL, Steps: len(plan.Steps), Destructive: plan.Destructive()}

	if !apply {
		res.Status = models.StatusPlanned
		return s.finish(ctx, j, res, plan, apply, nil), nil
	}

	if len(res.Plan.Destructive) > 0 && !j.db.AllowDestructive {
		res.Status = models.StatusRefused
		key := "database.allowDestructive"
		if j.db.Name != "" {
			key = "allowDestructive on databases." + j.db.Name
		}
		res.Error = "the plan drops objects or revokes privileges. Nothing was applied. " +
			"Restore them in the schema files, list them under [ignore] in db/pgschema.toml, " +
			"or set " + key + ": true in blueprint.yaml for one deploy."
		return s.finish(ctx, j, res, plan, apply, nil), nil
	}

	res.Status = models.StatusUnchanged
	if len(plan.Steps) > 0 {
		_, aspan := s.tracer.Start(ctx, "schema.pgschema.apply")
		out, err := s.planner.Apply(ctx, dir, plan, target, lockTimeout)
		aspan.End()
		if err != nil {
			s.fail(res, "apply", err)
			return s.finish(ctx, j, res, plan, apply, nil), nil
		}
		s.log.DebugContext(ctx, "pgschema apply output", "app", j.state, "tag", j.tag, "output", out)
		res.Status = models.StatusApplied
	}

	if b.Timescale {
		sql, err := os.ReadFile(filepath.Join(dir, bundle.TimescaleFile))
		if err != nil {
			return nil, err
		}
		_, tspan := s.tracer.Start(ctx, "schema.timescale")
		err = s.db.Timescale(ctx, target, string(sql), lockTimeout)
		tspan.End()
		if err != nil {
			s.fail(res, "timescale.sql", err)
			return s.finish(ctx, j, res, plan, apply, nil), nil
		}
		res.Timescale = true
	}

	if err := s.db.Record(ctx, target, j.tag); err != nil {
		s.fail(res, "record tag", err)
		return s.finish(ctx, j, res, plan, apply, nil), nil
	}
	return s.finish(ctx, j, res, plan, apply, steps(plan)), nil
}

// Publish stores an app's schema bundle for one tag, so another app's blueprint
// can apply it to its own database (`databases:` with schema.app). The caller
// must own the app, as for an apply.
func (s *Schemas) Publish(ctx context.Context, id models.Identity, app, tag string, body []byte) (*models.BundleInfo, error) {
	var p []string
	if !ValidAppName(app) {
		p = append(p, "app name must be a lower-case DNS label")
	}
	if !tagRe.MatchString(tag) {
		p = append(p, "tag may only contain letters, digits, '.', '_' and '-' (at most 128)")
	}
	if len(body) == 0 {
		p = append(p, "bundle (the db/ folder as a gzipped tar) is required")
	} else if int64(len(body)) > s.cfg.MaxBundleBytes {
		p = append(p, fmt.Sprintf("bundle is larger than %d bytes", s.cfg.MaxBundleBytes))
	}
	if len(p) > 0 {
		return nil, &ValidationError{Problems: p}
	}
	if err := s.authorize(ctx, id, app); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "bundle-"+app+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	b, err := bundle.Extract(body, dir, s.cfg.MaxExtractedBytes)
	if err != nil {
		var be *bundle.Error
		if errors.As(err, &be) {
			return nil, &ValidationError{Problems: be.Problems}
		}
		return nil, err
	}
	if err := s.store.PutBundle(ctx, app, tag, body); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	s.log.InfoContext(ctx, "schema bundle published", "app", app, "tag", tag, "files", b.Files, "by", id.String())
	return &models.BundleInfo{App: app, Tag: tag, Files: b.Files, Bytes: len(body), At: s.now().UTC(), By: id.String()}, nil
}

func (s *Schemas) validate(app string, req models.Request, apply bool) error {
	var p []string
	if !ValidAppName(app) {
		p = append(p, "app name must be a lower-case DNS label")
	}
	if req.Tag == "" && apply {
		p = append(p, "tag is required")
	} else if req.Tag != "" && !tagRe.MatchString(req.Tag) {
		p = append(p, "tag may only contain letters, digits, '.', '_' and '-' (at most 128)")
	}
	if !dnsLabel.MatchString(req.Database.Cluster) {
		p = append(p, "database.cluster must name the app's CNPG Cluster (set database: {cluster: ...} in blueprint.yaml)")
	} else {
		p = append(p, checkDatabase("database", req.Database)...)
	}
	if len(req.Bundle) == 0 {
		p = append(p, "bundle (the db/ folder as a gzipped tar) is required")
	} else if int64(len(req.Bundle)) > s.cfg.MaxBundleBytes {
		p = append(p, fmt.Sprintf("bundle is larger than %d bytes", s.cfg.MaxBundleBytes))
	}
	if len(p) > 0 {
		return &ValidationError{Problems: p}
	}
	return nil
}

// checkDatabase checks the fields a main and an extra database share.
func checkDatabase(where string, d models.Database) []string {
	var p []string
	if !dnsLabel.MatchString(d.Cluster) {
		p = append(p, where+".cluster must name a CNPG Cluster in the app's namespace")
	}
	if d.Secret != "" && !dnsName.MatchString(d.Secret) {
		p = append(p, where+".secret must be a Secret name")
	}
	if d.LockTimeout != "" {
		if _, err := time.ParseDuration(d.LockTimeout); err != nil {
			p = append(p, where+".lockTimeout must be a duration such as 30s")
		}
	}
	return p
}

// authorize lets admins through, and a GitHub workflow when its repository owns
// the app in app-versions-controller. An app that is not registered yet is let
// through, as app-versions-controller registers it on its first deploy.
func (s *Schemas) authorize(ctx context.Context, id models.Identity, app string) error {
	if id.Admin {
		return nil
	}
	if id.Kind != "github" {
		return fmt.Errorf("%w: %s is not an admin", ErrForbidden, id.Subject)
	}
	if s.owners == nil {
		return nil
	}
	owner, err := s.owners.Owner(ctx, app)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if owner != "" && !strings.EqualFold(owner, id.Repository) {
		return fmt.Errorf("%w: app %s belongs to %s", ErrForbidden, app, owner)
	}
	return nil
}

// target reads the owner role's credentials. The namespace is always the app name.
func (s *Schemas) target(ctx context.Context, app string, db models.Database) (config.Postgres, error) {
	name := db.Secret
	if name == "" {
		name = db.Cluster + "-app"
	}
	data, err := s.secrets.Secret(ctx, app, name)
	if errors.Is(err, kube.ErrSecretUnavailable) {
		return config.Postgres{}, &ValidationError{Problems: []string{fmt.Sprintf(
			"can't read Secret %s/%s: it must exist, and the namespace needs the RoleBinding that lets schema-controller read it (%v)",
			app, name, err)}}
	}
	if err != nil {
		return config.Postgres{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	t := config.Postgres{
		Host:     string(data["host"]),
		Database: string(data["dbname"]),
		User:     string(data["username"]),
		Password: string(data["password"]),
		SSLMode:  s.cfg.SSLMode,
		Port:     5432,
	}
	if p := string(data["port"]); p != "" {
		if t.Port, err = strconv.Atoi(p); err != nil {
			return config.Postgres{}, &ValidationError{Problems: []string{fmt.Sprintf("Secret %s/%s: port %q is not a number", app, name, p)}}
		}
	}
	if t.Host == "" {
		t.Host = db.Cluster + "-rw"
	}
	// CNPG writes the bare Service name; the controller runs in another namespace.
	if !strings.Contains(t.Host, ".") && net.ParseIP(t.Host) == nil {
		t.Host += "." + app + ".svc"
	}
	var missing []string
	for k, v := range map[string]string{"dbname": t.Database, "username": t.User, "password": t.Password} {
		if v == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return config.Postgres{}, &ValidationError{Problems: []string{fmt.Sprintf("Secret %s/%s lacks %s", app, name, strings.Join(missing, ", "))}}
	}
	return t, nil
}

func (s *Schemas) plan(ctx context.Context, b *bundle.Bundle, target config.Postgres) (*pgschema.Plan, error) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	ctx, span := s.tracer.Start(ctx, "schema.pgschema.plan")
	defer span.End()
	planDB, err := s.db.PreparePlan(ctx, target)
	if err != nil {
		return nil, err
	}
	return s.planner.Plan(ctx, b.Dir, b.Entry, target, planDB)
}

func (s *Schemas) fail(res *models.Result, step string, err error) {
	res.Status = models.StatusFailed
	var pe *pgschema.Error
	if errors.As(err, &pe) {
		res.Error = fmt.Sprintf("%s failed: %v", step, pe.Err)
		res.Log = pe.Log
		return
	}
	res.Error = step + " failed"
	res.Log = postgres.Describe(err)
}

// finish stores history (always) and state (applies only), and logs the result.
func (s *Schemas) finish(ctx context.Context, j job, res *models.Result, plan *pgschema.Plan, apply bool, applied map[string]int) *models.Result {
	app := j.state
	stamp := res.At.Format("20060102T150405Z")
	if !apply {
		stamp += "-plan"
	}
	dir := s.store.HistoryDir(app, stamp, j.tag)
	res.History = dir
	put := func(name string, body []byte, ct string) {
		if err := s.store.PutHistory(ctx, dir, name, body, ct); err != nil {
			s.log.WarnContext(ctx, "history not saved", "app", app, "file", name, "err", err)
		}
	}
	put("bundle.tar.gz", j.bundle, "application/gzip")
	if plan != nil {
		if raw, err := os.ReadFile(plan.Path); err == nil {
			put("plan.json", raw, "application/json")
		}
		put("plan.txt", []byte(plan.Human), "text/plain")
	}
	if body, err := jsonIndent(res); err == nil {
		put("result.json", body, "application/json")
	}

	if apply {
		if st, err := s.store.State(ctx, app); err != nil {
			s.log.ErrorContext(ctx, "state not loaded", "app", app, "err", err)
		} else {
			st.Last = res
			if res.Status == models.StatusApplied || res.Status == models.StatusUnchanged {
				st.Applied = res
			}
			if err := s.store.SaveState(ctx, st); err != nil {
				s.log.ErrorContext(ctx, "state not saved", "app", app, "err", err)
			}
		}
		metrics.Get().Steps(ctx, app, applied)
	}

	level := slog.LevelInfo
	if res.Status == models.StatusFailed || res.Status == models.StatusRefused {
		level = slog.LevelWarn
	}
	steps := 0
	if res.Plan != nil {
		steps = res.Plan.Steps
	}
	s.log.Log(ctx, level, "schema "+map[bool]string{true: "apply", false: "plan"}[apply],
		"app", app, "tag", j.tag, "status", res.Status, "steps", steps, "by", res.By, "error", res.Error)
	return res
}

func steps(p *pgschema.Plan) map[string]int {
	out := map[string]int{}
	for _, st := range p.Steps {
		op := st.Operation
		if op == "" {
			op = "other"
		}
		out[op]++
	}
	return out
}

func (s *Schemas) appLock(app string) *sync.Mutex {
	mu, _ := s.appMu.LoadOrStore(app, &sync.Mutex{})
	return mu.(*sync.Mutex)
}
