package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// TracerName is the instrumentation scope of factory's own spans.
const TracerName = "github.com/autobutler-org/factory"

// The environment variables that turn trace export on. Either names where
// OTLP over HTTP sends spans; the exporter reads the rest of the OTEL_*
// settings itself.
const (
	EndpointEnv       = "OTEL_EXPORTER_OTLP_ENDPOINT"
	TracesEndpointEnv = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
)

// Tracing is a tracer provider and the propagator that carries its context
// between processes. Pass it down; nothing here sets the OpenTelemetry
// globals.
type Tracing struct {
	Provider   trace.TracerProvider
	Propagator propagation.TextMapPropagator
	shutdown   func(context.Context) error
}

// NoTracing records no spans and exports nothing. It still propagates a
// trace context it is handed, so a process without export does not break
// the trace of the processes around it.
func NoTracing() Tracing {
	return Tracing{Provider: noop.NewTracerProvider(), Propagator: propagation.TraceContext{}}
}

// NewTracing exports spans over OTLP/HTTP when OTEL_EXPORTER_OTLP_ENDPOINT
// (or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) is set, as service at version.
// Without either it is NoTracing: no exporter, no connection, no warning.
// The exporter connects only when it first sends spans.
func NewTracing(ctx context.Context, service, version string) (Tracing, error) {
	if os.Getenv(EndpointEnv) == "" && os.Getenv(TracesEndpointEnv) == "" {
		return NoTracing(), nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return Tracing{}, fmt.Errorf("create the OTLP trace exporter from %s: %w", EndpointEnv, err)
	}
	res, err := serviceResource(service, version)
	if err != nil {
		return Tracing{}, err
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res))
	return Tracing{Provider: provider, Propagator: propagation.TraceContext{}, shutdown: provider.Shutdown}, nil
}

// Shutdown sends the spans still buffered and stops the exporter. It does
// nothing without one.
func (t Tracing) Shutdown(ctx context.Context) error {
	if t.shutdown == nil {
		return nil
	}
	return t.shutdown(ctx)
}

func serviceResource(service, version string) (*resource.Resource, error) {
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		attribute.String("service.name", service), attribute.String("service.version", version),
	))
	if err != nil {
		return nil, fmt.Errorf("describe the service: %w", err)
	}
	return res, nil
}

// LogHandler adds trace_id and span_id to every record logged with a
// context that holds a span context, so a log line leads to its trace.
func LogHandler(next slog.Handler) slog.Handler { return logHandler{next} }

type logHandler struct{ slog.Handler }

func (h logHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r = r.Clone()
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.Handler.Handle(ctx, r)
}

func (h logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return logHandler{h.Handler.WithAttrs(attrs)}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{h.Handler.WithGroup(name)}
}
