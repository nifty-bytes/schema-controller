// Command service runs schema-controller: an in-cluster API that plans and
// applies each app's declarative database schema (pgschema) when CI deploys it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nifty-bytes/schema-controller/internal/config"
	apihttp "github.com/nifty-bytes/schema-controller/internal/http"
	"github.com/nifty-bytes/schema-controller/internal/http/controllers"
	"github.com/nifty-bytes/schema-controller/internal/http/middleware"
	"github.com/nifty-bytes/schema-controller/internal/kube"
	"github.com/nifty-bytes/schema-controller/internal/logger"
	"github.com/nifty-bytes/schema-controller/internal/oidc"
	"github.com/nifty-bytes/schema-controller/internal/owners"
	"github.com/nifty-bytes/schema-controller/internal/pgschema"
	"github.com/nifty-bytes/schema-controller/internal/postgres"
	"github.com/nifty-bytes/schema-controller/internal/repositories"
	"github.com/nifty-bytes/schema-controller/internal/s3"
	"github.com/nifty-bytes/schema-controller/internal/services"
	"github.com/nifty-bytes/schema-controller/internal/tracer"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(version)
	if err != nil {
		return err
	}
	log := logger.New(cfg.LogLevel)
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTelemetry, err := tracer.Setup(ctx, cfg.OtelEnabled, cfg.OtelServiceName, version)
	if err != nil {
		return err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTelemetry(c); err != nil {
			log.Error("telemetry shutdown", "err", err)
		}
	}()

	runner := &pgschema.Runner{Bin: cfg.PgschemaBin}
	pgv, err := runner.Version(ctx)
	if err != nil {
		return fmt.Errorf("pgschema not usable at %s: %w", cfg.PgschemaBin, err)
	}

	bucket, err := s3.New(cfg.S3Endpoint, cfg.S3Region, cfg.S3Bucket, cfg.S3AccessKey, cfg.S3SecretKey,
		tracer.NewTransport(nil, "s3"))
	if err != nil {
		return err
	}
	store := repositories.NewSchemas(bucket, cfg.S3Prefix)

	var secrets services.SecretReader
	var reviewer middleware.TokenReviewer
	if cfg.KubeDisabled {
		log.Warn("KUBE_DISABLED is set: database secrets are read from SECRETS_DIR, and Kubernetes tokens are not accepted",
			"dir", cfg.SecretsDir)
		secrets = kube.FileSecrets{Dir: cfg.SecretsDir}
	} else {
		kc, err := kube.NewInCluster(func(rt http.RoundTripper) http.RoundTripper { return tracer.NewTransport(rt, "kubernetes") })
		if err != nil {
			return err
		}
		secrets, reviewer = kc, kc
	}

	var own services.OwnerLookup
	if cfg.AppVersionsURL != "" {
		own = &owners.Client{
			BaseURL: cfg.AppVersionsURL,
			HTTP:    &http.Client{Transport: tracer.NewTransport(nil, "app-versions-controller"), Timeout: 15 * time.Second},
		}
	} else {
		log.Warn("APP_VERSIONS_URL is not set: any allowed repository may change any app's schema")
	}

	db := &postgres.Ops{PlanDB: cfg.PlanDB}
	svc := services.NewSchemas(cfg, store, secrets, own, runner, db, log)

	auth := &middleware.Authenticator{
		GitHub: &oidc.Verifier{
			Issuer:        cfg.OIDCIssuer,
			Audience:      cfg.OIDCAudience,
			AllowedOwners: cfg.AllowedOwners,
			AllowedRefs:   cfg.AllowedRefs,
			HTTP:          &http.Client{Transport: tracer.NewTransport(nil, "github"), Timeout: 15 * time.Second},
		},
		Kube:                 reviewer,
		AdminRepositories:    cfg.AdminRepositories,
		AdminServiceAccounts: cfg.AdminServiceAccounts,
		Log:                  log,
	}

	var ready atomic.Bool
	handler := apihttp.Routes(
		&controllers.Schemas{Service: svc, Log: log},
		&controllers.Health{Version: version, Ready: &ready},
		auth, log,
	)
	srv := apihttp.NewServer(cfg.ListenAddr, handler, cfg.ApplyTimeout)

	go waitForPlanDB(ctx, db, &ready, log)

	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.ListenAddr, "version", version, "pgschema", pgv,
			"plan_db", cfg.PlanDB.Host+"/"+cfg.PlanDB.Database)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
		close(errc)
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	// Give a running apply time to finish (terminationGracePeriodSeconds must cover it).
	c, cancel := context.WithTimeout(context.Background(), cfg.ApplyTimeout)
	defer cancel()
	return srv.Shutdown(c)
}

// waitForPlanDB marks the pod ready once the plan database answers.
func waitForPlanDB(ctx context.Context, db *postgres.Ops, ready *atomic.Bool, log *slog.Logger) {
	backoff := time.Second
	for {
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := db.Ping(c)
		cancel()
		if err == nil {
			ready.Store(true)
			log.Info("plan database reachable")
			return
		}
		log.Error("plan database not reachable", "err", err, "retry_in", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}
