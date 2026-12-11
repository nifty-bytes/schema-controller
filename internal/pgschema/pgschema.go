// Package pgschema runs the pgschema CLI (github.com/pgplex/pgschema), which the
// image carries, and reads its plans. pgschema's Go packages are internal, so it
// is run as a subprocess.
package pgschema

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/nifty-bytes/schema-controller/internal/config"
)

const (
	planJSON  = ".pgschema/plan.json"
	planHuman = ".pgschema/plan.txt"
	planSQL   = ".pgschema/plan.sql"

	maxLog = 64 << 10
)

// Runner runs pgschema.
type Runner struct {
	Bin string
}

// Plan is a parsed plan.json, plus the readable and SQL renderings pgschema wrote next to it.
type Plan struct {
	// Path is the plan.json file, for Apply.
	Path  string
	Human string
	SQL   string
	Steps []Step
}

// Step is one statement of the plan.
type Step struct {
	SQL       string `json:"sql"`
	Type      string `json:"type,omitempty"`
	Operation string `json:"operation,omitempty"`
	Path      string `json:"path,omitempty"`
}

// Error is a pgschema failure; Log is its output.
type Error struct {
	Op  string
	Err error
	Log string
}

func (e *Error) Error() string { return fmt.Sprintf("pgschema %s: %v", e.Op, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

// Plan writes a plan for the bundle in dir (entry relative to it) against target,
// building the desired state in planDB.
// pgschema reads pgschema.toml from dir.
func (r *Runner) Plan(ctx context.Context, dir, entry string, target, planDB config.Postgres) (*Plan, error) {
	if err := os.MkdirAll(filepath.Join(dir, ".pgschema"), 0o755); err != nil {
		return nil, err
	}
	args := append([]string{"plan", "--file", entry, "--no-color",
		"--output-json", planJSON, "--output-human", planHuman, "--output-sql", planSQL},
		targetArgs(target)...)
	args = append(args,
		"--plan-host", planDB.Host,
		"--plan-port", strconv.Itoa(planDB.Port),
		"--plan-db", planDB.Database,
		"--plan-user", planDB.User,
		"--plan-sslmode", planDB.SSLMode,
	)
	if _, err := r.run(ctx, "plan", dir, args, target.Password, planDB.Password); err != nil {
		return nil, err
	}

	raw, err := os.ReadFile(filepath.Join(dir, planJSON))
	if err != nil {
		return nil, fmt.Errorf("pgschema plan: %w", err)
	}
	var doc struct {
		Groups []struct {
			Steps []Step `json:"steps"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("pgschema plan: decode plan.json: %w", err)
	}
	p := &Plan{Path: filepath.Join(dir, planJSON)}
	for _, g := range doc.Groups {
		p.Steps = append(p.Steps, g.Steps...)
	}
	human, _ := os.ReadFile(filepath.Join(dir, planHuman))
	sql, _ := os.ReadFile(filepath.Join(dir, planSQL))
	p.Human, p.SQL = string(human), strings.TrimSpace(string(sql))
	return p, nil
}

// Apply applies a plan written by Plan. pgschema first checks that the live
// schema still matches the fingerprint the plan was made from.
func (r *Runner) Apply(ctx context.Context, dir string, p *Plan, target config.Postgres, lockTimeout string) (string, error) {
	args := append([]string{"apply", "--plan", p.Path, "--auto-approve", "--no-color",
		"--lock-timeout", lockTimeout, "--application-name", "schema-controller"},
		targetArgs(target)...)
	return r.run(ctx, "apply", dir, args, target.Password, "")
}

// Version returns pgschema's version.
func (r *Runner) Version(ctx context.Context) (string, error) {
	out, err := r.run(ctx, "version", os.TempDir(), []string{"--version"}, "", "")
	return strings.TrimSpace(out), err
}

func targetArgs(t config.Postgres) []string {
	return []string{
		"--host", t.Host,
		"--port", strconv.Itoa(t.Port),
		"--db", t.Database,
		"--user", t.User,
		"--sslmode", t.SSLMode,
		"--schema", "public",
	}
}

// run executes pgschema with only the environment it needs: passwords go in
// env vars so they never show in a process list.
func (r *Runner) run(ctx context.Context, op, dir string, args []string, password, planPassword string) (string, error) {
	cmd := exec.CommandContext(ctx, r.Bin, args...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + os.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin"}
	if password != "" {
		cmd.Env = append(cmd.Env, "PGPASSWORD="+password)
	}
	if planPassword != "" {
		cmd.Env = append(cmd.Env, "PGSCHEMA_PLAN_PASSWORD="+planPassword)
	}
	var out bytes.Buffer
	cmd.Stdout = &limited{w: &out, n: maxLog}
	cmd.Stderr = cmd.Stdout
	err := cmd.Run()
	log := strings.TrimSpace(out.String())
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return log, &Error{Op: op, Err: err, Log: log}
	}
	return log, nil
}

// limited keeps the first n bytes of the output and drops the rest.
type limited struct {
	w *bytes.Buffer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.n - l.w.Len(); room > 0 {
		if len(p) > room {
			l.w.Write(p[:room])
			l.w.WriteString("\n... (output truncated)")
		} else {
			l.w.Write(p)
		}
	}
	return len(p), nil
}

var (
	dropWord   = regexp.MustCompile(`(?i)(^|\s)DROP\s`)
	revokeWord = regexp.MustCompile(`(?i)(^|\s)REVOKE\s`)
	fromPublic = regexp.MustCompile(`(?i)FROM\s+PUBLIC\s*;?\s*$`)
)

// Destructive returns the statements that drop objects or revoke privileges
// from a real role. pgschema drops whatever the files no longer list, and
// revokes grants they no longer make, which would lock the app's role out.
// A REVOKE ... FROM PUBLIC (hiding a new function from other roles) is fine.
func (p *Plan) Destructive() []string {
	var out []string
	for _, s := range p.Steps {
		for _, line := range strings.Split(s.SQL, "\n") {
			if dropWord.MatchString(line) || (revokeWord.MatchString(line) && !fromPublic.MatchString(line)) {
				out = append(out, strings.TrimSpace(s.SQL))
				break
			}
		}
	}
	return out
}
