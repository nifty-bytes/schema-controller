package services

// Runs plan and apply against a real PostgreSQL with TimescaleDB and the
// pgschema binary. Skipped unless SCHEMA_IT_HOST is set, e.g.:
//
//	docker run -d -p 5433:5432 -e POSTGRES_PASSWORD=postgres timescale/timescaledb:2.32.2-pg18
//	docker run -d -p 5434:5432 -e POSTGRES_PASSWORD=postgres timescale/timescaledb:2.32.2-pg18
//	SCHEMA_IT_HOST=127.0.0.1 SCHEMA_IT_PORT=5433 SCHEMA_IT_PLAN_PORT=5434 PGSCHEMA_BIN=pgschema \
//	  go test ./internal/services -run Integration -v
//
// The first server plays the app's CNPG cluster: the test creates a database
// owned by `app` and a CRUD role `app_rw`, the layout of main-cluster's
// timescaledb-cluster chart. The second is the shared plan instance; it must be
// a separate server, because the controller manages a role named after the
// target's owner (`app`) there.

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nifty-bytes/schema-controller/internal/config"
	"github.com/nifty-bytes/schema-controller/internal/models"
	"github.com/nifty-bytes/schema-controller/internal/pgschema"
	"github.com/nifty-bytes/schema-controller/internal/postgres"
)

