# Delivery metrics

The factory exists to speed up feature development, so it measures whether it does with DORA's delivery metrics
(#23): how often a repository ships, how long a change takes to reach production, how often a change breaks
something there, and how fast it recovers. The operational telemetry of #13 says what the system is doing now; these
say how delivery is going over weeks, per repository.

`GET /api/v1/metrics/dora?repo=&from=&to=&group_by=` reports them ([api.md](api.md#delivery-metrics-get-apiv1metricsdora)).
Every figure is computed for one repository and one window, `[from, to)`: an event exactly at `from` is in, one
exactly at `to` is out. Times are compared as instants, whatever zone they were given in; weeks are bucketed in UTC.
All of the arithmetic is in `internal/dora`, a pure package over plain rows, and every row it reads is in Postgres,
so a past window can be recomputed at any time from the database alone, with no dependence on telemetry retention.

## Definitions

| Metric | Definition here |
| --- | --- |
| **Deployment frequency** | Successful production deployments that finished in the window, per day (the window's length in days, fractional). |
| **Lead time for changes** | From an output's first commit to the first successful production deployment that shipped it, over the outputs shipped in the window. Median and p90. |
| **Change failure rate** | Production deployments that finished in the window, successful or failed, that at least one change failure blames, divided by all of them. A failure detected after the window still counts against the deployment it blames. |
| **Failed deployment recovery time** | From a failure's detection to the successful production deployment that resolves it, over the failures resolved in the window. Median and p90. Failures still open at the window's end are counted beside it (`open_failures`). |
| **Rework rate** | Work items created in the window with `kind` `fix` and a `fixes_output_id`, divided by all items created in the window that name the repository. |
| **Flow from request to production** | From an item first becoming `ready` to the deployment that shipped its output: what a person asking for a feature experiences. Median and p90. |

Median and p90 use the nearest-rank method: the value at rank ⌈p·n⌉ of the sorted durations, so a reported figure
is always one that happened. Durations are in seconds.

Lead time is also broken into segments, per output shipped in the window:

| Segment | From | To |
| --- | --- | --- |
| `design` | the item is created | it first becomes `ready` |
| `queue` | it first becomes `ready` | it first leaves `ready` for `in_progress` (claimed, or planned by the launcher) |
| `build` | claimed | the output is recorded (a pull request opened) |
| `review` | the output is recorded | it merged |
| `release` | it merged | the deployment that shipped it finished |

An item with several outputs contributes its `design`, `queue` and `build` once per output. A segment whose ends are
missing (an item never claimed) is left out of that segment's figures.

### Who did the work

`group_by=claimant_kind` splits the figures by who first took the item from `ready`: `cluster` (the launcher planned it
for cluster workers, or a cluster worker claimed it), `local` (a developer's local claim, #12), or `none` (never
claimed). `group_by=source` splits them by the item's source (`github`, `jira`, ...; `none` for an item made in the
factory). A group counts a deployment when it shipped at least one of the group's outputs, so one deployment can count
in several groups, and a deployment that shipped no tracked output counts only in the total. A group's failures are
those that blame one of its deployments. `group_by=week` splits the window into UTC weeks starting on Monday, clipped
to the window, each computed as a window of its own.

### Where the times come from

- `ready` and claimed: the item's `work_events` (the first event entering `ready`, the first leaving it for
  `in_progress`). The claimant kind is the claiming worker's `kind`.
- An output's first commit: `first_commit_at` as the recorder gave it, or, when it gave none, when the output was
  first recorded. A worker records a pull request when it pushes, so this undercounts the time spent before the push.
- Merged: when it merged, as GitHub's `pull_request` webhook says, or else when the factory first saw it merged (its
  own `merge` step or the code host poll), whose interval is then the error.

## Attribution

An output is shipped by the first successful production deployment of its repository that finished at or after the
output merged (`output_deployments`). This is a time-order rule, not a commit-ancestry check: it is wrong for a
deployment of an older commit made after a newer merge, which is credited with outputs it did not contain. The upgrade,
if that matters in practice, is comparing commits through the code host. A deployment recorded late (its finish
earlier than one already recorded) takes back the outputs it shipped first. When a repository's deployments are first
wired in, the first deployment recorded is credited with every output merged before it, which inflates that window's
lead time once.

## Change failures

A failure (`change_failures`) blames one deployment and is recorded when:

- a production deployment reports `failure`; it blames that deployment, detected when it finished;
- a revert of a factory output merges (GitHub's `Reverts owner/repo#N`); it blames the deployment that shipped the
  reverted pull request, detected when the revert merged. A revert of an output no production deployment shipped
  records nothing;
- someone records one through `POST /api/v1/change-failures` ([api.md](api.md#deployments-and-change-failures));
- a work item is created with `kind` `fix` and a `fixes_output_id`; it blames the deployment that shipped that output,
  detected when the item was created, with the item as its fix. A fix for an output that no production deployment
  shipped failed nowhere in production: it records no failure, but the item still counts as rework.

A failure is resolved by the first successful production deployment of its repository that finished at or after it
was detected, is not the deployment it blames, and, when it has a fix item, shipped that item's output. A failure
recorded after the deployment that resolves it is resolved at once, so recording history late gives the same result.

`(source, external_id)` identifies a failure, so recording one twice records it once.

## Which deployments count

Only deployments to a repository's production environments are stored: `[delivery] production_environments` in its
`.factory/config.toml` ([config.md](config.md)), `["production"]` when it sets none or has no config file, or when the
server reads no configs (no GitHub App). A deployment reported again under the same `(source, external_id)` takes its
new status and times.

## Wiring in deployments

A repository's deployments reach the factory in one of three ways:

- **GitHub deployments.** If the repository deploys through GitHub's Deployments API (GitHub Actions jobs with an
  `environment:` do), subscribe the factory's webhook to **Deployment statuses** ([adapters.md](adapters.md#registering-the-github-webhook)).
  A `deployment_status` of `success` records a successful deployment, `failure` or `error` a failed one, finished when
  the status was created. Name the environments that are production in the repository's `.factory/config.toml`
  unless it is just `production`.
- **GitHub releases.** If publishing a release is what ships, subscribe the webhook to **Releases** and add
  `release` to `production_environments`. A published release that is not a draft or prerelease is a successful
  deployment at `published_at`.
- **Anything else.** Have the pipeline call `POST /api/v1/deployments` when a production deployment finishes
  ([api.md](api.md#deployments-and-change-failures)), with the API token, a `source` naming the pipeline and its run
  ID as `external_id`.

Incident tools, or a person, record failures with `POST /api/v1/change-failures`. A fix that is enqueued as
`"kind": "fix"` with the `fixes_output_id` it repairs records its own.

The merge time GitHub sends with a merged pull request is kept, so an output seen merged after the deployment that
shipped it (a late webhook or poll) is still given to that deployment.

A repository with no deployment recorded has no deployment signal: its lead time stops at `merged` (`lead_time_end`
is `merged`), and the `release` segment, deployment frequency, change failure rate and recovery time are unavailable
(`null`), not zero. The report says so in `missing`.

## Not yet

- Role checks on `POST /api/v1/deployments`, `POST /api/v1/change-failures` and `GET /api/v1/metrics/dora`: they
  take the shared API token like every other people route until #15's route table gives each one an entry.
- The OpenTelemetry gauges (`factory.dora.*`), refreshed on a timer from the same `work.Service.Metrics`, the Grafana
  "Delivery" dashboard in `deploy/observability/` and its per-repository alerts: they build on the metrics of #13.
- The web UI's Delivery view (#14), backed by `GET /api/v1/metrics/dora`.
