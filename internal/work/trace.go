package work

import (
	"context"
	"errors"
	"fmt"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// One trace per attempt at a work item (docs/observability.md). An attempt
// starts when the item is taken: planned (a graph, worked step by step by
// cluster workers) or claimed whole (#12). That moment is the trace's root
// span, "claim", which ends at once; its trace ID and W3C traceparent go on
// the planned or claimed event. Each step claim is a "claim_step" span under
// it, and its context is handed to the worker in the claim, so the worker's
// spans, and the server's spans for the worker's later calls, join the
// trace. The stored context is always W3C trace context, whatever
// propagator the server runs with, since it is data, not a header.

// WithTracer returns a copy of s whose spans go to tracer. Without it s
// records none.
func (s *Service) WithTracer(tracer trace.Tracer) *Service {
	out := *s
	out.tracer = tracer
	return &out
}

func noTracer() trace.Tracer { return noop.NewTracerProvider().Tracer("") }

// startAttempt records the root span of a new attempt at item and returns
// the payload fields that store it: trace_id and traceparent, or none when
// tracing is off. The span links to the request that started the attempt.
func (s *Service) startAttempt(ctx context.Context, itemID string) map[string]any {
	_, span := s.tracer.Start(ctx, "claim", trace.WithNewRoot(), trace.WithLinks(trace.LinkFromContext(ctx)),
		trace.WithAttributes(attribute.String("factory.work_item.id", itemID)))
	defer span.End()
	if !span.IsRecording() {
		return map[string]any{}
	}
	return tracePayload(trace.ContextWithSpan(ctx, span))
}

// tracePayload is the trace of the span in ctx as event payload fields.
func tracePayload(ctx context.Context) map[string]any {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return map[string]any{}
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return map[string]any{"trace_id": sc.TraceID().String(), "traceparent": carrier.Get("traceparent")}
}

// stepSpan records the claim_step span of a step claim under its graph's
// attempt and returns the context to hand the worker, which is empty when
// tracing is off or the graph was planned without it.
func (s *Service) stepSpan(ctx context.Context, q *db.Queries, step db.WorkStep, itemID, workerID string) (map[string]string, error) {
	traceparent, err := q.GraphTraceparent(ctx, db.GraphTraceparentParams{WorkItemID: itemID, GraphID: step.GraphID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("read the graph's trace: %w", err)
	}
	parent := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{"traceparent": traceparent}))
	if !parent.IsValid() {
		return map[string]string{}, nil
	}
	spanCtx, span := s.tracer.Start(trace.ContextWithRemoteSpanContext(context.Background(), parent), "claim_step",
		trace.WithLinks(trace.LinkFromContext(ctx)), trace.WithAttributes(
			attribute.String("factory.work_item.id", itemID), attribute.String("factory.step.key", step.Key),
			attribute.String("factory.step.kind", step.Kind), attribute.String("factory.worker.id", workerID)))
	defer span.End()
	carrier := propagation.MapCarrier{}
	if span.IsRecording() {
		propagation.TraceContext{}.Inject(spanCtx, carrier)
	}
	return carrier, nil
}
