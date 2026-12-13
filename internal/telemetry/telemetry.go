// Package telemetry is factory's OpenTelemetry setup. For the server: a
// meter provider exported in the Prometheus format at /metrics (either on
// the main handler via Handler or on a separate listener via MetricsHandler
// and Instrument), HTTP server
// metrics and spans for every other request, and the work metrics of the
// catalog in docs/observability.md. For the server and the worker: tracing
// (NewTracing), exported over OTLP only when OTEL_EXPORTER_OTLP_ENDPOINT is
// set, and a slog handler that puts the trace ID on log lines.
//
// The work gauges and the database pool's metrics are read from the database
// and the pool at each scrape. The work counters and histograms are derived
// from work_events: Work.Follow reads the events committed since its last
// pass and records them, so a metric counts only what was committed. The
// package writes nothing to the database and changes no state; it does not
// listen or decide who may scrape (cmd/factory serves its handler), and it
// sets no OpenTelemetry globals: the tracer provider and propagator are
// passed down. Which spans make up a work item's trace is internal/work's
// and internal/worker's (docs/observability.md).
package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/work"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

const (
	meterName = "github.com/autobutler-org/factory"
	// followInterval is how often Follow reads new events.
	followInterval = 15 * time.Second
	// settle is how old an event must be before Follow reads it.
	//
	// ponytail: work_events ids are handed out at insert, so a transaction
	// that commits after a later one would leave an id behind the cursor.
	// Waiting 10s covers every transaction the server runs today; a
	// transaction held open longer loses its events from the metrics.
	settle = 10 * time.Second
	// batch is how many events one query reads.
	batch = 500
)

// Telemetry is the server's meter provider, the handler that serves it, and
// the tracing its HTTP spans go to.
type Telemetry struct {
	provider             *sdkmetric.MeterProvider
	scrape               http.Handler
	tracing              Tracing
	previewProxyRequests metric.Int64Counter
}

// New returns a meter provider whose metrics are served by Handler at
// /metrics, as the service factory at version. Handler's HTTP spans go to
// tracing.
func New(version string, tracing Tracing) (*Telemetry, error) {
	registry := prometheus.NewRegistry()
	exporter, err := otelprom.New(
		otelprom.WithRegisterer(registry),
		otelprom.WithTranslationStrategy(otlptranslator.UnderscoreEscapingWithSuffixes),
	)
	if err != nil {
		return nil, fmt.Errorf("create the Prometheus exporter: %w", err)
	}
	res, err := serviceResource("factory", version)
	if err != nil {
		return nil, err
	}
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter), sdkmetric.WithResource(res))
	previewProxyRequests, err := provider.Meter(meterName).Int64Counter(
		"factory.preview.proxy.requests",
		metric.WithUnit("{request}"),
		metric.WithDescription("HTTP requests proxied to live previews, by status class."),
	)
	if err != nil {
		return nil, fmt.Errorf("create preview proxy counter: %w", err)
	}
	return &Telemetry{
		provider:             provider,
		scrape:               promhttp.HandlerFor(registry, promhttp.HandlerOpts{}),
		tracing:              tracing,
		previewProxyRequests: previewProxyRequests,
	}, nil
}

// RecordPreviewProxyRequest counts one HTTP request proxied to a live preview
// pod, tagged by its status class ("1xx", "2xx", "3xx", "4xx", "5xx").
func (t *Telemetry) RecordPreviewProxyRequest(ctx context.Context, statusClass string) {
	if t == nil || t.previewProxyRequests == nil {
		return
	}
	t.previewProxyRequests.Add(ctx, 1, metric.WithAttributes(attribute.String("status_class", statusClass)))
}

// MetricsHandler serves the Prometheus metrics registry with no credential
// and no HTTP instrumentation. Serve it on a separate listener when
// --metrics-addr is set.
func (t *Telemetry) MetricsHandler() http.Handler { return t.scrape }

