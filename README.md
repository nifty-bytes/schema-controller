# schema-controller

Plans and applies each app's database schema when CI deploys the app. The schema
is declarative: the app repository holds the state its database should be in, and
[pgschema](https://github.com/pgplex/pgschema) works out the change. There are no
numbered migrations.

```
app repo                                  schema-controller                    app database (CNPG)
 db/schema/main.sql (\i tables/ ...)  ──▶  plan against the live DB  ─────────▶  read
 db/timescale.sql                          refuse DROP / REVOKE
 db/pgschema.toml                          pgschema apply --plan     ─────────▶  change (as `app`)
 blueprint.yaml  database: {cluster}       timescale.sql, record tag ─────────▶  pgschema_meta.applied
```

- **On a pull request** the `plan.yaml` workflow sends `db/` and `blueprint.yaml`.
  The controller plans against the live database and changes nothing, and the plan
  is posted as a PR comment.
- **On deploy**, app-versions-controller's `deploy.yaml` sends the same files with
  the tag before it rolls the app. The controller plans again. It refuses the plan
  if it drops objects or revokes privileges, unless the blueprint allows it. Then it
  applies exactly that plan, runs `timescale.sql` in one transaction and records the
  tag. If any of this fails, the deploy job fails and the app is not rolled.

`pgschema apply --plan` re-checks a fingerprint of the live schema first, so a
change between plan and apply aborts the apply.

## App repository

```
my-app/
├── blueprint.yaml        # database: {cluster: my-app-postgres}
└── db/
    ├── schema/
    │   ├── main.sql      # \i lines, in dependency order
    │   ├── grants.sql    # ALTER DEFAULT PRIVILEGES ... TO app_rw
    │   └── tables/       # one file per table
    ├── pgschema.toml     # optional [ignore] rules
    └── timescale.sql     # optional, idempotent TimescaleDB statements
```

- `db/schema/main.sql` is the entry file, as `pgschema dump --multi-file --file
  db/schema/main.sql` writes it ([modular schema files](https://www.pgschema.com/workflow/modular-schema-files)).
  A single `db/schema.sql` works too.
- `\i` paths are relative and stay inside `db/`. Folder includes (`\i tables/`) run
  in alphabetical order. `.env` files and other psql include commands are refused.
- `timescale.sql` runs after every apply, as plain SQL in one transaction, so each
  statement must be safe to rerun. It holds what pgschema can't express:
  `create_hypertable`, hypertable indexes, compression, policies, continuous
  aggregates. List the objects it owns under `[ignore]` in `pgschema.toml`.

Blueprint:

```yaml
database:
  cluster: my-app-postgres       # CNPG Cluster in the app's namespace (required)
  # secret: my-app-postgres-app  # owner role credentials, default <cluster>-app
  # allowDestructive: false      # true lets one deploy DROP or REVOKE; remove it after
  # lockTimeout: 30s
```

## Extra databases

An app can run another app's image against a database of its own, for example
an identity service that keeps its users apart from everyone else's. That
database's schema belongs to the other app's repository, so the blueprint lists
it under `databases:` and names where its schema comes from:

```yaml
database:
  cluster: shop-postgres
databases:
  - name: auth                   # state and history as shop.auth
    cluster: shop-auth-postgres  # CNPG Cluster in this app's namespace
    schema:
      app: authy                 # the app that publishes the schema
      component: auth            # its tag: the tag the deploy gives this component
      # tag: abc123              # or a fixed tag
    # secret, allowDestructive and lockTimeout work as for database:
```

- The other app publishes its `db/` folder for each tag with the `publish.yaml`
  workflow (`PUT /api/v1/bundles/{app}/{tag}`), normally right after it pushes
  the image of that commit. Only the repository that owns that app may publish.
- The deploy sends its components map with the request (`components`, the same
  YAML as app-versions-controller's `components` input), so `component: auth`
  resolves to the image tag that is about to roll out. The schema and the image
  always match.
- The main database runs first. An extra database runs only when the main one
  succeeded, in blueprint order, and an apply stops at the first one that fails.
  The response and the report list each database.
- Lock one with its state name: `POST /api/v1/schemas/shop.auth/lock`.
- The namespace's RoleBinding must also allow that cluster's `<cluster>-app` Secret.

## Roles

The schema is applied as the database owner, `app` (CNPG's `<cluster>-app` Secret).
The app itself connects as a CRUD-only role such as `app_rw`. The schema files give
it access with default privileges:

```sql
ALTER DEFAULT PRIVILEGES FOR ROLE app IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_rw;
ALTER DEFAULT PRIVILEGES FOR ROLE app IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO app_rw;
```

pgschema manages grants too: a grant made outside the files shows up as a REVOKE in
the plan, which is refused.

The controller has no cluster-wide Secret access. Each app namespace grants it
`get` on that one Secret:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: schema-controller, namespace: my-app}
rules:
  - apiGroups: [""]
    resources: [secrets]
    resourceNames: [my-app-postgres-app]
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: schema-controller, namespace: my-app}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: schema-controller}
subjects:
  - {kind: ServiceAccount, name: schema-controller, namespace: schema-controller}
```

## Plan database

pgschema builds the desired state in a scratch database, so it needs a PostgreSQL
with the same TimescaleDB version. One small shared server serves every app:

- It must be a **separate server** from the app databases. Before each plan the
  controller creates or updates a role named after the target's owner (`app`) there,
  with a fresh password, and plans as that role. The tables are then created by the
  same role as on the target, so default privileges apply the same way.
- It installs every extension the target has, in the same schema.
- Plans run one at a time.

The controller connects to it as a superuser (`planDatabase.existingSecret`).

## API

| Method and path | Auth | |
| --- | --- | --- |
| `POST /api/v1/schemas/{app}/plan` | GitHub OIDC | Plan only. |
| `PUT /api/v1/schemas/{app}` | GitHub OIDC | Plan, check, apply, `timescale.sql`, record the tag. |
| `GET /api/v1/schemas`, `GET /api/v1/schemas/{app}` | none | Last result and last successful apply per app. |
| `POST /api/v1/schemas/{app}/lock`, `/unlock` | admin | Freeze applies for one app (or `<app>.<database>`). Plans still work. |
| `PUT /api/v1/bundles/{app}/{tag}` | GitHub OIDC | Publish an app's `db/` for one tag, for other apps' `databases:`. Body `{"bundle": "<base64 tar.gz>"}`. |

The request body is JSON: `{"tag": "...", "blueprint": "<base64 blueprint.yaml>",
"bundle": "<base64 tar.gz of db/>"}`. Instead of `blueprint`, `database` may carry
the database section as an object. With `Accept: text/plain` the answer is a
readable Markdown report. Otherwise it is JSON. A refused or failed result is HTTP
422. `databases` (a list like the blueprint's) may replace the blueprint's
`databases:`, and `components` carries the deploy's components map as base64 YAML.

A GitHub token must come from an allowed owner. Its repository must own the app in
app-versions-controller (`APP_VERSIONS_URL`). An app that is not registered yet is
allowed, because app-versions-controller registers it on the same deploy. Admins are
listed repositories, or Kubernetes service accounts checked with TokenReview.

Every plan and apply is kept in the bucket under
`history/<app>/<time>-<tag>/` (`bundle.tar.gz`, `plan.json`, `plan.txt`,
`result.json`). State is in `apps/<app>.json`. An extra database uses `<app>.<name>`
in both. Published bundles are in `bundles/<app>/<tag>.tar.gz`.

A request runs to the end even if the client disconnects, bounded by
`APPLY_TIMEOUT`.

## Configuration

| Variable | Default | |
| --- | --- | --- |
| `PLAN_DB_HOST`, `PLAN_DB_PORT`, `PLAN_DB_NAME`, `PLAN_DB_USER`, `PLAN_DB_PASSWORD`, `PLAN_DB_SSLMODE` | -, 5432, pgschema_plan, postgres, -, prefer | Shared plan server (superuser). |
| `DB_SSLMODE` | prefer | sslmode for app databases. |
| `LOCK_TIMEOUT` | 30s | Default lock timeout for applies. |
| `APPLY_TIMEOUT` | 10m | Upper bound for one request. |
| `S3_ENDPOINT`, `S3_BUCKET`, `S3_PREFIX`, `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY` | -, app-schemas, "" | State and history. |
| `APP_VERSIONS_URL` | - | Ownership check. Empty turns it off. |
| `ALLOWED_OWNERS`, `ALLOWED_REFS`, `OIDC_AUDIENCE` | -, any, schema-controller | GitHub OIDC. |
| `ADMIN_REPOSITORIES`, `ADMIN_SERVICE_ACCOUNTS` | - | Admins. |
| `PGSCHEMA_BIN` | pgschema | Set to `/usr/local/bin/pgschema` in the image. |
| `KUBE_DISABLED`, `SECRETS_DIR` | false | Local runs: read Secrets from `<dir>/<namespace>/<name>.json`. |
| `OTEL_ENABLED`, `OTEL_EXPORTER_OTLP_ENDPOINT` | false | Traces and metrics (`schema.runs`, `schema.run.duration`, `schema.plan.steps`). |

## Development

```sh
make test   # unit tests
make it     # plan and apply against two throwaway TimescaleDB containers (needs pgschema on PATH)
make lint
```

The image builds pgschema from source at the tag pinned in the `Dockerfile`.
