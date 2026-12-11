// Package postgres runs the plain SQL the controller needs besides pgschema:
// db/timescale.sql, the applied-tag record, and mirroring extensions into the
// plan database. It uses pgconn's simple protocol, so a script with many
// statements runs as one implicit transaction, like psql --single-transaction.
package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nifty-bytes/schema-controller/internal/config"
)

// Connect opens one connection.
func Connect(ctx context.Context, p config.Postgres) (*pgconn.PgConn, error) {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(p.User, p.Password),
		Host:   net.JoinHostPort(p.Host, strconv.Itoa(p.Port)),
		Path:   "/" + p.Database,
	}
	q := url.Values{}
	q.Set("sslmode", p.SSLMode)
	q.Set("application_name", "schema-controller")
	q.Set("connect_timeout", "10")
	u.RawQuery = q.Encode()
	cfg, err := pgconn.ParseConfig(u.String())
	if err != nil {
		return nil, fmt.Errorf("postgres: config for %s: %w", p.Host, err)
	}
	c, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect to %s/%s: %w", p.Host, p.Database, err)
	}
	return c, nil
}

// Script runs sql as one transaction: every statement or none. lockTimeout
// bounds waits for table locks.
func Script(ctx context.Context, c *pgconn.PgConn, sql, lockTimeout string) error {
	if d, err := time.ParseDuration(lockTimeout); err == nil && d > 0 {
		if err := c.Exec(ctx, fmt.Sprintf("SET lock_timeout = %d", d.Milliseconds())).Close(); err != nil {
			return err
		}
	}
	_, err := c.Exec(ctx, sql).ReadAll()
	return err
}

// Record stores the tag in pgschema_meta.applied, in the app's database.
func Record(ctx context.Context, c *pgconn.PgConn, tag string) error {
	const ddl = `CREATE SCHEMA IF NOT EXISTS pgschema_meta;
CREATE TABLE IF NOT EXISTS pgschema_meta.applied (
  tag text PRIMARY KEY,
  applied_at timestamptz NOT NULL DEFAULT now()
);
GRANT USAGE ON SCHEMA pgschema_meta TO PUBLIC;
GRANT SELECT ON pgschema_meta.applied TO PUBLIC;`
	if _, err := c.Exec(ctx, ddl).ReadAll(); err != nil {
		return err
	}
	return c.ExecParams(ctx,
		`INSERT INTO pgschema_meta.applied (tag) VALUES ($1) ON CONFLICT (tag) DO UPDATE SET applied_at = now()`,
		[][]byte{[]byte(tag)}, nil, nil, nil).Read().Err
}

// Extensions returns the installed extensions and the schema each lives in.
func Extensions(ctx context.Context, c *pgconn.PgConn) (map[string]string, error) {
	rr := c.ExecParams(ctx,
		`SELECT e.extname, n.nspname FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace`,
		nil, nil, nil, nil)
	out := map[string]string{}
	for rr.NextRow() {
		v := rr.Values()
		out[string(v[0])] = string(v[1])
	}
	if _, err := rr.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

// MirrorExtensions installs in the plan database every extension the target
// has, in the same schema, so pgschema's plan sees the same types. pgschema
// refuses to plan when an extension lives in different schemas on each side.
func MirrorExtensions(ctx context.Context, plan *pgconn.PgConn, target map[string]string) error {
	have, err := Extensions(ctx, plan)
	if err != nil {
		return err
	}
	var errs []string
	for name, schema := range target {
		if _, ok := have[name]; ok {
			continue
		}
		sql := fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s; CREATE EXTENSION IF NOT EXISTS %s WITH SCHEMA %s",
			ident(schema), ident(name), ident(schema))
		if _, err := plan.Exec(ctx, sql).ReadAll(); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("install extensions in the plan database: %s", strings.Join(errs, "; "))
	}
	return nil
}

