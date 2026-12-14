// Package models holds the API payloads and the state stored in the bucket.
package models

import "time"

// Database is the `database:` section of the app's blueprint.yaml, as CI sends it.
// Keys this controller does not use are ignored.
type Database struct {
	// Cluster is the CNPG Cluster in the app's namespace.
	Cluster string `json:"cluster"`
	// Secret holds the owner role's credentials (host, port, dbname, username,
	// password). Default <cluster>-app, the CNPG initdb owner.
	Secret string `json:"secret,omitempty"`
	// AllowDestructive lets a plan DROP objects or REVOKE privileges.
	AllowDestructive bool `json:"allowDestructive,omitempty"`
	// LockTimeout bounds how long a statement waits for a table lock, e.g. 30s.
	LockTimeout string `json:"lockTimeout,omitempty"`

	// Name identifies an extra database listed under `databases:`; the main
	// `database:` has none. Its state is kept as <app>.<name>.
	Name string `json:"name,omitempty"`
	// Schema says where an extra database's schema comes from: a bundle another
	// app published (PUT /api/v1/bundles/{app}/{tag}). Only for `databases:`.
	Schema *SchemaSource `json:"schema,omitempty"`
}

// SchemaSource names a published schema bundle. The tag is Tag, or else the tag
// the deploy gives Component (the component that runs that app's image), so the
// schema always matches the image that is rolled out.
type SchemaSource struct {
	App       string `json:"app"`
	Tag       string `json:"tag,omitempty"`
	Component string `json:"component,omitempty"`
}

// Request is the JSON body of POST /api/v1/schemas/{app}/plan and PUT /api/v1/schemas/{app}.
type Request struct {
	// Tag is the app version this schema ships with (normally the commit SHA).
	Tag string `json:"tag"`
	// Database is the blueprint's database section. Leave it out and send
	// Blueprint instead to have the controller read it from there.
	Database Database `json:"database"`
	// Blueprint is the app's blueprint.yaml, base64 in JSON. Only its
	// top-level `database:` key is read.
	Blueprint []byte `json:"blueprint,omitempty"`
	// Bundle is the repository's db/ folder as a gzipped tar, base64 in JSON.
	Bundle []byte `json:"bundle"`
	// Databases are extra databases, each with a schema another app published.
	// Leave it out and send Blueprint to have it read from `databases:` there.
	Databases []Database `json:"databases,omitempty"`
	// Components is the deploy's components map as YAML, base64 in JSON
	// (`{web: {}, auth: {tag: abc}}`). It gives a SchemaSource.Component its tag.
	Components []byte `json:"components,omitempty"`
}

// BundleRequest is the JSON body of PUT /api/v1/bundles/{app}/{tag}.
type BundleRequest struct {
	// Bundle is the app's db/ folder as a gzipped tar, base64 in JSON.
	Bundle []byte `json:"bundle"`
}

// BundleInfo answers a publish.
type BundleInfo struct {
	App   string    `json:"app"`
	Tag   string    `json:"tag"`
	Files int       `json:"files"`
	Bytes int       `json:"bytes"`
	At    time.Time `json:"at"`
	By    string    `json:"by,omitempty"`
}

// Status of a plan or apply.
const (
	StatusPlanned   = "planned"   // dry run: nothing applied
	StatusUnchanged = "unchanged" // the plan was empty; timescale.sql ran and the tag was recorded
	StatusApplied   = "applied"   // the plan was applied
	StatusRefused   = "refused"   // the plan drops or revokes and allowDestructive is off
	StatusFailed    = "failed"    // the schema did not plan or apply
)

// Plan is what pgschema intends to change.
type Plan struct {
	// Human is pgschema's readable plan.
	Human string `json:"human"`
	// SQL is the statements, in order.
	SQL string `json:"sql"`
	// Steps is the number of statements.
	Steps int `json:"steps"`
	// Destructive lists the statements the guard refuses (DROP, REVOKE other than FROM PUBLIC).
	Destructive []string `json:"destructive,omitempty"`
}

// Result is the answer to a plan or apply.
type Result struct {
	App string `json:"app"`
	// Database is the extra database's name; empty for the main database.
	Database string `json:"database,omitempty"`
	Tag      string `json:"tag,omitempty"`
	Status   string `json:"status"`
	Plan     *Plan  `json:"plan,omitempty"`
	// Timescale is true when db/timescale.sql ran.
	Timescale bool `json:"timescale"`
	// Error is the reason for a refused or failed result.
	Error string `json:"error,omitempty"`
	// Log is pgschema's or PostgreSQL's output for a failed step.
	Log      string    `json:"log,omitempty"`
	At       time.Time `json:"at"`
	By       string    `json:"by,omitempty"`
	Revision string    `json:"revision,omitempty"`
	// History is where the bundle, plan and result are kept in the bucket.
	History string `json:"history,omitempty"`
	// Databases are the results for the extra databases, in blueprint order.
	// They run only after the main database succeeded.
	Databases []*Result `json:"databases,omitempty"`
}

// Failed is true when this result or any extra database's was refused or failed.
func (r *Result) Failed() bool {
	if r.Status == StatusFailed || r.Status == StatusRefused {
		return true
	}
	for _, d := range r.Databases {
		if d.Failed() {
			return true
		}
	}
	return false
}

// State is stored per app as apps/<app>.json.
type State struct {
	App string `json:"app"`
	// Last is the most recent apply, successful or not.
	Last *Result `json:"last,omitempty"`
	// Applied is the most recent successful apply.
	Applied *Result `json:"applied,omitempty"`

	Locked     bool       `json:"locked"`
	LockedBy   string     `json:"lockedBy,omitempty"`
	LockedAt   *time.Time `json:"lockedAt,omitempty"`
	LockReason string     `json:"lockReason,omitempty"`
}

// LockRequest is the optional body of POST /api/v1/schemas/{app}/lock.
type LockRequest struct {
	Reason string `json:"reason"`
}

// Identity is the authenticated caller.
type Identity struct {
	// Kind is github or kubernetes.
	Kind string
	// Subject is the repository (github) or the service account username (kubernetes).
	Subject    string
	Repository string
	Ref        string
	SHA        string
	Workflow   string
	Admin      bool
}

// String identifies the caller in results and locks.
func (i Identity) String() string {
	if i.Kind == "github" {
		s := i.Repository
		if i.Ref != "" {
			s += "@" + i.Ref
		}
		return s
	}
	return i.Subject
}