// Instrument wraps next with the OpenTelemetry HTTP server metrics and a
// tracing span named by the request method that continues the caller's trace
// context, without serving /metrics.
func (t *Telemetry) Instrument(next http.Handler) http.Handler {
	// A fixed server name keeps the Host header, which the client chooses,
	// out of the labels.
	return otelhttp.NewHandler(next, "factory", otelhttp.WithMeterProvider(t.provider), otelhttp.WithServerName("factory"),
		otelhttp.WithTracerProvider(t.tracing.Provider), otelhttp.WithPropagators(t.tracing.Propagator),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method }))
}

// Handler serves GET /metrics, with no credential, and sends every other
// request to next through Instrument.
func (t *Telemetry) Handler(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", t.MetricsHandler())
	mux.Handle("/", t.Instrument(next))
	return mux
}

// Shutdown stops the meter provider.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	return t.provider.Shutdown(ctx)
}

// Work is the work metrics of the catalog, read from pool.
type Work struct {
	pool               *pgxpool.Pool
	transitions        metric.Int64Counter
	timeInState        metric.Float64Histogram
	claimWait          metric.Float64Histogram
	attempts           metric.Int64Counter
	leaseExpirations   metric.Int64Counter
	stuckRevocations   metric.Int64Counter
	stageDuration      metric.Float64Histogram
	outputs            metric.Int64Counter
	previewStarted     metric.Int64Counter
	previewEnded       metric.Int64Counter
	previewTimeToReady metric.Float64Histogram
}

// Work creates the work instruments and registers the gauges, which query
// pool at each scrape: work items by state and source, workers by kind and
// state, and the pool's connections.
func (t *Telemetry) Work(pool *pgxpool.Pool) (*Work, error) {
	m := t.provider.Meter(meterName)
	w := &Work{pool: pool}
	var errs []error
	counter := func(name, unit, desc string) metric.Int64Counter {
		c, err := m.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(desc))
		errs = append(errs, err)
		return c
	}
	// Bucket bounds in seconds: seconds for a stage, up to days for an item
	// waiting in review.
	bounds := []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400, 28800, 86400, 172800, 604800}
	histogram := func(name, desc string) metric.Float64Histogram {
		h, err := m.Float64Histogram(name, metric.WithUnit("s"), metric.WithDescription(desc), metric.WithExplicitBucketBoundaries(bounds...))
		errs = append(errs, err)
		return h
	}
	gauge := func(name, unit, desc string) metric.Int64ObservableGauge {
		g, err := m.Int64ObservableGauge(name, metric.WithUnit(unit), metric.WithDescription(desc))
		errs = append(errs, err)
		return g
	}
	w.transitions = counter("factory.work.transitions", "{transition}", "Work item state changes.")
	w.timeInState = histogram("factory.work.time_in_state", "How long a work item was in a state, observed when it leaves it.")
	w.claimWait = histogram("factory.work.claim_wait", "How long a work item waited in ready before it was taken.")
	w.attempts = counter("factory.work.attempts", "{attempt}", "Attempts at a step or a whole item that ended, by outcome.")
	w.leaseExpirations = counter("factory.lease.expirations", "{lease}", "Claims whose lease ran out.")
	w.stuckRevocations = counter("factory.stuck.revocations", "{claim}", "Claims revoked for going without a stage report.")
	w.stageDuration = histogram("factory.worker.stage_duration", "From a worker's stage report to its next one, or to the end of the attempt.")
	w.outputs = counter("factory.work.outputs", "{output}", "Pull requests and commits recorded, and changes of their status.")
	w.previewStarted = counter("factory.preview.started", "{preview}", "Live previews started.")
	w.previewEnded = counter("factory.preview.ended", "{preview}", "Live previews that stopped or failed, by reason.")
	w.previewTimeToReady = histogram("factory.preview.time_to_ready", "How long a live preview took from starting to ready.")
	items := gauge("factory.work.items", "{item}", "Work items by state and source.")
	workers := gauge("factory.workers", "{worker}", "Registered workers by kind and state.")
	previews := gauge("factory.previews", "{preview}", "Active live previews by state.")
	oldest, err := m.Float64ObservableGauge("factory.work.oldest_age", metric.WithUnit("s"),
		metric.WithDescription("How long the item longest in a state has been in it; 0 when the state is empty."))
	errs = append(errs, err)
	connections := gauge("db.client.connection.count", "{connection}", "Database connections by state.")
	maxConnections := gauge("db.client.connection.max", "{connection}", "The most database connections the pool opens.")
	for _, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("create a work instrument: %w", err)
		}
	}
	pooled := attribute.String("db.client.connection.pool.name", "factory")
	_, err = m.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		stat := pool.Stat()
		o.ObserveInt64(connections, int64(stat.IdleConns()), metric.WithAttributes(pooled, attribute.String("db.client.connection.state", "idle")))
		o.ObserveInt64(connections, int64(stat.AcquiredConns()), metric.WithAttributes(pooled, attribute.String("db.client.connection.state", "used")))
		o.ObserveInt64(maxConnections, int64(stat.MaxConns()), metric.WithAttributes(pooled))
		return w.observeGauges(ctx, o, items, workers, previews, oldest)
	}, items, workers, previews, oldest, connections, maxConnections)
	if err != nil {
		return nil, fmt.Errorf("register the work gauges: %w", err)
	}
	return w, nil
}

