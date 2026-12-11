// Package middleware holds the HTTP middleware.
package middleware

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

const scope = "github.com/nifty-bytes/schema-controller/http"

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Observe wraps the mux: it starts a server span per request (continuing any
// incoming W3C trace context), records http.server.request.duration and
// http.server.active_requests, logs the request and recovers panics.
//
// It must wrap the ServeMux itself so that r.Pattern (the matched route) is
// known once the mux returns; the span is renamed to "METHOD route" then.
func Observe(next http.Handler, log *slog.Logger) http.Handler {
	tracer := otel.Tracer(scope)
	meter := otel.Meter(scope)
	duration, _ := meter.Float64Histogram("http.server.request.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of inbound HTTP requests."),
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10),
	)
	active, _ := meter.Int64UpDownCounter("http.server.active_requests",
		metric.WithDescription("Inbound HTTP requests in flight."))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := tracer.Start(ctx, r.Method,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				semconv.HTTPRequestMethodKey.String(r.Method),
				semconv.URLPath(r.URL.Path),
				attribute.String("user_agent.original", r.UserAgent()),
			),
		)
		defer span.End()

		methodAttr := semconv.HTTPRequestMethodKey.String(r.Method)
		active.Add(ctx, 1, metric.WithAttributes(methodAttr))
		defer active.Add(ctx, -1, metric.WithAttributes(methodAttr))

		rec := &statusRecorder{ResponseWriter: w}
		start := time.Now()
		r = r.WithContext(ctx)

		defer func() {
			if p := recover(); p != nil {
				err := fmt.Errorf("panic: %v", p)
				span.RecordError(err)
				log.ErrorContext(ctx, "handler panic", "err", err, "path", r.URL.Path)
				if rec.status == 0 {
					rec.WriteHeader(http.StatusInternalServerError)
				}
			}
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			route := r.Pattern
			if route == "" {
				route = "unmatched"
			}
			span.SetName(route)
			span.SetAttributes(semconv.HTTPRoute(route), semconv.HTTPResponseStatusCode(status))
			if status >= 500 {
				span.SetStatus(codes.Error, http.StatusText(status))
			}
			elapsed := time.Since(start)
			duration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(
				methodAttr, semconv.HTTPRoute(route), semconv.HTTPResponseStatusCode(status),
			))
			level := slog.LevelInfo
			if route == "GET /healthz" || route == "GET /readyz" {
				level = slog.LevelDebug
			}
			log.Log(ctx, level, "request", "method", r.Method, "route", route, "path", r.URL.Path,
				"status", status, "duration_ms", elapsed.Milliseconds())
		}()

		next.ServeHTTP(rec, r)
	})
}
