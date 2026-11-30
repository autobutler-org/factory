package work_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/autobutler-org/factory/internal/work"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// payloadTrace is the trace_id an item's first event of type typ carries.
func payloadTrace(t *testing.T, svc *work.Service, itemID, typ string) string {
	t.Helper()
	events, err := svc.Events(context.Background(), itemID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type != typ {
			continue
		}
		var p struct {
			TraceID string `json:"trace_id"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		return p.TraceID
	}
	t.Fatalf("no %s event", typ)
	return ""
}

func spansByName(spans tracetest.SpanStubs) map[string]tracetest.SpanStub {
	out := map[string]tracetest.SpanStub{}
	for _, s := range spans {
		out[s.Name] = s
	}
	return out
}

func TestAnAttemptIsOneTrace(t *testing.T) {
	ctx := context.Background()
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	base, _ := newService(t)
	svc := base.WithTracer(provider.Tracer("test"))
	w := register(t, svc, "sandbox")
	item := mustCreate(t, svc, work.NewItem{Title: "t", Repos: []string{"o/a"}})

	claim := mustClaim(t, svc, w.ID, "o/a/workspace")
	spans := spansByName(exporter.GetSpans())
	root, step := spans["claim"], spans["claim_step"]
	if root.Parent.IsValid() || !root.SpanContext.IsValid() {
		t.Fatalf("claim span %+v, want a root span", root.SpanContext)
	}
	traceID := root.SpanContext.TraceID()
	if step.SpanContext.TraceID() != traceID || step.Parent.SpanID() != root.SpanContext.SpanID() {
		t.Errorf("claim_step is not under the claim span: %v under %v", step.SpanContext, step.Parent)
	}
	if got := payloadTrace(t, svc, item.ID, work.EventPlanned); got != traceID.String() {
		t.Errorf("planned event trace_id %q, want %s", got, traceID)
	}
	if got := payloadTrace(t, svc, item.ID, work.EventStepClaimed); got != traceID.String() {
		t.Errorf("step_claimed event trace_id %q, want %s", got, traceID)
	}

	// The worker continues the context it was handed; the result joins it.
	handed := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier(claim.Trace)))
	if handed.SpanID() != step.SpanContext.SpanID() {
		t.Fatalf("the claim hands over %v, want the claim_step span %v", handed, step.SpanContext)
	}
	workerCtx, workerSpan := provider.Tracer("worker").Start(trace.ContextWithRemoteSpanContext(ctx, handed), "workspace")
	if _, err := svc.ReportStepResult(workerCtx, claim.Step.ID, w.ID, work.StepResult{Outcome: work.StepSucceeded}); err != nil {
		t.Fatal(err)
	}
	workerSpan.End()
	if result := spansByName(exporter.GetSpans())["result"]; result.SpanContext.TraceID() != traceID {
		t.Errorf("result span in trace %s, want %s", result.SpanContext.TraceID(), traceID)
	}

	// A local claim is an attempt of its own.
	local, err := svc.RegisterWorker(ctx, work.WorkerInput{Name: "laptop", Kind: work.WorkerLocal})
	if err != nil {
		t.Fatal(err)
	}
	other := mustCreate(t, svc, work.NewItem{Title: "local"})
	if _, err := svc.Claim(ctx, other.ID, local.ID); err != nil {
		t.Fatal(err)
	}
	if got := payloadTrace(t, svc, other.ID, work.EventClaimed); got == "" || got == traceID.String() {
		t.Errorf("claimed event trace_id %q, want a new trace", got)
	}
}

func TestNoTracerStoresNoTrace(t *testing.T) {
	svc, _ := newService(t)
	w := register(t, svc, "sandbox")
	item := mustCreate(t, svc, work.NewItem{Title: "t", Repos: []string{"o/a"}})
	claim := mustClaim(t, svc, w.ID, "o/a/workspace")
	if len(claim.Trace) != 0 {
		t.Errorf("claim trace %v, want none", claim.Trace)
	}
	if got := payloadTrace(t, svc, item.ID, work.EventPlanned); got != "" {
		t.Errorf("planned event trace_id %q, want none", got)
	}
}