func ident(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func literal(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// Ops runs the controller's SQL against app databases and the plan database.
type Ops struct {
	PlanDB config.Postgres
}

// PreparePlan readies the shared plan database for one target and returns the
// connection pgschema should plan with:
//
//   - every extension of the target is installed, in the same schema;
//   - a login role with the target user's name (normally `app`) exists, with a
//     fresh password, and pgschema plans as it. The desired state is then
//     created by the same role as on the target, so ALTER DEFAULT PRIVILEGES
//     FOR ROLE app grants on new tables there too, and the plan does not
//     revoke them again.
//
// Plans must not run in parallel: the role's password changes on every call.
func (o *Ops) PreparePlan(ctx context.Context, target config.Postgres) (config.Postgres, error) {
	tc, err := Connect(ctx, target)
	if err != nil {
		return config.Postgres{}, err
	}
	exts, err := Extensions(ctx, tc)
	tc.Close(ctx)
	if err != nil {
		return config.Postgres{}, fmt.Errorf("postgres: list extensions: %w", err)
	}
	pc, err := Connect(ctx, o.PlanDB)
	if err != nil {
		return config.Postgres{}, err
	}
	defer pc.Close(ctx)
	if err := MirrorExtensions(ctx, pc, exts); err != nil {
		return config.Postgres{}, err
	}
	if target.User == o.PlanDB.User {
		return o.PlanDB, nil
	}
	rr := pc.ExecParams(ctx, `SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = $1`,
		[][]byte{[]byte(target.User)}, nil, nil, nil)
	var exists, super bool
	for rr.NextRow() {
		exists, super = true, string(rr.Values()[0]) == "t"
	}
	if _, err := rr.Close(); err != nil {
		return config.Postgres{}, err
	}
	if super {
		return o.PlanDB, nil // never demote a superuser; plan as the admin instead
	}
	pw := make([]byte, 24)
	if _, err := rand.Read(pw); err != nil {
		return config.Postgres{}, err
	}
	password := hex.EncodeToString(pw)
	role := ident(target.User)
	var sql strings.Builder
	if !exists {
		fmt.Fprintf(&sql, "CREATE ROLE %s;\n", role)
	}
	fmt.Fprintf(&sql, "ALTER ROLE %s WITH LOGIN CREATEROLE NOSUPERUSER NOCREATEDB PASSWORD %s;\n", role, literal(password))
	fmt.Fprintf(&sql, "GRANT CONNECT, CREATE ON DATABASE %s TO %s;\n", ident(o.PlanDB.Database), role)
	if _, err := pc.Exec(ctx, sql.String()).ReadAll(); err != nil {
		return config.Postgres{}, fmt.Errorf("postgres: prepare plan role %s: %w", target.User, err)
	}
	p := o.PlanDB
	p.User, p.Password = target.User, password
	return p, nil
}

// Timescale runs db/timescale.sql in the target as one transaction.
func (o *Ops) Timescale(ctx context.Context, target config.Postgres, sql, lockTimeout string) error {
	c, err := Connect(ctx, target)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	return Script(ctx, c, sql, lockTimeout)
}

// Record stores the applied tag in the target.
func (o *Ops) Record(ctx context.Context, target config.Postgres, tag string) error {
	c, err := Connect(ctx, target)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	return Record(ctx, c, tag)
}

// Ping checks that the plan database answers.
func (o *Ops) Ping(ctx context.Context) error {
	c, err := Connect(ctx, o.PlanDB)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	return c.Ping(ctx)
}

// Describe formats a PostgreSQL error the way psql prints it.
func Describe(err error) string {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s (SQLSTATE %s)", pe.Severity, pe.Message, pe.Code)
	if pe.Detail != "" {
		fmt.Fprintf(&b, "\nDETAIL: %s", pe.Detail)
	}
	if pe.Hint != "" {
		fmt.Fprintf(&b, "\nHINT: %s", pe.Hint)
	}
	if pe.Where != "" {
		fmt.Fprintf(&b, "\nCONTEXT: %s", pe.Where)
	}
	if pe.Position > 0 {
		fmt.Fprintf(&b, "\nat character %d", pe.Position)
	}
	return b.String()
}
