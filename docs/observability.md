# Observability

What `factory serve` reports about itself, so dashboards and alerts can be built on it (#13). Two sources feed
this: the `work_events` table is the durable business record of what happened to each item, and telemetry is the
operational view of rates, durations and failures right now. Delivery metrics (DORA) are #23.

Dashboards and alert rules are in [`deploy/observability`](../deploy/observability) ([below](#dashboards-and-alerts)).

## Metrics

The server serves its metrics in the Prometheus text format at `GET /metrics` on its HTTP port (8080, the chart's
`http` port), with no credential. When `--metrics-addr` is set (automatic in the chart whenever `ingress.enabled` or
`metrics.separatePort` is true), `/metrics` moves to that dedicated port (`metrics`, default 9090) and is no longer
served on the HTTP port. The chart's `PodMonitor` (`metrics.podMonitor.enabled`, on in our cluster's
values) scrapes whichever port serves `/metrics` so Azure's managed Prometheus collects it; we run no Prometheus or
collector of our own. `/metrics` is not access-logged.

The instruments are OpenTelemetry instruments, exported through the OpenTelemetry Prometheus exporter
(`internal/telemetry`). Their OpenTelemetry names are dotted (`factory.work.transitions`); the catalog lists them as
Prometheus renders them (`factory_work_transitions_total`). Each series also carries the exporter's
`otel_scope_name`, `otel_scope_version` and `otel_scope_schema_url` labels, and the server's resource
(`service_name="factory"`, `service_version`) is in `target_info`.

### Catalog

Changing a name, a type or a label here is a breaking change for every dashboard and alert built on it.
`internal/telemetry`'s tests run a scripted scenario, scrape `/metrics`, and fail when a metric in this table is
missing, has other labels, or when the server exports a `factory_` metric this table does not list.

| Metric | Type | Labels | What it measures |
| --- | --- | --- | --- |
| `factory_work_items` | gauge | `state`, `source` | Work items in each state, read from the database at each scrape. Every state is reported for every source seen, zero included. |
| `factory_work_oldest_age_seconds` | gauge | `state` | How long the item longest in `state` has been in it, read from the database at each scrape; 0 when the state is empty. The alerts on work waiting in `ready`, `blocked` or `in_review` use it. |
| `factory_work_transitions_total` | counter | `from`, `to`, `source`, `actor_kind` | State changes. |
| `factory_work_time_in_state_seconds` | histogram | `state` | How long an item was in `state`, observed when it leaves it. |
| `factory_work_claim_wait_seconds` | histogram | `source` | How long an item waited in `ready` before it was taken (`ready` to `in_progress`). |
| `factory_work_attempts_total` | counter | `outcome` | Attempts that ended: a claim, of a step or of a whole item, until its result, release, expiry or revocation. |
| `factory_lease_expirations_total` | counter | | Claims whose lease ran out, steps and items. |
| `factory_stuck_revocations_total` | counter | | Claims revoked for going without a stage report for `--stuck-after`, steps and items. |
| `factory_workers` | gauge | `kind`, `state` | Registered workers, read from the database at each scrape, zero included. |
| `factory_worker_stage_duration_seconds` | histogram | `stage`, `outcome` | From a worker's stage report to its next one on the same claim, or to the end of the attempt. |
| `factory_work_outputs_total` | counter | `kind`, `status` | Pull requests and commits recorded, and each change of a pull request's status. |
| `factory_previews` | gauge | `state` | Active live previews by state (`starting`, `ready`), read from the database at each scrape, zero included. |
| `factory_preview_started_total` | counter | | Live previews started. |
| `factory_preview_ended_total` | counter | `reason` | Live previews that stopped or failed, by reason. |
| `factory_preview_time_to_ready_seconds` | histogram | | How long a live preview took from `starting` to `ready`. |
| `factory_preview_proxy_requests_total` | counter | `status_class` | HTTP requests proxied to live previews, by HTTP status class. |

Label values:

- `state`, `from`, `to`: the work states (`design`, `ready`, `in_progress`, `in_review`, `blocked`, `failed`,
  `completed`, `wont_fix`). For `factory_workers`, `state` is `active`, `draining` or `gone`. For `factory_previews`,
  `state` is `starting` or `ready`.
- `source`: the item's source, such as `github`; `factory` for work that exists only in the factory (enqueued
  through the API with no source).
- `actor_kind`: `adapter`, `worker`, `user` or `system`.
- `outcome`: `succeeded` (a step that succeeded, or an item whose worker reported `in_review` or `completed`),
  `failed`, `blocked`, `released`, `expired` (the lease ran out) or `stuck` (revoked). On
  `factory_worker_stage_duration_seconds`, a stage followed by another stage report is `succeeded`, and the last
  stage of an attempt takes the attempt's outcome.
- `stage`: what the worker reported: `worktree_ready`, `session_running`, `session_finished`, `gate_passed`,
  `pr_opened`, `review`. Stage names mark something that just happened, so `session_running` measures the session.
- `kind`, `status`: `pull_request` (`open`, `merged`, `closed`) or `commit` (`merged`).
- `reason`: why a live preview ended (`ttl_expired`, `restarted`, `new_commit`, `pr_merged`, `pr_closed`,
  `state_changed`, `user_stopped`, `stopped`, `failed`).
- `status_class`: HTTP status class returned by a proxied preview server (`1xx`, `2xx`, `3xx`, `4xx`, `5xx`).

No label carries a work item ID, a person, a worker or a repository name. Those belong in traces, logs and the
database.

The histograms use one set of bucket bounds, in seconds: 1, 5, 15, 30 seconds; 1, 2, 5, 10, 30 minutes; 1, 2, 4,
8, 24 hours; 2 and 7 days.

### Standard instrumentation

- HTTP server metrics from the OpenTelemetry `net/http` instrumentation (`otelhttp`) for every request but
  `/metrics`, for example `http_server_request_duration_seconds` with `http_request_method` and
  `http_response_status_code`. `http_route` is always `/` and `server_address` always `factory`, so neither the
  item IDs in paths nor the Host header a client sends become series.
- Database pool metrics, named by the OpenTelemetry database conventions and read from the pgx pool at each scrape:
  `db_client_connection_count` (`db_client_connection_state` `idle` or `used`) and `db_client_connection_max`, both
  with `db_client_connection_pool_name="factory"`.

### Not emitted yet

These are in the catalog of #13 but have nothing to count yet. Each lands with the code it measures, under these
names and labels. The Adapters dashboard and the adapter alerts in `deploy/observability` already use them and show
no data until they land. The scenario test skips the rows marked pending; the check of `deploy/observability` reads
them.

| Metric | Type | Labels | What it measures |
| --- | --- | --- | --- |
| `factory_adapter_deliveries_total` | counter | `source`, `result` | **Pending #7.** Webhook deliveries by source and result. |
| `factory_adapter_processing_seconds` | histogram | `source` | **Pending #7.** How long a delivery took to process. |
| `factory_exec_sessions_total` | counter | | **Pending #12.** Exec sessions opened into a sandbox. The server opens none today. |

### How the numbers are made

The gauges are queries run at each scrape, so they are right after a restart and the same on every replica.

The counters and histograms are derived from `work_events`, which every state change writes in the same
transaction: a loop in the server reads the events committed since the last pass every 15 seconds and records
them. So a counter counts only what was committed, whichever code path or replica wrote it. Consequences:

- Values trail the events by 10 to 25 seconds. Events are read only once they are 10 seconds old, so that an
  event whose transaction commits after a later one's is not skipped.
- A server counts the events committed after it started; a restart starts the counters from zero, as Prometheus
  expects of counters.
- Every replica counts every event. With more than one replica, aggregate the counters and histograms with `max`
  across instances, not `sum`. The chart runs one.

To add a metric: add the instrument in `internal/telemetry`, add the row here, and extend the scenario in
`telemetry_test.go` so it is exported. The test fails until all three agree.

## Traces

`factory serve` and `factory worker` export spans over OTLP/HTTP (protobuf) when `OTEL_EXPORTER_OTLP_ENDPOINT`,
or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, is set. The exporter takes the rest of its settings from the standard
`OTEL_EXPORTER_OTLP_*` and `OTEL_TRACES_SAMPLER` variables. With neither endpoint set there is no exporter, no
connection and no warning; the server still passes on a trace context it is handed. Where spans go in our cluster
is not decided, so the chart sets neither variable. The tracer provider and propagator (W3C trace context) are
passed down from `cmd/factory`; nothing sets the OpenTelemetry globals.

### One trace per attempt

An attempt at a work item starts when the item is taken from `ready`: planned into a step graph for cluster workers,
replanned, or claimed whole by a developer (#12). Its trace has these spans:

| Span | Process | Under | What it is |
| --- | --- | --- | --- |
| `claim` | server | nothing (the root) | The item taken. Ends at once. |
| `claim_step` | server | `claim` | A worker claims a step. Linked to the claim request's own span. |
| the step kind: `workspace`, `implement`, `gate`, `secret_scan`, `open_pr`, `review`, `fix`, `merge` | worker | `claim_step` | The step's work, with a `stage` event for each stage report. An error status unless it succeeded. |
| `POST` (or the request's method) | server | the step's span | Each call the worker makes for the step: stage, result, output, code host token. |
| `result` | server | the result's `POST` | The result applied to the step, the graph and the item. |

The issue's session and push are the `implement` and `open_pr` steps. Spans carry `factory.work_item.id`,
`factory.step.key`, `factory.step.kind` and `factory.worker.id` as attributes, never as metric labels.

The root's trace ID and `traceparent` are stored in the payload of the `planned` event (the `claimed` event for a
whole-item claim), and the trace ID in each `step_claimed` event, so the UI can link an item's history to its
trace. No migration: they are fields of the events' JSON payload. A step claim hands the worker the context of its
`claim_step` span as `trace` in the claim response
([workers.md](architecture/workers.md#claim-a-step-post-apiv1workersidclaim)). A whole-item claim records its trace
but does not hand it over yet: there is no local executor to continue it (#12).

Every other request gets a server span of its own, named by its method, in a trace of its own unless it carries a
`traceparent` header. Heartbeats and claims are not part of an attempt's trace.

## Dashboards and alerts

[`deploy/observability`](../deploy/observability) holds them as code:

- `dashboards/factory-overview.json`, "Factory overview": work by state, throughput, the time from `ready` to
  `completed` (as claim wait plus time in `in_progress` and `in_review`, since the catalog has no single histogram
  for it), failure rate, queue depth and claim wait, live workers, attempts and revocations, stage duration, and the
  items waiting longest on people.
- `dashboards/factory-adapters.json`, "Adapters": deliveries by source and result, processing time, rejects. No data
  until #7.
- `alerts/factory.rules.yaml`: the alert rules, in the Prometheus rule file format. [operations.md](operations.md#what-each-alert-means)
  says what each one means and what to do.

The expressions follow two rules: take `max without (instance, pod)` before summing, since every replica serves the
same gauges and counts every event; and compare gauges directly, since they report zero rather than vanish.

Not built: the alert on a local claim untouched past a threshold waits for local claims (#12), which will need a
gauge of the oldest untouched claim. The thresholds (an hour in `ready`, a quarter failed over 6 hours, 3 lease
expirations or 2 stuck revocations an hour, 3 days `blocked` or `in_review`, 5 adapter failures in 30 minutes, a day
without deliveries) are first guesses; change them in the rules file.

`make check/observability` (part of `make test`, and its own job in CI) checks them: every file parses, every panel
and rule has what Grafana and Prometheus need, and every expression has balanced brackets and quotes and names only
metrics and labels from this document. It is not a PromQL parser, so an expression can still be wrong in ways only
Prometheus sees. Loading them is in [operations.md](operations.md#dashboards-and-alerts).

## Logs

Both processes log JSON to stderr, which the platform collects. A line logged with a context that holds a span
carries `trace_id` and `span_id`; the server's access log lines do, for every request, when tracing is on. The
worker's lines about a step carry `worker_id`, `work_item_id`, `step_id` and, when the step is traced, `trace_id`;
its other lines carry `worker_id`.
