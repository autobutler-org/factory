# Input adapters

An input adapter turns a tracker's webhook deliveries into changes to work items. Adapters are the only code that
knows a tracker's payloads, headers and vocabulary; everything after them sees the same `Change` values whatever
the source, and makes them through the work service (`internal/work`), the only code that changes an item's state.
The framework is `internal/adapters`; the GitHub adapter is `internal/adapters/github` and the Jira adapter is
`internal/adapters/jira` (#8). The [API input adapter](#the-api-input-adapter) (#18) takes the same work from a
direct call instead of a webhook.

## The interface

```go
// An Adapter authenticates and translates one source's webhooks.
type Adapter interface {
    Source() string
    Verify(r *http.Request, body []byte) error
    Parse(r *http.Request, body []byte) (deliveryID string, changes []Change, err error)
}
```

- `Source` names the source: the `{source}` in `POST /webhooks/{source}`, and the `source` of the items the
  adapter's changes name. An item's `(source, external_id)` is unique, so a later delivery about the same issue
  finds the same item.
- `Verify` checks that the request came from the source, from its signature over the body. It runs before
  `Parse` and must trust nothing in the body. An adapter with no secret configured accepts nothing.
- `Parse` returns the delivery's ID, which the sender keeps when it delivers again, and the changes the event asks
  for. It has no side effects and needs no database: it decides from the payload and headers alone. An event the
  adapter has no change for returns no changes and no error, and is stored as `ignored`. A payload it cannot read
  returns an error, and the delivery ID if it can still read that, so the delivery is stored as `rejected`.

## Changes

A `Change` names its item by `ExternalID`, the item's ID in the adapter's source (for GitHub, `owner/repo#number`).

| Kind | Fields | Does |
| --- | --- | --- |
| `upsert` | `ExternalURL`, `Title`, `Body`, `Repos`, `State` | Creates the item in `State` (`design` or `ready`; empty is `ready`), or refreshes the title, body and URL of the existing one while it is `design` or `ready`. Never changes an existing item's state. |
| `transition` | `To`, `Reason` | Asks the state machine to move the item. With no `ExternalID`, the item is the one that recorded `Pull.URL`. |
| `add_dependency`, `remove_dependency` | `BlockedBy` | The item is (no longer) blocked by the item with external ID `BlockedBy` in the same source. |
| `output` | `Pull` (`Repo`, `URL`, `Branch`, `SHA`, `Status`, `MergedAt`) | Reports a pull request. A merge or close of one an item recorded goes through `work.Service.ObservePull`. An open one no item has recorded is recorded on the item `ExternalID` names. |
| `deployment` | `Deploy` (`Repo`, `Environment`, `SHA`, `Status`, `StartedAt`, `FinishedAt`, `ExternalID`, `URL`) | Reports a deployment that succeeded or failed, through `work.Service.RecordDeployment`, under the adapter's source. A deployment to an environment that is not production for the repository is ignored with the reason ([dora.md](dora.md)). |
| `revert` | `Pull` (the reverted pull request), `ExternalURL` (the revert), `At` | Reports that a revert merged, through `work.Service.RecordRevert`: a change failure blaming the deployment that shipped the reverted output. A revert of a pull request the factory did not record, or that no production deployment shipped, is ignored with the reason. |
| `ignore` | `Reason` | Does nothing and records `Reason` on the delivery, so an adapter can explain why it left an event alone (such as an unknown Jira status or an untracked project). |

`adapters.Apply` makes a delivery's changes in order, as the actor `adapter/<source>`:

- A change the work service refuses (an illegal transition, an item the factory does not track, unfinished
  dependencies, outputs pending, an output that belongs to another item) is **ignored** with the reason. It is not
  an HTTP error, so the sender does not retry it forever.
- A change that would do nothing (the item is already in that state, the dependency exists, the output is already
  recorded) is ignored too, so a delivery applied twice leaves one set of events.
- The delivery is `applied` when any change did something, and `ignored` when none did; the reasons for the changes
  that did nothing are kept.
- A database failure stops at that change and is an `error`: the sender's retry applies it again.

## The guard chain

`POST /webhooks/{source}` needs no API token; the adapter's signature is the authentication. The checks run in
this order, and the first that fails answers ([api.md](api.md#webhooks) has the responses):

1. **Size cap.** The body is at most 1 MiB.
2. **Signature.** `Verify`. A failure is `401 bad_signature`, logged and not stored. (A counter of them comes with
   the metrics, #13.)
3. **Rate limit.** At most 600 deliveries a minute per source, per server replica (`adapters.Limiter`, ported from
   schmeide). It comes after the signature, so a request without the secret cannot spend a source's budget.
4. **Replay.** The delivery is stored in `inbound_events`, keyed by `(source, delivery_id)`. A delivery already
   processed, or being processed now, is answered `200 {"result": "replay"}` and changes nothing, across restarts
   and replicas. One whose last attempt ended in `error` is taken back and applied again.
5. **Parse.** A parse error is stored as `rejected` and answered `400`.
6. **Apply.** `adapters.Apply`; the result and the reasons are stored.

The headers (less `Authorization` and `Cookie`) and the payload are kept, so a delivery can be read and applied
again later.

## Replaying a delivery

```sh
factory adapters replay <delivery> [--source github]
```

`factory adapters replay` (`POST /api/v1/adapters/{source}/deliveries/{id}/replay`) parses a stored delivery's
headers and payload with the source's adapter again and applies the changes, whatever became of it before. Use it:

- **After a fix to an adapter.** A delivery stored as `rejected` (it could not be read) or `ignored` (it mapped to
  nothing, or to the wrong thing) is applied as the fixed adapter reads it.
- **After a crash.** A server that stopped while applying a delivery leaves it with no result. The sender's retry
  counts as a replay, so it is never applied twice at once; replaying it finishes it.
- **After an `error`** that the sender will not retry (GitHub does not redeliver on its own).

The signature is not checked again; it was when the delivery came. The result is stored like a delivery's.
To find a delivery's ID, use the sender's record of it (GitHub lists deliveries, with their IDs, under the
webhook's **Recent Deliveries**), or the server's log, which names each delivery it handled with its result.

## The GitHub adapter

### Configuration

| Setting | Where | Meaning |
| --- | --- | --- |
| `FACTORY_GITHUB_WEBHOOK_SECRET` | the server's environment; chart `github.webhookSecretName` (a Secret with the key `secret`) | The webhook's secret. Unset, `/webhooks/github` answers `404`. |
| `--github-webhook-orgs` | `FACTORY_GITHUB_WEBHOOK_ORGS`; chart `github.webhookOrgs` | Comma-separated repository owners whose deliveries are taken. Required with the secret; a delivery from any other owner is `rejected`. Without the secret it still limits the `repos` of [enqueued work](#the-api-input-adapter). |
| `--github-label-prefix` | `FACTORY_GITHUB_LABEL_PREFIX`; chart `github.labelPrefix` | Prefix of the state labels, default `factory:`. |

### Registering the GitHub webhook

GitHub must be able to reach the server over HTTPS. Our cluster has no public address or TLS yet
([operations.md](operations.md#known-limitations)); until it does, the launcher's poll records merges and closes,
and issues are enqueued through the API.

1. Generate a secret (`openssl rand -hex 32`) and give it to the server (the `factory-github-webhook` Secret, see
   [operations.md](operations.md#secrets)) with the owners in `--github-webhook-orgs`.
2. In GitHub, on the organization (or a repository): **Settings → Webhooks → Add webhook**.
   - **Payload URL:** `https://<server>/webhooks/github`
   - **Content type:** `application/json`. Form-encoded deliveries are rejected.
   - **Secret:** the same secret.
   - **Events:** Issues, Issue dependencies, Pull requests, Pull request reviews, and for the delivery metrics
     ([dora.md](dora.md)) Deployment statuses and Releases.
3. GitHub sends a `ping`, stored as `ignored`. Its **Recent Deliveries** shows each delivery's response: `200` with
   the result, or the error.
4. Create the labels `factory:design`, `factory:ready` and `factory:blocked` in the repositories the factory works.

To rotate the secret, change it in GitHub and in the server together and restart the server. A delivery refused in
between can be redelivered from **Recent Deliveries**.

### Mapping

An issue is the item `owner/repo#number` of source `github`. It becomes factory work only once it carries a state
label, so a repository's ordinary issues stay out: an edit or close of an issue the factory does not track is
`ignored`.

| GitHub event | Change |
| --- | --- |
| `issues` labeled `factory:design` or `factory:ready` | Upsert the item in that state, then move it there |
| `issues` labeled `factory:blocked` | Move to `blocked` |
| `issues` unlabeled `factory:blocked` | Move back to the open state the labels still name: `ready` with `factory:ready`, otherwise `design` |
| `issues` edited, with a state label | Upsert: refresh the title and body while `design` or `ready` |
| `issues` closed as completed | Move to `completed`; the state machine refuses it unless every output has merged |
| `issues` closed as not planned, or as a duplicate | Move to `wont_fix` |
| `issues` reopened | Move to `design` |
| `issue_dependencies` `blocked_by_added`, `blocked_by_removed` | Add or remove the dependency. GitHub sends the same link to the blocking issue's repository as `blocking_*`, which is left alone |
| `pull_request` opened (not a draft), or ready for review | An output: recorded `open` on the item a closing keyword names (`Closes #12`, `fixes owner/repo#12`), unless an item recorded it already |
| `pull_request_review` submitted, requesting changes | Move the item that recorded the pull request to `in_progress` |
| `pull_request` closed, merged | An output, `merged`, through `ObservePull`: the item completes once every output has landed |
| `pull_request` closed, not merged | An output, `closed`, through `ObservePull`: an item being worked moves to `blocked` |
| `pull_request` closed, merged, whose body has a line `Reverts owner/repo#N` (what GitHub's Revert button writes) | Also a revert of `https://github.com/owner/repo/pull/N`, at the revert's `merged_at` |
| `deployment_status` `success`, or `failure` or `error` | A deployment, `success` or `failure`: the deployment's ID, environment, SHA and creation (`started_at`), the status's creation (`finished_at`) and log URL. `queued`, `in_progress`, `pending` and `inactive` are ignored |
| `release` published, not a draft or prerelease | A successful deployment to the environment `release`, at `published_at`, with external ID `release/<id>`. It counts only for a repository that lists `release` in its production environments |

Every other event and action, `ping` included, is `ignored`.

### Where it yields to the poller and the step graph

The issue that specified this mapping (#7) predates the step graph and the launcher's poll of the code host (#55).
Where they already own a decision, the adapter defers to them:

- **Merges and closes go through `work.Service.ObservePull`**, the same function the poll calls. Whichever sees a
  merge or close second changes nothing, in either order. A pull request closed without merging therefore moves an
  item being worked to `blocked` for a person to look at, as the poll does, not back to `ready`.
- **An opened pull request does not move the item.** It is recorded as an output, and the item's state then follows
  the output rules: `in_review` once its worker (the graph's last `open_pr` step) or a person's claim is done. A
  running graph owns the item's state, and the factory's own pull requests say `Closes #N` too.
- **Wait steps are left to the poll.** Check and approval events are not mapped: a wait step accepts its event only
  while it is `ready`, so an event that arrives before the chain reaches it would be lost, while the poll reads the
  current status ([graph.md](architecture/graph.md#not-yet)). The poll also stays as the reconcile pass for
  deliveries that never arrive.

## The Jira adapter

### Configuration

| Setting | Where | Meaning |
| --- | --- | --- |
| `FACTORY_JIRA_WEBHOOK_SECRET` | the server's environment; chart `jira.webhookSecretName` (a Secret with the key `secret`) | The Jira webhook's HMAC-SHA256 secret. Unset, `/webhooks/jira` answers `404`. |
| `--jira-projects` | `FACTORY_JIRA_PROJECTS`; chart `jira.projects` | Comma-separated Jira project keys the factory tracks (case-insensitive), such as `FAC,ENG`. Required with the secret; deliveries for other projects are stored as `ignored`. |
| `--jira-base-url` | `FACTORY_JIRA_BASE_URL`; chart `jira.baseUrl` | Jira site base URL for issue browse links (`<url>/browse/<KEY>`). Unset, derived from each webhook's `issue.self`. |
| `--jira-repo-source` | `FACTORY_JIRA_REPO_SOURCE`; chart `jira.repoSource` | Where target repositories are read from: `components` (default), `labels`, or `custom_field`. |
| `--jira-repo-field` | `FACTORY_JIRA_REPO_FIELD`; chart `jira.repoField` | Jira custom field ID for target repositories (for example `customfield_10050`). Required when `--jira-repo-source=custom_field`. |
| `--jira-repo-prefix` | `FACTORY_JIRA_REPO_PREFIX`; chart `jira.repoPrefix` | Optional prefix stripped from repository labels or components, such as `repo:`. When set, only entries with the prefix count. |
| `--jira-repo-org` | `FACTORY_JIRA_REPO_ORG`; chart `jira.repoOrg` | Optional default repository owner prepended as `<owner>/<name>` when a repository value has no `/`. |
| `--jira-ready-status` | `FACTORY_JIRA_READY_STATUS`; chart `jira.readyStatus` | Jira status name mapped to `ready`, default `Ready`. |
| `--jira-review-status` | `FACTORY_JIRA_REVIEW_STATUS`; chart `jira.reviewStatus` | Jira status name mapped to `in_review`, default `In Review`. |
| `--jira-blocked-status` | `FACTORY_JIRA_BLOCKED_STATUS`; chart `jira.blockedStatus` | Jira status name mapped to `blocked`, default `Blocked`. |
| `--jira-flag-field` | `FACTORY_JIRA_FLAG_FIELD`; chart `jira.flagField` | Jira custom field ID for the Flagged / Impediment field, default `customfield_10021`. A non-empty value marks the issue `blocked`. |
| `--jira-status-map` | `FACTORY_JIRA_STATUS_MAP`; chart `jira.statusMap` | Comma-separated `status=state` overrides checked before the defaults, such as `Triage=design,QA=in_review`. Validated at startup. |

### Registering the Jira webhook

Jira Cloud must be able to reach the server over HTTPS.

1. Generate a secret (`openssl rand -hex 32`) and give it to the server (the `factory-jira-webhook` Secret, see
   [operations.md](operations.md#secrets)) along with the tracked project keys in `--jira-projects`.
2. In Jira Cloud: **Settings -> System -> WebHooks -> Create a WebHook**.
   - **URL:** `https://<server>/webhooks/jira`
   - **Secret:** the same secret. Jira signs deliveries with HMAC-SHA256 in the `X-Hub-Signature` header (`sha256=<hex>`)
     and sends a stable delivery ID in `X-Atlassian-Webhook-Identifier`.
   - **Events:** Issue created, Issue updated, Issue deleted, Issue link created, Issue link deleted.
   - Optionally filter with JQL (`project in (FAC, ENG)`) to reduce traffic; the adapter also ignores untracked projects.
3. Configure where target repositories come from (`--jira-repo-source`, and `--jira-repo-prefix` / `--jira-repo-org` if
   your Jira components or labels use short names like `repo:quark`).

To rotate the secret, update it in Jira and in the server together and restart the server.

### Mapping

An issue is the item `<KEY>` (such as `FAC-123`) of source `jira`, with browse URL `<base>/browse/<KEY>`. Both plain
string (v2) and Atlassian Document Format (v3) descriptions are supported.

Statuses map in this order (case-insensitive):

| Jira status / flag | Factory state |
| --- | --- |
| Explicit `--jira-status-map` match | Configured state |
| Flagged (`--jira-flag-field` non-empty) or `--jira-blocked-status` (`Blocked`) | `blocked` |
| `--jira-ready-status` (`Ready`) | `ready` |
| `--jira-review-status` (`In Review`) | `in_review` |
| Status category `To Do` (`new`) | `design` |
| Status category `In Progress` (`indeterminate`) | `in_progress` |
| Status category `Done` (`done`) with resolution `Done` or `Fixed` | `completed` |
| Status category `Done` (`done`) with resolution `Won't Do`, `Won't Fix`, or `Duplicate` | `wont_fix` |
| Any other status, or `Done` with another / missing resolution | `ignored` (reason names the status; logged once) |

Events map as follows:

| Jira webhook event | Change |
| --- | --- |
| `jira:issue_created` | Upsert the item (`ready` when mapped to `ready`, otherwise `design`), plus a transition when mapped to another state |
| `jira:issue_updated` | When mapped to `design` or `ready`, upsert and transition; for other states, transition only |
| `jira:issue_deleted` | Move to `wont_fix` (`Jira issue deleted`) |
| `issuelink_created` (`blocks` / `is blocked by`) | Add dependency on the blocked issue; payloads with only numeric issue IDs (no keys) are `ignored` |
| `issuelink_deleted` (`blocks` / `is blocked by`) | Remove dependency on the blocked issue |

Every other event (such as comments or non-blocking issue links) is `ignored`.

## The API input adapter

Work can also be enqueued by calling the factory directly, from a script, a CI job, a cron or a terminal, with no
webhook configured, reachable or fired. `POST /api/v1/work` takes one item and `POST /api/v1/work:batch` up to 100
([api.md](api.md#enqueueing-work) has the fields and answers). They go through the same work service as a
webhook's `upsert`, so the item is the same downstream: enqueueing `(source, external_id)` that a webhook already
created finds that item, and a later webhook for an item enqueued through the API updates it. The caller is
authenticated by the API token, not a signature.

- **Idempotent.** An existing `(source, external_id)` is returned with `200`, its title and body refreshed only
  while it is `design` or `ready`; `changed` is false and `reason` says why when it was left as it was. Work with
  no source sends an `Idempotency-Key` header instead.
- **Validated at the boundary.** Unknown fields, a title over 1 KiB and a body over 256 KiB are refused, and every
  entry of `repos` must be owned by one of `--github-webhook-orgs` when it is set.
- **Recorded like a delivery.** Each call is a row in `inbound_events` with source `api`, the caller in `actor`,
  and the result, and `factory adapters replay --source api <delivery>` runs it again. The server's log names each
  call's delivery ID (`work-...` or `batch-...`).

By value, one item:

```sh
curl -sS -X POST http://127.0.0.1:8080/api/v1/work \
  -H "Authorization: Bearer $FACTORY_API_TOKEN" -H 'Content-Type: application/json' \
  -d '{"source": "github", "external_id": "autobutler-org/quark#123",
       "external_url": "https://github.com/autobutler-org/quark/issues/123",
       "title": "add null check to the importer", "repos": ["autobutler-org/quark"]}'
```

By reference, a GitHub issue's URL: the server reads its title, body, repository and URL from GitHub with the
GitHub App (which needs **Issues: read**), and the item is `github` `autobutler-org/quark#123`, the same one the
webhook names:

```sh
curl -sS -X POST http://127.0.0.1:8080/api/v1/work \
  -H "Authorization: Bearer $FACTORY_API_TOKEN" -H 'Content-Type: application/json' \
  -d '{"ref": "https://github.com/autobutler-org/quark/issues/123", "state": "ready"}'
```

A batch, with a result per item by index:

```sh
curl -sS -X POST http://127.0.0.1:8080/api/v1/work:batch \
  -H "Authorization: Bearer $FACTORY_API_TOKEN" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: nightly-2026-11-30' \
  -d '{"items": [{"title": "rotate the staging certificates", "repos": ["autobutler-org/infra"]},
                 {"title": "bump the base image", "repos": ["autobutler-org/infra"], "state": "design"}]}'
```

From the CLI, `factory work enqueue --title ...` sends one item, `factory work enqueue <url>` one by reference, and
`factory work enqueue --from-file items.jsonl` a batch, one JSON item per line ([cli.md](cli.md)).

### Resolving a reference

An adapter may also implement `Resolver`, which the by-reference form uses:

```go
type Resolver interface {
    Source() string
    RefForm() string
    Resolve(ctx context.Context, ref string) (Change, error)
}
```

`Resolve` reads the item `ref` names from the tracker's API with the factory's own credential and returns it as an
`upsert` change with no state. It returns `adapters.ErrUnknownRef` for a reference that is not its own, so the API
tries the next resolver and, when none takes it, answers with every resolver's `RefForm`; an error wrapping
`work.ErrInvalid` for an item the tracker does not have; and one wrapping `adapters.ErrSourceUnavailable` when the
tracker cannot be read. The GitHub adapter resolves `https://github.com/OWNER/REPO/issues/NUMBER` with an
installation token that can only read that repository's issues, refuses an owner not in `--github-webhook-orgs`
(when it is set) before calling GitHub, and names the item by the repository's canonical case, as webhooks do. It
is registered (`referenceResolvers` in `cmd/factory/webhooks.go`) whenever a GitHub App is configured, with or
without the webhook secret.

## Writing an adapter

1. **A package** `internal/adapters/<source>` with a type that implements `Adapter`, and a `Config` for its secret
   and whatever the source needs (an allowlist, a status mapping). Nothing outside the package names the source's
   payload fields or headers.
2. **`Verify`** with the source's own scheme (an HMAC over the body, a signed JWT). Compare in constant time
   (`hmac.Equal`), and refuse everything when no secret is configured.
3. **`Parse`** reads the delivery ID the source keeps across its retries, then maps each event to `Change` values.
   Keep it pure: no API calls and no database. Anything that needs the database (which item recorded a pull
   request, whether a transition is legal) is decided by `Apply` and the work service. Return no changes for an
   event you do not map, and an error, with the delivery ID, for a payload you cannot read.
4. **Tests** in the package: recorded payloads in `testdata/`, one table case per row of the mapping, the
   signature check, and the refusals. A test through `api.New` with `dbtest.NewDB(t)` shows the deliveries reach
   the work service once each.
5. **Resolve**, optionally, so its items can be enqueued by URL (see [Resolving a reference](#resolving-a-reference)),
   tested against a fake of the tracker's API (GitHub's is `internal/codehost/fakegh`).
6. **Registration**: build the adapter in `cmd/factory` (`inputAdapters` in `webhooks.go`) from its configuration,
   with the secret in an environment variable only, and refuse a half-configured adapter with a usage error that
   names the missing setting. Add the chart values, the Secret to [operations.md](operations.md#secrets), the
   credential to [architecture/credentials.md](architecture/credentials.md), and the setup to this file.

A new kind of change goes in `internal/adapters` (`Change`, `Apply`) with its test, and is made through the work
service like the others.

## Not yet

- API tokens scoped to sources or repositories (`factory tokens create`), and recording the calling client or user
  instead of `api` as the actor of enqueued work: sign-in and tokens (#15).
- Counting API enqueues under `source="api"` with the webhooks' result labels: the metrics (#13).

- A counter of deliveries refused for their signature, with the metrics (#13).
- Writing back to the source (a comment when work fails or blocks, a label that mirrors the state): the outbound
  half of an adapter, a follow-up issue once inbound works end to end.
- A public HTTPS address for the cluster, so GitHub can reach `/webhooks/github` (#56).
- Listing stored deliveries from the CLI; the web UI's Adapters view (`/adapters`, backed by
  `GET /api/v1/adapters/deliveries`) lists and replays them.
