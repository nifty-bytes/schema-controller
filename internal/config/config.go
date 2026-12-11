// Package config loads the controller configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Postgres is one connection target.
type Postgres struct {
	Host     string
	Port     int
	Database string
	User     string
	Password string
	SSLMode  string
}

// Config holds all runtime settings.
type Config struct {
	ListenAddr string
	LogLevel   string
	Version    string

	S3Endpoint  string
	S3Region    string
	S3Bucket    string
	S3Prefix    string
	S3AccessKey string
	S3SecretKey string

	// KubeDisabled reads database secrets from SecretsDir instead of the
	// Kubernetes API, and turns off Kubernetes token auth (local development).
	KubeDisabled bool
	SecretsDir   string

	// AppVersionsURL is app-versions-controller's base URL, asked which
	// repository owns an app. Empty turns the ownership check off.
	AppVersionsURL string

	OIDCIssuer           string
	OIDCAudience         string
	AllowedOwners        []string
	AllowedRefs          []string
	AdminRepositories    []string
	AdminServiceAccounts []string

	// PgschemaBin is the pgschema executable.
	PgschemaBin string
	// PlanDB is the scratch PostgreSQL (with TimescaleDB) pgschema plans in.
	// Its user needs CREATEROLE and CREATE on the database (a superuser is simplest).
	PlanDB Postgres
	// SSLMode is used for connections to app databases.
	SSLMode string

	// DefaultLockTimeout applies when a blueprint sets none.
	DefaultLockTimeout string
	// ApplyTimeout bounds one plan or apply request.
	ApplyTimeout time.Duration
	// MaxBundleBytes caps the compressed bundle; MaxExtractedBytes the files in it.
	MaxBundleBytes    int64
	MaxExtractedBytes int64

	OtelEnabled     bool
	OtelServiceName string
}

// Load reads the configuration from the environment.
func Load(version string) (*Config, error) {
	c := &Config{
		ListenAddr: env("LISTEN_ADDR", ":8080"),
		LogLevel:   env("LOG_LEVEL", "info"),
		Version:    version,

		S3Endpoint:  env("S3_ENDPOINT", ""),
		S3Region:    env("S3_REGION", "us-east-1"),
		S3Bucket:    env("S3_BUCKET", "app-schemas"),
		S3Prefix:    env("S3_PREFIX", ""),
		S3AccessKey: env("S3_ACCESS_KEY_ID", os.Getenv("AWS_ACCESS_KEY_ID")),
		S3SecretKey: env("S3_SECRET_ACCESS_KEY", os.Getenv("AWS_SECRET_ACCESS_KEY")),

		SecretsDir: env("SECRETS_DIR", ""),

		AppVersionsURL: strings.TrimSuffix(env("APP_VERSIONS_URL", ""), "/"),

		OIDCIssuer:           env("OIDC_ISSUER", "https://token.actions.githubusercontent.com"),
		OIDCAudience:         env("OIDC_AUDIENCE", "schema-controller"),
		AllowedOwners:        list("ALLOWED_OWNERS"),
		AllowedRefs:          list("ALLOWED_REFS"),
		AdminRepositories:    list("ADMIN_REPOSITORIES"),
		AdminServiceAccounts: list("ADMIN_SERVICE_ACCOUNTS"),

		PgschemaBin: env("PGSCHEMA_BIN", "pgschema"),
		PlanDB: Postgres{
			Host:     env("PLAN_DB_HOST", ""),
			Database: env("PLAN_DB_NAME", "pgschema_plan"),
			User:     env("PLAN_DB_USER", "postgres"),
			Password: env("PLAN_DB_PASSWORD", ""),
			SSLMode:  env("PLAN_DB_SSLMODE", "prefer"),
		},
		SSLMode: env("DB_SSLMODE", "prefer"),

		DefaultLockTimeout: env("LOCK_TIMEOUT", "30s"),

		OtelServiceName: env("OTEL_SERVICE_NAME", "schema-controller"),
	}

	var err error
	if c.PlanDB.Port, err = intEnv("PLAN_DB_PORT", 5432); err != nil {
		return nil, err
	}
	if c.KubeDisabled, err = boolEnv("KUBE_DISABLED", false); err != nil {
		return nil, err
	}
	if c.OtelEnabled, err = boolEnv("OTEL_ENABLED", false); err != nil {
		return nil, err
	}
	if c.ApplyTimeout, err = durationEnv("APPLY_TIMEOUT", 10*time.Minute); err != nil {
		return nil, err
	}
	n, err := intEnv("MAX_BUNDLE_BYTES", 1<<20)
	if err != nil {
		return nil, err
	}
	c.MaxBundleBytes = int64(n)
	if n, err = intEnv("MAX_EXTRACTED_BYTES", 8<<20); err != nil {
		return nil, err
	}
	c.MaxExtractedBytes = int64(n)
	if _, err := time.ParseDuration(c.DefaultLockTimeout); err != nil {
		return nil, fmt.Errorf("LOCK_TIMEOUT: %w", err)
	}

	if c.S3Endpoint == "" {
		return nil, fmt.Errorf("S3_ENDPOINT is required")
	}
	if c.S3AccessKey == "" || c.S3SecretKey == "" {
		return nil, fmt.Errorf("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY are required")
	}
	if len(c.AllowedOwners) == 0 {
		return nil, fmt.Errorf("ALLOWED_OWNERS is required")
	}
	if c.PlanDB.Host == "" {
		return nil, fmt.Errorf("PLAN_DB_HOST is required")
	}
	if c.KubeDisabled && c.SecretsDir == "" {
		return nil, fmt.Errorf("SECRETS_DIR is required when KUBE_DISABLED is set")
	}
	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func list(key string) []string {
	var out []string
	for _, p := range strings.Split(os.Getenv(key), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func intEnv(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func boolEnv(key string, def bool) (bool, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %w", key, err)
	}
	return b, nil
}

func durationEnv(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}
