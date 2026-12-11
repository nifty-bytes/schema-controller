package services

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nifty-bytes/schema-controller/internal/config"
	"github.com/nifty-bytes/schema-controller/internal/models"
	"github.com/nifty-bytes/schema-controller/internal/pgschema"
)

type fakeOwners map[string]string

func (f fakeOwners) Owner(_ context.Context, app string) (string, error) {
	if app == "down" {
		return "", errors.New("connection refused")
	}
	return f[app], nil
}

type fakePlanner struct {
	steps   []pgschema.Step
	applied int
	target  config.Postgres
}

func (f *fakePlanner) Plan(_ context.Context, dir, _ string, target, _ config.Postgres) (*pgschema.Plan, error) {
	f.target = target
	path := filepath.Join(dir, "plan.json")
	os.WriteFile(path, []byte("{}"), 0o644)
	return &pgschema.Plan{Path: path, Steps: f.steps, Human: "plan", SQL: "sql"}, nil
}

func (f *fakePlanner) Apply(context.Context, string, *pgschema.Plan, config.Postgres, string) (string, error) {
	f.applied++
	return "", nil
}

type fakeDB struct {
	recorded  []string
	timescale int
}

func (f *fakeDB) PreparePlan(context.Context, config.Postgres) (config.Postgres, error) {
	return config.Postgres{}, nil
}
func (f *fakeDB) Timescale(context.Context, config.Postgres, string, string) error {
	f.timescale++
	return nil
}
func (f *fakeDB) Record(_ context.Context, _ config.Postgres, tag string) error {
	f.recorded = append(f.recorded, tag)
	return nil
}

func newTest(t *testing.T, steps ...pgschema.Step) (*Schemas, *fakePlanner, *fakeDB, *memStore) {
	t.Helper()
	cfg := &config.Config{SSLMode: "require", DefaultLockTimeout: "30s", ApplyTimeout: time.Minute,
		MaxBundleBytes: 1 << 20, MaxExtractedBytes: 1 << 20}
	secrets := fakeSecrets{"shop/shop-postgres-app": {"host": "shop-postgres-rw", "port": "5432", "dbname": "app", "username": "app", "password": "pw"}}
	pl, db, st := &fakePlanner{steps: steps}, &fakeDB{}, newMemStore()
	svc := NewSchemas(cfg, st, secrets, fakeOwners{"shop": "nifty-bytes/shop"}, pl, db, slog.New(slog.DiscardHandler))
	return svc, pl, db, st
}

var (
	shopCI = models.Identity{Kind: "github", Repository: "nifty-bytes/shop", SHA: "abc"}
	shopDB = models.Database{Cluster: "shop-postgres"}
)

func bundleOf(t *testing.T) []byte {
	return tgz(t, map[string]string{"schema/main.sql": "\\i tables/\n", "schema/tables/a.sql": "CREATE TABLE a (id int);", "timescale.sql": "SELECT 1;"})
}

