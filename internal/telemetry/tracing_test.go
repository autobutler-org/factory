package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestNewTracing(t *testing.T) {
	t.Run("off without an endpoint", func(t *testing.T) {
		t.Setenv(EndpointEnv, "")
		t.Setenv(TracesEndpointEnv, "")
		tracing, err := NewTracing(context.Background(), "factory", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := tracing.Provider.(noop.TracerProvider); !ok {
			t.Errorf("provider is %T, want the no-op provider", tracing.Provider)
		}
		if err := tracing.Shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	for _, env := range []string{EndpointEnv, TracesEndpointEnv} {
		t.Run("on with "+env, func(t *testing.T) {
			t.Setenv(EndpointEnv, "")
			t.Setenv(TracesEndpointEnv, "")
			// Nothing listens here; nothing is sent, since no span is made.
			t.Setenv(env, "http://127.0.0.1:1")
			tracing, err := NewTracing(context.Background(), "factory", "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := tracing.Provider.(*sdktrace.TracerProvider); !ok {
				t.Errorf("provider is %T, want the SDK's", tracing.Provider)
			}
			if err := tracing.Shutdown(context.Background()); err != nil {
				t.Errorf("shutdown: %v", err)
			}
		})
	}
}

func TestLogHandlerAddsTheTraceID(t *testing.T) {
	provider := sdktrace.NewTracerProvider()
	ctx, span := provider.Tracer("test").Start(context.Background(), "s")
	defer span.End()
	var buf bytes.Buffer
	logger := slog.New(LogHandler(slog.NewJSONHandler(&buf, nil))).With("worker_id", "w")

	logger.InfoContext(ctx, "traced")
	logger.Info("untraced")
	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("%d lines: %s", len(lines), buf.String())
	}
	var traced, untraced map[string]any
	if err := json.Unmarshal(lines[0], &traced); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(lines[1], &untraced); err != nil {
		t.Fatal(err)
	}
	if traced["trace_id"] != span.SpanContext().TraceID().String() || traced["span_id"] != span.SpanContext().SpanID().String() || traced["worker_id"] != "w" {
		t.Errorf("traced line %v, want the span's trace_id and span_id and worker_id", traced)
	}
	if _, ok := untraced["trace_id"]; ok {
		t.Errorf("untraced line %v has a trace_id", untraced)
	}
}

func TestHandlerContinuesTheCallersTrace(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	tel, err := New("test", Tracing{Provider: provider, Propagator: propagation.TraceContext{}})
	if err != nil {
		t.Fatal(err)
	}
	caller, span := provider.Tracer("caller").Start(context.Background(), "step")
	span.End()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/steps/x/result", nil)
	propagation.TraceContext{}.Inject(caller, propagation.HeaderCarrier(req.Header))
	var inner trace.SpanContext
	tel.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		inner = trace.SpanContextFromContext(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), req)

	if inner.TraceID() != span.SpanContext().TraceID() {
		t.Errorf("the handler ran in trace %s, want the caller's %s", inner.TraceID(), span.SpanContext().TraceID())
	}
	for _, s := range exporter.GetSpans() {
		if s.SpanContext.SpanID() == inner.SpanID() && (s.Name != http.MethodPost || s.Parent.SpanID() != span.SpanContext().SpanID()) {
			t.Errorf("server span %q under %v, want POST under the caller's span", s.Name, s.Parent.SpanID())
		}
	}
}
