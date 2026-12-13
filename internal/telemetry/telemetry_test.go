package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/plan"
	"github.com/autobutler-org/factory/internal/repoconfig"
	"github.com/autobutler-org/factory/internal/work"
	"github.com/jackc/pgx/v5/pgxpool"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// catalogEntry is one row of the metric catalog in docs/observability.md.
type catalogEntry struct {
	kind   string
	labels []string
}

var (
	catalogRow = regexp.MustCompile("^\\| `(factory_[a-z_]+)` \\| ([a-z]+) \\|([^|]*)\\|")
	backticked = regexp.MustCompile("`([a-z_]+)`")
)

// readCatalog parses the catalog table of docs/observability.md, without
// the rows marked pending.
func readCatalog(t *testing.T) map[string]catalogEntry {
	t.Helper()
	raw, err := os.ReadFile("../../docs/observability.md")
	if err != nil {
		t.Fatal(err)
	}
	catalog := map[string]catalogEntry{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		m := catalogRow.FindStringSubmatch(line)
		if m == nil || strings.Contains(line, "**Pending") {
			continue
		}
		labels := []string{}
		for _, l := range backticked.FindAllStringSubmatch(m[3], -1) {
			labels = append(labels, l[1])
		}
		slices.Sort(labels)
		catalog[m[1]] = catalogEntry{kind: m[2], labels: labels}
	}
	if len(catalog) == 0 {
		t.Fatal("found no catalog rows in docs/observability.md")
	}
	return catalog
}

// scrape GETs /metrics through h and parses what it serves.
func scrape(t *testing.T, h http.Handler) map[string]*dto.MetricFamily {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics: %d %s", rec.Code, rec.Body)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(rec.Body)
	if err != nil {
		t.Fatalf("parse /metrics: %v", err)
	}
	return families
}

// labelNames are a series' label names without the exporter's scope labels.
func labelNames(m *dto.Metric) []string {
	names := []string{}
	for _, l := range m.GetLabel() {
		if !strings.HasPrefix(l.GetName(), "otel_scope_") {
			names = append(names, l.GetName())
		}
	}
	slices.Sort(names)
	return names
}

// value is a series' count (histograms) or value, found by its labels.
func value(families map[string]*dto.MetricFamily, name string, labels map[string]string) float64 {
	fam, ok := families[name]
	if !ok {
		return -1
	}
	for _, m := range fam.GetMetric() {
		matches := 0
		for _, l := range m.GetLabel() {
			if want, ok := labels[l.GetName()]; ok && want == l.GetValue() {
				matches++
			}
		}
		if matches != len(labels) {
			continue
		}
		switch {
		case m.GetHistogram() != nil:
			return float64(m.GetHistogram().GetSampleCount())
		case m.GetCounter() != nil:
			return m.GetCounter().GetValue()
		default:
			return m.GetGauge().GetValue()
		}
	}
	return -1
}

func age(t *testing.T, pool *pgxpool.Pool, id, column string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), "UPDATE work_items SET "+column+" = "+column+" - interval '1 day' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
}

