// Package metrics holds the controller's domain metrics. They are created on the
// global meter provider, so they are no-ops when telemetry is disabled.
package metrics

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const scope = "github.com/nifty-bytes/schema-controller"

// Metrics are the controller's domain instruments.
type Metrics struct {
	runs         metric.Int64Counter
	steps        metric.Int64Counter
	duration     metric.Float64Histogram
	authFailures metric.Int64Counter
	locks        metric.Int64Counter
}

var (
	instance *Metrics
	once     sync.Once
)

// Get returns the process-wide metrics, creating the instruments on first use.
// Call it after the meter provider is installed.
func Get() *Metrics {
	once.Do(func() {
		m := otel.Meter(scope)
		instance = &Metrics{}
		instance.runs, _ = m.Int64Counter("schema.runs",
			metric.WithDescription("Schema plans and applies by app, operation (plan, apply) and status."))
		instance.steps, _ = m.Int64Counter("schema.plan.steps",
			metric.WithDescription("Statements in applied plans, by app and operation (create, alter, drop, ...)."))
		instance.duration, _ = m.Float64Histogram("schema.run.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Time to plan, or to plan and apply, one schema."),
			metric.WithExplicitBucketBoundaries(0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600))
		instance.authFailures, _ = m.Int64Counter("schema.auth.failures",
			metric.WithDescription("Rejected API authentications by reason."))
		instance.locks, _ = m.Int64Counter("schema.locks",
			metric.WithDescription("Lock and unlock requests by app and operation."))
	})
	return instance
}

// Run records one plan or apply.
func (m *Metrics) Run(ctx context.Context, op, app, status string, seconds float64) {
	attrs := metric.WithAttributes(
		attribute.String("operation", op),
		attribute.String("app", app),
		attribute.String("status", status),
	)
	m.runs.Add(ctx, 1, attrs)
	m.duration.Record(ctx, seconds, attrs)
}

// Steps records the statements of an applied plan by operation.
func (m *Metrics) Steps(ctx context.Context, app string, byOperation map[string]int) {
	for op, n := range byOperation {
		m.steps.Add(ctx, int64(n), metric.WithAttributes(
			attribute.String("app", app), attribute.String("operation", op)))
	}
}

// AuthFailure records a rejected authentication.
func (m *Metrics) AuthFailure(ctx context.Context, reason string) {
	m.authFailures.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
}

// Lock records a lock or unlock.
func (m *Metrics) Lock(ctx context.Context, app, op string) {
	m.locks.Add(ctx, 1, metric.WithAttributes(attribute.String("app", app), attribute.String("operation", op)))
}
