package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nifty-bytes/schema-controller/internal/models"
	"github.com/nifty-bytes/schema-controller/internal/pgschema"
)

var authCI = models.Identity{Kind: "github", Repository: "nifty-bytes/auth", SHA: "def"}

// shop runs the auth app's image as its `login` component, against its own
// cluster shop-auth-postgres; auth publishes the schema for that database.
const shopBlueprint = `database:
  cluster: shop-postgres
databases:
  - name: auth
    cluster: shop-auth-postgres
    schema: {app: auth, component: login}
`

func withAuth(svc *Schemas) {
	svc.secrets.(fakeSecrets)["shop/shop-auth-postgres-app"] = map[string]string{"dbname": "app", "username": "app", "password": "pw"}
	svc.owners.(fakeOwners)["auth"] = "nifty-bytes/auth"
}

func TestPublishAndApplyExtraDatabase(t *testing.T) {
	svc, pl, db, st := newTest(t, pgschema.Step{SQL: "CREATE TABLE a (id int);", Operation: "create"})
	withAuth(svc)
	ctx := context.Background()

	if _, err := svc.Publish(ctx, shopCI, "auth", "v1", bundleOf(t)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("shop may not publish auth's schema: %v", err)
	}
	info, err := svc.Publish(ctx, authCI, "auth", "v1", bundleOf(t))
	if err != nil || info.Files != 3 {
		t.Fatalf("publish: %+v %v", info, err)
	}

	req := models.Request{Tag: "abc", Blueprint: []byte(shopBlueprint), Bundle: bundleOf(t), Components: []byte("{web: {}, login: {tag: v1}}")}
	res, err := svc.Apply(ctx, shopCI, "shop", req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed() || len(res.Databases) != 1 {
		t.Fatalf("res %+v", res)
	}
	auth := res.Databases[0]
	if auth.Database != "auth" || auth.Tag != "v1" || auth.Status != models.StatusApplied {
		t.Fatalf("auth result %+v", auth)
	}
	if pl.applied != 2 || strings.Join(db.recorded, ",") != "abc,v1" {
		t.Fatalf("applied %d recorded %v", pl.applied, db.recorded)
	}
	if pl.target.Host != "shop-auth-postgres-rw.shop.svc" {
		t.Fatalf("extra database target %+v", pl.target)
	}
	if s, _ := st.State(ctx, "shop.auth"); s.Applied == nil || s.Applied.Tag != "v1" {
		t.Fatalf("extra database state %+v", s)
	}
	if s, _ := st.State(ctx, "shop"); s.Applied == nil || s.Applied.Tag != "abc" {
		t.Fatalf("main state %+v", s)
	}
}

func TestExtraDatabaseProblems(t *testing.T) {
	svc, pl, _, _ := newTest(t)
	withAuth(svc)
	ctx := context.Background()
	var ve *ValidationError

	// Not published for that tag.
	req := models.Request{Tag: "abc", Blueprint: []byte(shopBlueprint), Bundle: bundleOf(t), Components: []byte("{login: {tag: v9}}")}
	if _, err := svc.Apply(ctx, shopCI, "shop", req); !errors.As(err, &ve) || !strings.Contains(ve.Error(), "has not published") {
		t.Fatalf("unpublished: %v", err)
	}
	// The deploy gives the component no tag.
	req.Components = nil
	if _, err := svc.Apply(ctx, shopCI, "shop", req); !errors.As(err, &ve) || !strings.Contains(ve.Error(), "no tag") {
		t.Fatalf("no tag: %v", err)
	}
	// Bad entries.
	bad := "database: {cluster: shop-postgres}\ndatabases:\n  - {name: Auth, cluster: x}\n  - {name: a, cluster: x, schema: {app: auth, tag: v1}}\n  - {name: a, cluster: x}\n  - {name: b, cluster: x}\n"
	_, err := svc.Apply(ctx, shopCI, "shop", models.Request{Tag: "abc", Blueprint: []byte(bad), Bundle: bundleOf(t)})
	if !errors.As(err, &ve) || len(ve.Problems) != 4 {
		t.Fatalf("bad entries: %v", err)
	}
	if pl.applied != 0 {
		t.Fatal("nothing may be applied when an extra database is invalid")
	}
}

func TestExtraDatabaseSkippedWhenMainFails(t *testing.T) {
	svc, pl, _, _ := newTest(t, pgschema.Step{SQL: "DROP TABLE a;"})
	withAuth(svc)
	ctx := context.Background()
	if _, err := svc.Publish(ctx, authCI, "auth", "v1", bundleOf(t)); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Apply(ctx, shopCI, "shop", models.Request{Tag: "abc", Blueprint: []byte(shopBlueprint), Bundle: bundleOf(t), Components: []byte("{login: {tag: v1}}")})
	if err != nil || res.Status != models.StatusRefused || len(res.Databases) != 0 || pl.applied != 0 || !res.Failed() {
		t.Fatalf("res %+v err %v", res, err)
	}
}

func TestExtraDatabaseLock(t *testing.T) {
	svc, _, _, _ := newTest(t)
	withAuth(svc)
	ctx := context.Background()
	if _, err := svc.Publish(ctx, authCI, "auth", "v1", bundleOf(t)); err != nil {
		t.Fatal(err)
	}
	admin := models.Identity{Kind: "kubernetes", Subject: "admin", Admin: true}
	if _, err := svc.SetLock(ctx, admin, "shop.auth", true, "restore"); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Apply(ctx, shopCI, "shop", models.Request{Tag: "abc", Blueprint: []byte(shopBlueprint), Bundle: bundleOf(t), Components: []byte("{login: {tag: v1}}")})
	if err != nil || len(res.Databases) != 1 || !res.Failed() || !strings.Contains(res.Databases[0].Error, "locked") {
		t.Fatalf("res %+v err %v", res, err)
	}
	if res.Status != models.StatusUnchanged {
		t.Fatalf("the main database still applies: %+v", res)
	}
}

func TestValidStateName(t *testing.T) {
	for name, want := range map[string]bool{"shop": true, "shop.auth": true, "shop.": false, "shop.auth.x": false, "Shop": false} {
		if ValidStateName(name) != want {
			t.Errorf("%q: want %v", name, want)
		}
	}
}