// TestCatalog runs a scripted scenario through the work service, records its
// events, and checks /metrics against docs/observability.md: every cataloged
// metric is exported with exactly its labels, and nothing else named factory_.
func TestCatalog(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewDB(t)
	svc := work.New(pool).WithConfigs(work.Configs{
		Host: func(_ context.Context, _ string) (codehost.Host, error) {
			return &codehost.Fake{Files: map[string]string{
				repoconfig.Path: "gate = \"make check\"\n[preview]\ncommand = \"make preview\"\nport = 3000\n",
			}}, nil
		},
	})
	tel, err := New("test", NoTracing())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	metrics, err := tel.Work(pool)
	if err != nil {
		t.Fatal(err)
	}
	after, err := metrics.lastEventID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	create := func(in work.NewItem) string {
		t.Helper()
		res, err := svc.Upsert(ctx, in, work.Actor{Kind: work.ActorUser, ID: "test"})
		if err != nil {
			t.Fatal(err)
		}
		return res.Item.ID
	}

	// A cluster worker advances a planned item through open_pr and runs its preview lifecycle.
	cluster, err := svc.RegisterWorker(ctx, work.WorkerInput{
		Name:         "sandbox",
		Kind:         work.WorkerCluster,
		Capabilities: work.Capabilities{Harnesses: []string{"claude-code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	planned := create(work.NewItem{Title: "planned", Repos: []string{"o/b"}})
	claim, ok, err := svc.ClaimStep(ctx, cluster.ID, "")
	if err != nil || !ok {
		t.Fatalf("claim a step: %v, %v", ok, err)
	}
	must(svc.ReportStepStage(ctx, claim.Step.ID, cluster.ID, "worktree_ready", nil))
	must(svc.ReportStepResult(ctx, claim.Step.ID, cluster.ID, work.StepResult{Outcome: work.StepSucceeded}))
	mainKey := planned + "/o/b"
	for range 10 {
		cl, claimed, cErr := svc.ClaimStep(ctx, cluster.ID, mainKey)
		if cErr != nil {
			t.Fatal(cErr)
		}
		if !claimed {
			break
		}
		res := work.StepResult{Outcome: work.StepSucceeded}
		if cl.Step.Kind == plan.Gate {
			res.Result = json.RawMessage(`{"verdict":"pass"}`)
		}
		must(svc.ReportStepResult(ctx, cl.Step.ID, cluster.ID, res))
		if cl.Step.Kind == plan.OpenPR {
			break
		}
	}
	previewClaim, ok, err := svc.ClaimStep(ctx, cluster.ID, planned+"/o/b/preview")
	if err != nil || !ok || previewClaim.Step.Kind != plan.Preview {
		t.Fatalf("claim preview step: %+v, %v, %v", previewClaim.Step, ok, err)
	}
	must(svc.ReportPreview(ctx, previewClaim.Step.ID, cluster.ID, work.PreviewReportInput{Port: 3000, State: work.PreviewStarting}, "previews.example.dev"))
	must(svc.ReportPreview(ctx, previewClaim.Step.ID, cluster.ID, work.PreviewReportInput{Port: 3000, State: work.PreviewReady}, "previews.example.dev"))
	must(svc.StopPreview(ctx, planned, "o/b", "user_stopped", work.Actor{Kind: work.ActorUser, ID: "test"}))
	tel.RecordPreviewProxyRequest(ctx, "2xx")

	// A developer takes three items whole: one ends in review, one's lease
	// runs out, one is revoked as stuck.
	local, err := svc.RegisterWorker(ctx, work.WorkerInput{Name: "laptop", Kind: work.WorkerLocal})
	if err != nil {
		t.Fatal(err)
	}
	reviewed := create(work.NewItem{Title: "reviewed", Source: "github", ExternalID: "1"})
	expired := create(work.NewItem{Title: "expired", Source: "github", ExternalID: "2"})
	stuck := create(work.NewItem{Title: "stuck", Source: "github", ExternalID: "3"})
	for _, id := range []string{reviewed, expired, stuck} {
		must(svc.Claim(ctx, id, local.ID))
	}
	must(svc.ReportStage(ctx, reviewed, local.ID, "session_running", nil))
	must(svc.ReportResult(ctx, reviewed, local.ID, work.Result{Outcome: work.InReview, Outputs: []work.OutputInput{
		{Repo: "o/a", Kind: work.KindPullRequest, URL: "https://github.com/o/a/pull/1", Status: work.OutputOpen},
	}}))
	// The same pull request reported again is not a new output.
	must(svc.RecordOutput(ctx, reviewed, work.OutputInput{Repo: "o/a", Kind: work.KindPullRequest, URL: "https://github.com/o/a/pull/1", Status: work.OutputOpen}, work.Actor{Kind: work.ActorSystem}))
	age(t, pool, expired, "lease_expires_at")
	age(t, pool, stuck, "stage_reported_at")
	if report, err := svc.Reap(ctx); err != nil || report.Expired != 1 || report.Stuck != 1 {
		t.Fatalf("reap: %+v, %v; want one expired and one stuck", report, err)
	}

	if _, err := metrics.catchUp(ctx, after, 0); err != nil {
		t.Fatal(err)
	}
	handler := tel.Handler(http.NotFoundHandler())
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/work", nil))
	families := scrape(t, handler)

	catalog := readCatalog(t)
	for name, want := range catalog {
		fam, ok := families[name]
		if !ok {
			t.Errorf("%s is in the catalog but not exported", name)
			continue
		}
		if got := strings.ToLower(fam.GetType().String()); got != want.kind {
			t.Errorf("%s is a %s, the catalog says %s", name, got, want.kind)
		}
		for _, m := range fam.GetMetric() {
			if got := labelNames(m); !slices.Equal(got, want.labels) {
				t.Errorf("%s has labels %v, the catalog says %v", name, got, want.labels)
				break
			}
		}
	}
	for name := range families {
		if _, ok := catalog[name]; strings.HasPrefix(name, "factory_") && !ok {
			t.Errorf("%s is exported but not in the catalog in docs/observability.md", name)
		}
	}
	for _, name := range []string{"http_server_request_duration_seconds", "db_client_connection_count", "db_client_connection_max"} {
		if _, ok := families[name]; !ok {
			t.Errorf("%s is not exported", name)
		}
	}

	checks := []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"factory_work_items", map[string]string{"state": "in_review", "source": "github"}, 1},
		{"factory_work_items", map[string]string{"state": "ready", "source": "github"}, 2},
		{"factory_work_items", map[string]string{"state": "in_progress", "source": "factory"}, 1},
		{"factory_work_items", map[string]string{"state": "failed", "source": "factory"}, 0},
		{"factory_work_oldest_age_seconds", map[string]string{"state": "failed"}, 0},
		{"factory_workers", map[string]string{"kind": "cluster", "state": "active"}, 1},
		{"factory_workers", map[string]string{"kind": "local", "state": "gone"}, 0},
		{"factory_work_transitions_total", map[string]string{"from": "ready", "to": "in_progress", "source": "github", "actor_kind": "worker"}, 3},
		{"factory_work_transitions_total", map[string]string{"from": "in_progress", "to": "ready", "source": "github", "actor_kind": "system"}, 2},
		{"factory_work_claim_wait_seconds", map[string]string{"source": "github"}, 3},
		{"factory_work_claim_wait_seconds", map[string]string{"source": "factory"}, 1},
		{"factory_work_time_in_state_seconds", map[string]string{"state": "in_progress"}, 3},
		{"factory_work_attempts_total", map[string]string{"outcome": "succeeded"}, 6},
		{"factory_work_attempts_total", map[string]string{"outcome": "expired"}, 1},
		{"factory_work_attempts_total", map[string]string{"outcome": "stuck"}, 1},
		{"factory_lease_expirations_total", nil, 1},
		{"factory_stuck_revocations_total", nil, 1},
		{"factory_worker_stage_duration_seconds", map[string]string{"stage": "worktree_ready", "outcome": "succeeded"}, 1},
		{"factory_worker_stage_duration_seconds", map[string]string{"stage": "session_running", "outcome": "succeeded"}, 1},
		{"factory_work_outputs_total", map[string]string{"kind": "pull_request", "status": "open"}, 1},
		{"factory_previews", map[string]string{"state": "starting"}, 0},
		{"factory_previews", map[string]string{"state": "ready"}, 0},
		{"factory_preview_started_total", nil, 1},
		{"factory_preview_ended_total", map[string]string{"reason": "user_stopped"}, 1},
		{"factory_preview_time_to_ready_seconds", nil, 1},
		{"factory_preview_proxy_requests_total", map[string]string{"status_class": "2xx"}, 1},
	}
	for _, c := range checks {
		if got := value(families, c.name, c.labels); got != c.want {
			t.Errorf("%s%v = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
}

// TestCatchUpWaitsForEventsToSettle checks that an event younger than the
// settle time is left for a later pass, and that the cursor moves past what
// was read.
func TestCatchUpWaitsForEventsToSettle(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewDB(t)
	tel, err := New("test", NoTracing())
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := tel.Work(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := work.New(pool).Upsert(ctx, work.NewItem{Title: "t"}, work.Actor{Kind: work.ActorUser}); err != nil {
		t.Fatal(err)
	}
	after, err := metrics.catchUp(ctx, 0, time.Hour)
	if err != nil || after != 0 {
		t.Fatalf("with an hour to settle: cursor %d, %v; want 0", after, err)
	}
	after, err = metrics.catchUp(ctx, 0, 0)
	if err != nil || after == 0 {
		t.Fatalf("settled: cursor %d, %v; want past the created event", after, err)
	}
	last, err := metrics.lastEventID(ctx)
	if err != nil || last != after {
		t.Fatalf("last event %d, %v; cursor %d", last, err, after)
	}
}

func TestSeparateMetricsAndInstrumentHandlers(t *testing.T) {
	tel, err := New("test", NoTracing())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	// Instrument passes /metrics to next instead of serving the scrape endpoint.
	instrumented := tel.Instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	instrumented.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("Instrument GET /metrics: %d, want 404 (metrics must not be exposed on public handler)", rec.Code)
	}

	rec = httptest.NewRecorder()
	instrumented.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/work", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("Instrument GET /api/v1/work: %d, want 200", rec.Code)
	}

	// MetricsHandler serves the metrics recorded by Instrument.
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", tel.MetricsHandler())
	families := scrape(t, mux)
	if _, ok := families["http_server_request_duration_seconds"]; !ok {
		t.Error("http_server_request_duration_seconds not exported by MetricsHandler")
	}
}

func TestRecordPreviewProxyRequest(t *testing.T) {
	tel, err := New("test", NoTracing())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	ctx := context.Background()
	tel.RecordPreviewProxyRequest(ctx, "2xx")
	tel.RecordPreviewProxyRequest(ctx, "2xx")
	tel.RecordPreviewProxyRequest(ctx, "5xx")

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", tel.MetricsHandler())
	families := scrape(t, mux)

	if got := value(families, "factory_preview_proxy_requests_total", map[string]string{"status_class": "2xx"}); got != 2 {
		t.Errorf("factory_preview_proxy_requests_total{status_class=2xx} = %v, want 2", got)
	}
	if got := value(families, "factory_preview_proxy_requests_total", map[string]string{"status_class": "5xx"}); got != 1 {
		t.Errorf("factory_preview_proxy_requests_total{status_class=5xx} = %v, want 1", got)
	}
}

func TestNormalizePreviewStopReason(t *testing.T) {
	for _, want := range []string{"ttl_expired", "restarted", "new_commit", "pr_merged", "pr_closed", "state_changed", "user_stopped", "stopped"} {
		if got := normalizePreviewStopReason(want); got != want {
			t.Errorf("normalizePreviewStopReason(%q) = %q, want %q", want, got, want)
		}
	}
	if got := normalizePreviewStopReason("some arbitrary free-form text"); got != "stopped" {
		t.Errorf("arbitrary reason normalized to %q, want stopped", got)
	}
}