// observeGauges reports every state for every source seen, the oldest item's
// age in every state, every worker kind and state, and active previews by
// state, zero included, so a series never vanishes when it empties.
func (w *Work) observeGauges(ctx context.Context, o metric.Observer, items, workers, previews metric.Int64ObservableGauge, oldest metric.Float64ObservableGauge) error {
	q := db.New(w.pool)
	itemRows, err := q.CountItemsBySourceAndState(ctx)
	if err != nil {
		return fmt.Errorf("count work items: %w", err)
	}
	type key struct{ a, b string }
	counts := map[key]int64{}
	sources := map[string]bool{}
	for _, r := range itemRows {
		counts[key{r.State, r.Source}] = r.Items
		sources[r.Source] = true
	}
	for source := range sources {
		for _, state := range work.States() {
			o.ObserveInt64(items, counts[key{state, source}], metric.WithAttributes(attribute.String("state", state), attribute.String("source", source)))
		}
	}
	ageRows, err := q.OldestItemAgeByState(ctx)
	if err != nil {
		return fmt.Errorf("read the oldest item in each state: %w", err)
	}
	ages := map[string]float64{}
	for _, r := range ageRows {
		ages[r.State] = r.Seconds
	}
	for _, state := range work.States() {
		o.ObserveFloat64(oldest, ages[state], metric.WithAttributes(attribute.String("state", state)))
	}
	workerRows, err := q.CountWorkersByKindAndState(ctx)
	if err != nil {
		return fmt.Errorf("count workers: %w", err)
	}
	clear(counts)
	for _, r := range workerRows {
		counts[key{r.Kind, r.State}] = r.Workers
	}
	for _, kind := range []string{work.WorkerCluster, work.WorkerLocal} {
		for _, state := range []string{work.WorkerActive, work.WorkerDraining, work.WorkerGone} {
			o.ObserveInt64(workers, counts[key{kind, state}], metric.WithAttributes(attribute.String("kind", kind), attribute.String("state", state)))
		}
	}
	previewRows, err := q.CountPreviewsByState(ctx)
	if err != nil {
		return fmt.Errorf("count previews: %w", err)
	}
	previewCounts := map[string]int64{}
	for _, r := range previewRows {
		previewCounts[r.State] = r.Previews
	}
	for _, state := range []string{work.PreviewStarting, work.PreviewReady} {
		o.ObserveInt64(previews, previewCounts[state], metric.WithAttributes(attribute.String("state", state)))
	}
	return nil
}

// Follow records the events committed from now on, every followInterval,
// until ctx ends. A failed pass is logged and retried on the next tick.
func (w *Work) Follow(ctx context.Context, logger *slog.Logger) {
	after, err := w.lastEventID(ctx)
	started := err == nil
	if err != nil && ctx.Err() == nil {
		logger.Error("metrics: read the last event", "err", err)
	}
	ticker := time.NewTicker(followInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !started {
			if after, err = w.lastEventID(ctx); err != nil {
				if ctx.Err() == nil {
					logger.Error("metrics: read the last event", "err", err)
				}
				continue
			}
			started = true
		}
		if after, err = w.catchUp(ctx, after, settle); err != nil && ctx.Err() == nil {
			logger.Error("metrics: record work events", "err", err)
		}
	}
}

