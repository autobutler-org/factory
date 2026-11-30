# Observability

What `factory serve` reports about itself, so dashboards and alerts can be built on it (#13). Two sources feed
this: the `work_events` table is the durable business record of what happened to each item, and telemetry is the
operational view of rates, durations and failures right now. Delivery metrics (DORA) are #23.

Traces, trace IDs in logs, dashboards and alert rules are not built yet; they are the rest of #13.

## Metrics

The server serves its metrics in the Prometheus text format at `GET /metrics` on its HTTP port (8080, the chart's
`http` port), with no credential. The chart's `PodMonitor` (`metrics.podMonitor.enabled`, on in our cluster's
values) tells Azure's managed Prometheus to scrape it; we run no Prometheus or collector of our own. `/metrics` is
not access-logged.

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
| `factory_work_transitions_total` | counter | `from`, `to`, `source`, `actor_kind` | State changes. |
| `factory_work_time_in_state_seconds` | histogram | `state` | How long an item was in `state`, observed when it leaves it. |
| `factory_work_claim_wait_seconds` | histogram | `source` | How long an item waited in `ready` before it was taken (`ready` to `in_progress`). |
| `factory_work_attempts_total` | counter | `outcome` | Attempts that ended: a claim, of a step or of a whole item, until its result, release, expiry or revocation. |
| `factory_lease_expirations_total` | counter | | Claims whose lease ran out, steps and items. |
| `factory_stuck_revocations_total` | counter | | Claims revoked for going without a stage report for `--stuck-after`, steps and items. |
| `factory_workers` | gauge | `kind`, `state` | Registered workers, read from the database at each scrape, zero included. |
| `factory_worker_stage_duration_seconds` | histogram | `stage`, `outcome` | From a worker's stage report to its next one on the same claim, or to the end of the attempt. |
| `factory_work_outputs_total` | counter | `kind`, `status` | Pull requests and commits recorded, and each change of a pull request's status. |

Label values:

- `state`, `from`, `to`: the work states (`design`, `ready`, `in_progress`, `in_review`, `blocked`, `failed`,
  `completed`, `wont_fix`). For `factory_workers`, `state` is `active`, `draining` or `gone`.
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
names:

- `factory_adapter_deliveries_total` (counter; `source`, `result`) and `factory_adapter_processing_seconds`
  (histogram; `source`): pending the input adapters, #7.
- `factory_exec_sessions_total` (counter): pending exec into a sandbox for people, #12. The server opens no exec
  sessions today.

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