func TestApply(t *testing.T) {
	svc, pl, db, st := newTest(t, pgschema.Step{SQL: "CREATE TABLE a (id int);", Operation: "create"})
	res, err := svc.Apply(context.Background(), shopCI, "shop", models.Request{Tag: "abc", Database: shopDB, Bundle: bundleOf(t)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != models.StatusApplied || pl.applied != 1 || db.timescale != 1 || len(db.recorded) != 1 || !res.Timescale {
		t.Fatalf("res %+v applied %d db %+v", res, pl.applied, db)
	}
	if pl.target.Host != "shop-postgres-rw.shop.svc" || pl.target.SSLMode != "require" || pl.target.User != "app" {
		t.Fatalf("target %+v", pl.target)
	}
	s, _ := st.State(context.Background(), "shop")
	if s.Applied == nil || s.Applied.Tag != "abc" {
		t.Fatalf("state %+v", s)
	}
	for _, f := range []string{"bundle.tar.gz", "plan.json", "plan.txt", "result.json"} {
		if !st.has(f) {
			t.Errorf("history lacks %s", f)
		}
	}
}

func TestPlanChangesNothing(t *testing.T) {
	svc, pl, db, st := newTest(t, pgschema.Step{SQL: "DROP TABLE a;"})
	res, err := svc.Plan(context.Background(), shopCI, "shop", models.Request{Database: shopDB, Bundle: bundleOf(t)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != models.StatusPlanned || len(res.Plan.Destructive) != 1 || pl.applied != 0 || db.timescale != 0 || len(db.recorded) != 0 {
		t.Fatalf("res %+v", res)
	}
	if s, _ := st.State(context.Background(), "shop"); s.Last != nil {
		t.Fatal("a plan must not change the state")
	}
}

func TestRefusedUnlessAllowed(t *testing.T) {
	svc, pl, _, _ := newTest(t, pgschema.Step{SQL: "ALTER TABLE a DROP COLUMN b;"})
	req := models.Request{Tag: "abc", Database: shopDB, Bundle: bundleOf(t)}
	res, err := svc.Apply(context.Background(), shopCI, "shop", req)
	if err != nil || res.Status != models.StatusRefused || pl.applied != 0 {
		t.Fatalf("res %+v err %v", res, err)
	}
	req.Database.AllowDestructive = true
	res, err = svc.Apply(context.Background(), shopCI, "shop", req)
	if err != nil || res.Status != models.StatusApplied || pl.applied != 1 {
		t.Fatalf("res %+v err %v", res, err)
	}
}

func TestAuthorizeAndValidate(t *testing.T) {
	svc, _, _, _ := newTest(t)
	ctx := context.Background()
	good := models.Request{Tag: "abc", Database: shopDB, Bundle: bundleOf(t)}

	other := models.Identity{Kind: "github", Repository: "nifty-bytes/other"}
	if _, err := svc.Apply(ctx, other, "shop", good); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other repo: %v", err)
	}
	if _, err := svc.Apply(ctx, models.Identity{Kind: "kubernetes", Subject: "system:serviceaccount:x:y"}, "shop", good); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin service account: %v", err)
	}
	if _, err := svc.Apply(ctx, shopCI, "down", good); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("owner lookup down: %v", err)
	}
	// An unregistered app is allowed (first deploy); here its Secret is missing.
	var ve *ValidationError
	if _, err := svc.Apply(ctx, other, "newapp", models.Request{Tag: "abc", Database: models.Database{Cluster: "newapp-postgres"}, Bundle: good.Bundle}); !errors.As(err, &ve) || !strings.Contains(ve.Error(), "RoleBinding") {
		t.Fatalf("missing secret: %v", err)
	}

	bad := []models.Request{
		{Database: shopDB, Bundle: good.Bundle},             // no tag
		{Tag: "a/b", Database: shopDB, Bundle: good.Bundle}, // bad tag
		{Tag: "abc", Bundle: good.Bundle},                   // no cluster
		{Tag: "abc", Database: models.Database{Cluster: "shop-postgres", LockTimeout: "soon"}, Bundle: good.Bundle},
		{Tag: "abc", Database: shopDB}, // no bundle
	}
	for i, r := range bad {
		if _, err := svc.Apply(ctx, shopCI, "shop", r); !errors.As(err, &ve) {
			t.Errorf("case %d: want validation error, got %v", i, err)
		}
	}
}

func TestLock(t *testing.T) {
	svc, _, _, _ := newTest(t)
	ctx := context.Background()
	if _, err := svc.SetLock(ctx, shopCI, "shop", true, "x"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin lock: %v", err)
	}
	admin := models.Identity{Kind: "kubernetes", Subject: "system:serviceaccount:schema-controller:admin", Admin: true}
	if _, err := svc.SetLock(ctx, admin, "shop", true, "incident"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Apply(ctx, shopCI, "shop", models.Request{Tag: "abc", Database: shopDB, Bundle: bundleOf(t)}); !errors.Is(err, ErrLocked) {
		t.Fatalf("locked apply: %v", err)
	}
	if _, err := svc.Plan(ctx, shopCI, "shop", models.Request{Database: shopDB, Bundle: bundleOf(t)}); err != nil {
		t.Fatalf("plans still work while locked: %v", err)
	}
	if _, err := svc.SetLock(ctx, admin, "shop", false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Apply(ctx, shopCI, "shop", models.Request{Tag: "abc", Database: shopDB, Bundle: bundleOf(t)}); err != nil {
		t.Fatal(err)
	}
}

func TestDatabaseFromBlueprint(t *testing.T) {
	svc, pl, _, _ := newTest(t, pgschema.Step{SQL: "ALTER TABLE a DROP COLUMN b;"})
	bp := []byte("components:\n  web: {port: 8080}\ndatabase:\n  cluster: shop-postgres\n  allowDestructive: true\n  lockTimeout: 5s\n")
	res, err := svc.Apply(context.Background(), shopCI, "shop", models.Request{Tag: "abc", Blueprint: bp, Bundle: bundleOf(t)})
	if err != nil || res.Status != models.StatusApplied || pl.applied != 1 {
		t.Fatalf("res %+v err %v", res, err)
	}
	var ve *ValidationError
	if _, err := svc.Apply(context.Background(), shopCI, "shop", models.Request{Tag: "abc", Blueprint: []byte("components: {}\n"), Bundle: bundleOf(t)}); !errors.As(err, &ve) {
		t.Fatalf("blueprint without database: %v", err)
	}
}