func (w *Work) lastEventID(ctx context.Context) (int64, error) {
	id, err := db.New(w.pool).LastEventID(ctx)
	if err != nil {
		return 0, fmt.Errorf("read the last event id: %w", err)
	}
	return id, nil
}

// catchUp records every event after the cursor that is at least settleFor
// old and returns the new cursor, which is after on error.
func (w *Work) catchUp(ctx context.Context, after int64, settleFor time.Duration) (int64, error) {
	q := db.New(w.pool)
	for {
		events, err := q.EventsForMetrics(ctx, db.EventsForMetricsParams{AfterID: after, SettleSeconds: settleFor.Seconds(), MaxRows: batch})
		if err != nil {
			return after, fmt.Errorf("read work events: %w", err)
		}
		for _, e := range events {
			w.record(ctx, e)
			after = e.ID
		}
		if len(events) < batch {
			return after, nil
		}
	}
}

// record turns one event into the metrics it moves.
func (w *Work) record(ctx context.Context, e db.EventsForMetricsRow) {
	if e.FromState != "" && e.ToState != "" {
		w.transitions.Add(ctx, 1, metric.WithAttributes(
			attribute.String("from", e.FromState), attribute.String("to", e.ToState),
			attribute.String("source", e.Source), attribute.String("actor_kind", e.ActorKind)))
		w.timeInState.Record(ctx, e.InStateSeconds, metric.WithAttributes(attribute.String("state", e.FromState)))
		if e.FromState == work.Ready && e.ToState == work.InProgress {
			w.claimWait.Record(ctx, e.InStateSeconds, metric.WithAttributes(attribute.String("source", e.Source)))
		}
	}
	outcome, ended := attemptOutcome(e)
	if e.PrevStage != "" {
		stageOutcome := work.StepSucceeded
		if ended {
			stageOutcome = outcome
		}
		w.stageDuration.Record(ctx, e.StageSeconds, metric.WithAttributes(attribute.String("stage", e.PrevStage), attribute.String("outcome", stageOutcome)))
	}
	if ended {
		w.attempts.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	}
	switch e.Type {
	case work.EventLeaseExpired, work.EventStepLeaseExpired:
		w.leaseExpirations.Add(ctx, 1)
	case work.EventStuck, work.EventStepStuck:
		w.stuckRevocations.Add(ctx, 1)
	case work.EventOutputRecorded:
		if e.Status != e.PrevStatus {
			w.outputs.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", e.Kind), attribute.String("status", e.Status)))
		}
	case work.EventPreviewStarted:
		w.previewStarted.Add(ctx, 1)
	case work.EventPreviewReady:
		w.previewTimeToReady.Record(ctx, e.StageSeconds)
	case work.EventPreviewStopped:
		w.previewEnded.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", normalizePreviewStopReason(e.Reason))))
	case work.EventPreviewFailed:
		w.previewEnded.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", "failed")))
	}
}

func normalizePreviewStopReason(r string) string {
	switch r {
	case "ttl_expired", "restarted", "new_commit", "pr_merged", "pr_closed", "state_changed", "user_stopped", "stopped":
		return r
	default:
		return "stopped"
	}
}

// attemptOutcome reports whether e ends an attempt (a claim of a step or a
// whole item) and how.
func attemptOutcome(e db.EventsForMetricsRow) (string, bool) {
	switch e.Type {
	case work.EventStepResult:
		return e.Outcome, true
	case work.EventResult:
		if e.Outcome == work.InReview || e.Outcome == work.Completed {
			return work.StepSucceeded, true
		}
		return e.Outcome, true
	case work.EventReleased, work.EventStepReleased:
		return "released", true
	case work.EventLeaseExpired, work.EventStepLeaseExpired:
		return "expired", true
	case work.EventStuck, work.EventStepStuck:
		return "stuck", true
	}
	return "", false
}