func TestIntegration(t *testing.T) {
	host := os.Getenv("SCHEMA_IT_HOST")
	if host == "" {
		t.Skip("SCHEMA_IT_HOST not set")
	}
	port, _ := strconv.Atoi(envOr("SCHEMA_IT_PORT", "5432"))
	super := config.Postgres{Host: host, Port: port, Database: "postgres", User: "postgres",
		Password: envOr("SCHEMA_IT_PASSWORD", "postgres"), SSLMode: "disable"}
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	appDB, planDB := "it_app_"+suffix, "it_plan_"+suffix
	owner, rw := "app", "app_rw"
	exec(t, super, fmt.Sprintf(`DO $$BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN CREATE ROLE %[1]s LOGIN; END IF;
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[2]s') THEN CREATE ROLE %[2]s LOGIN; END IF;
END$$; ALTER ROLE %[1]s PASSWORD 'ownerpw'; ALTER ROLE %[2]s PASSWORD 'rwpw'`, owner, rw))
	exec(t, super, "CREATE DATABASE "+appDB+" OWNER "+owner)
	planSuper := super
	planSuper.Port, _ = strconv.Atoi(envOr("SCHEMA_IT_PLAN_PORT", "5434"))
	exec(t, planSuper, "CREATE DATABASE "+planDB)
	t.Cleanup(func() {
		exec(t, super, "DROP DATABASE IF EXISTS "+appDB+" WITH (FORCE)")
		exec(t, planSuper, "DROP DATABASE IF EXISTS "+planDB+" WITH (FORCE)")
	})
	asSuper := super
	asSuper.Database = appDB
	// CNPG's TimescaleDB image: the extension is created by the superuser at bootstrap.
	exec(t, asSuper, "CREATE EXTENSION IF NOT EXISTS timescaledb; ALTER SCHEMA public OWNER TO "+owner+"; GRANT USAGE ON SCHEMA public TO "+rw)

	planCfg := planSuper
	planCfg.Database = planDB
	cfg := &config.Config{
		SSLMode: "disable", DefaultLockTimeout: "10s", ApplyTimeout: 5 * time.Minute,
		MaxBundleBytes: 1 << 20, MaxExtractedBytes: 8 << 20,
	}
	secrets := fakeSecrets{"demo/demo-postgres-app": {
		"host": host, "port": strconv.Itoa(port), "dbname": appDB, "username": owner, "password": "ownerpw",
	}}
	store := newMemStore()
	svc := NewSchemas(cfg, store, secrets, nil,
		&pgschema.Runner{Bin: envOr("PGSCHEMA_BIN", "pgschema")},
		&postgres.Ops{PlanDB: planCfg}, slog.Default())
	id := models.Identity{Kind: "github", Repository: "nifty-bytes/demo", SHA: "abc"}
	db := models.Database{Cluster: "demo-postgres"}

	v1 := map[string]string{
		"schema/main.sql": "\\i grants.sql\n\\i tables/\n",
		"schema/grants.sql": `ALTER DEFAULT PRIVILEGES FOR ROLE app IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_rw;
ALTER DEFAULT PRIVILEGES FOR ROLE app IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO app_rw;
`,
		"schema/tables/devices.sql": "CREATE TABLE devices (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL);\n",
		"schema/tables/metrics.sql": "CREATE TABLE metrics (time timestamptz NOT NULL, device_id bigint NOT NULL REFERENCES devices (id), value double precision);\n",
		"timescale.sql": `SELECT create_hypertable('metrics', by_range('time', INTERVAL '1 day'), if_not_exists => true);
CREATE INDEX IF NOT EXISTS metrics_device_time ON metrics (device_id, time DESC);
`,
		"pgschema.toml": "[ignore]\nindexes = [\"metrics_*\"]\n",
	}

	// 1. A dry run plans the tables and applies nothing.
	res, err := svc.Plan(ctx, id, "demo", models.Request{Tag: "v1", Database: db, Bundle: tgz(t, v1)})
	must(t, err)
	if res.Status != models.StatusPlanned || res.Plan.Steps == 0 {
		t.Fatalf("plan: %+v", res)
	}
	t.Logf("plan v1:\n%s", res.Plan.SQL)

	// 2. Apply v1: tables, grants, hypertable, recorded tag.
	res, err = svc.Apply(ctx, id, "demo", models.Request{Tag: "v1", Database: db, Bundle: tgz(t, v1)})
	must(t, err)
	if res.Status != models.StatusApplied || !res.Timescale {
		t.Fatalf("apply v1: %+v", res)
	}
	app := asSuper
	if got := query(t, app, "SELECT count(*) FROM timescaledb_information.hypertables WHERE hypertable_name = 'metrics'"); got != "1" {
		t.Fatalf("metrics is not a hypertable: %s", got)
	}
	if got := query(t, app, "SELECT has_table_privilege('app_rw', 'devices', 'INSERT')::text"); got != "true" {
		t.Fatalf("app_rw cannot insert into devices: %s", got)
	}
	if got := query(t, app, "SELECT tag FROM pgschema_meta.applied"); got != "v1" {
		t.Fatalf("recorded tag: %s", got)
	}

	// 3. The same files again: empty plan, timescale.sql is rerun, tag recorded.
	res, err = svc.Apply(ctx, id, "demo", models.Request{Tag: "v1b", Database: db, Bundle: tgz(t, v1)})
	must(t, err)
	if res.Status != models.StatusUnchanged || res.Plan.Steps != 0 {
		t.Fatalf("re-apply: status %s, plan:\n%s", res.Status, res.Plan.SQL)
	}

	// 4. Add a column: applied.
	v2 := clone(v1)
	v2["schema/tables/devices.sql"] = "CREATE TABLE devices (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL, location text);\n"
	res, err = svc.Apply(ctx, id, "demo", models.Request{Tag: "v2", Database: db, Bundle: tgz(t, v2)})
	must(t, err)
	if res.Status != models.StatusApplied || !strings.Contains(res.Plan.SQL, "location") {
		t.Fatalf("apply v2: %+v", res)
	}

	// 5. Rolling back to v1 would drop the column: refused, nothing changes.
	res, err = svc.Apply(ctx, id, "demo", models.Request{Tag: "v1", Database: db, Bundle: tgz(t, v1)})
	must(t, err)
	if res.Status != models.StatusRefused || len(res.Plan.Destructive) == 0 {
		t.Fatalf("rollback should be refused: %+v", res)
	}
	if got := query(t, app, "SELECT count(*) FROM information_schema.columns WHERE table_name = 'devices' AND column_name = 'location'"); got != "1" {
		t.Fatal("refused plan changed the database")
	}

	// 6. Dropping the CRUD grants is refused too (REVOKE).
	v3 := clone(v2)
	v3["schema/grants.sql"] = ""
	res, err = svc.Apply(ctx, id, "demo", models.Request{Tag: "v3", Database: db, Bundle: tgz(t, v3)})
	must(t, err)
	if res.Status != models.StatusRefused {
		t.Fatalf("revoke should be refused: %s\n%s", res.Status, res.Plan.SQL)
	}

	// 7. A broken timescale.sql fails, and is rolled back as a whole.
	v4 := clone(v2)
	v4["timescale.sql"] = v2["timescale.sql"] + "CREATE INDEX IF NOT EXISTS metrics_value ON metrics (value);\nSELECT no_such_function();\n"
	res, err = svc.Apply(ctx, id, "demo", models.Request{Tag: "v4", Database: db, Bundle: tgz(t, v4)})
	must(t, err)
	if res.Status != models.StatusFailed || !strings.Contains(res.Log, "no_such_function") {
		t.Fatalf("broken timescale.sql: %+v", res)
	}
	if got := query(t, app, "SELECT count(*) FROM pg_indexes WHERE indexname = 'metrics_value'"); got != "0" {
		t.Fatal("timescale.sql was not rolled back")
	}

	// 8. A schema that does not parse fails at plan time.
	v5 := clone(v2)
	v5["schema/tables/broken.sql"] = "CREATE TABLE broken (id int REFERENCES nowhere (id));\n"
	res, err = svc.Apply(ctx, id, "demo", models.Request{Tag: "v5", Database: db, Bundle: tgz(t, v5)})
	must(t, err)
	if res.Status != models.StatusFailed || res.Log == "" {
		t.Fatalf("broken schema: %+v", res)
	}

	st, err := store.State(ctx, "demo")
	must(t, err)
	if st.Applied == nil || st.Applied.Tag != "v2" || st.Last.Tag != "v5" {
		t.Fatalf("state: applied %+v last %+v", st.Applied, st.Last)
	}
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func exec(t *testing.T, p config.Postgres, sql string) {
	t.Helper()
	c, err := postgres.Connect(context.Background(), p)
	must(t, err)
	defer c.Close(context.Background())
	if _, err := c.Exec(context.Background(), sql).ReadAll(); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func query(t *testing.T, p config.Postgres, sql string) string {
	t.Helper()
	c, err := postgres.Connect(context.Background(), p)
	must(t, err)
	defer c.Close(context.Background())
	rs, err := c.Exec(context.Background(), sql).ReadAll()
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return string(rs[0].Rows[0][0])
}

func clone(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}
