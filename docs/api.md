# HTTP API

`factory serve` serves JSON over HTTP. Routes under `/api/v1` need `Authorization: Bearer <token>` (an API token, the
shared `FACTORY_API_TOKEN`, or with sign-in on the ID token `factory login` obtained) or, with sign-in on, a sign-in
session's cookie
([Authentication and roles](#authentication-and-roles)). With the launcher on, cluster
workers send their own credential instead and reach only the worker protocol
([architecture/workers.md](architecture/workers.md#workload-identity)). `POST /webhooks/{source}` is authenticated by the sender's signature instead ([Webhooks](#webhooks)), and `/proxy/anthropic/*` (when enabled) is authenticated by a per-sandbox model proxy token ([Model proxy](#model-proxy)). Every other path outside `/healthz`, `/readyz` and `/metrics` serves the
web UI without a credential: a file of the build when the path names one, otherwise `index.html`, so the UI's own routes
(`/work/{id}`, `/workers`, `/adapters`, `/delivery`, `/new`) load. The UI uses the browser's sign-in session, or asks for an API token and sends it on its API calls. Every response carries an `X-Request-ID` header; send one
to have yours used instead.

## Authentication and roles

A person or script sends one of:

- an **API token** (`fat_` and 52 letters and digits), which an admin creates with `factory tokens create` or
  `POST /api/v1/tokens`. The server keeps only its SHA-256, shows the token once, and records the changes it makes as
  `token:<name>`.
- the **shared token**, `FACTORY_API_TOKEN`, the bootstrap admin: it creates the first API tokens. Its changes are
  recorded as `shared-token`. It stays until the last slice of #15 removes it.
- a **sign-in session**, with sign-in on ([Sign-in](#sign-in)): a cookie the browser gets by signing in with the
  OIDC provider. Its role comes from the person's groups, and its changes are recorded under their email (or their
  subject at the issuer, without one).
- an **ID token** from `factory login`, with sign-in and `--oidc-cli-client-id` on ([CLI sign-in](#cli-sign-in)), as
  the bearer token. It is the same person, role and actor as a sign-in session, and needs no CSRF token.

Authentication is on when the server has `FACTORY_API_TOKEN` or sign-in. A server with neither listens on loopback
only (unless started with `--allow-unauthenticated`), and a request there without an API token acts as the local
admin, recorded as `local`. An API token sent to it is still checked.

Each route needs one **scope**, its endpoint class. A token holds a set of scopes, given directly or by a **role**:

| Scope | Routes | `viewer` | `operator` | `admin` |
| --- | --- | --- | --- | --- |
| `work:read` | every `GET` under `/api/v1` but `/api/v1/tokens`: work, events, outputs, graphs, sandboxes and their logs, gate output, workers, status, doctor, adapter deliveries, delivery metrics | yes | yes | yes |
| `work:enqueue` | `POST /api/v1/work` and `POST /api/v1/work:batch` | no | yes | yes |
| `work:write` | every other write: `PATCH` an item, transitions, dependencies, replan, completing a wait step, recording an output, replaying an adapter delivery, recording a deployment or change failure, and the claim, stage, result, release, heartbeat, gate output upload and code host token routes a worker outside the cluster uses | no | yes | yes |
| `admin` | `POST`, `GET` and `DELETE` under `/api/v1/tokens`, `POST /api/v1/work/{id}/steal`, and exec sessions (`GET /api/v1/work/{id}/exec`) | no | no | yes |

A token scoped to `work:enqueue` alone, for a script that only files work, gets `403 insufficient_scope` everywhere
else. Neither the shared token nor an API token may act as a worker while the launcher is on
(`403 workload_identity_required`). A missing, unknown, malformed, revoked or expired token gets `401 unauthorized`
with a message that says how to get one that works; the server never echoes the token. Every `insufficient_scope`
refusal is also logged at warning level with the principal, the route and the scope it lacked.

`GET /api/v1/me` answers any authenticated caller, whatever its scopes: `200 {"name", "scopes", "via"}`, where `via` is
`session`, `sign-in` (an ID token from `factory login`), `token`, `shared` or `local`. A session also gets
`csrf_token` and `sign_out_url`.

## Sign-in

With `--oidc-issuer` set ([config.md](config.md#sign-in)), people sign in with the OIDC authorization code flow. These
routes answer without a credential, since they are how a person gets one:

| Route | Answer |
| --- | --- |
| `GET /auth/login?return_to=/path` | `302` to the issuer, with a fresh `state`, `nonce` and PKCE (`S256`) challenge. The attempt is kept for 10 minutes under its state's SHA-256, and the state goes in the cookie `__Host-factory_sign_in` (HttpOnly, Secure, SameSite=Lax). `return_to` must be a path on this server; anything else returns to `/`. |
| `GET /auth/callback?code=&state=` | The state must match the cookie and an attempt still waiting; it works once. The code is exchanged with the PKCE verifier, and the ID token is verified: signature against the issuer's JWKS, issuer, audience (the client ID), expiry and nonce. The person's role is the highest one any group in the token's `groups` claim maps to (`--oidc-roles`). Then a session starts: `302` to `return_to`, with the cookie `__Host-factory_session` (HttpOnly, Secure, SameSite=Strict, 12 hours). The server keeps only the session ID's SHA-256. |
| `POST /auth/logout` | Ends the session and clears its cookie: `204`. Needs the session's `X-CSRF-Token`. |

A request with a session cookie and no bearer token is authenticated by the session. Every write it makes (anything
but `GET` and `HEAD`) must carry the header `X-CSRF-Token` with the `csrf_token` from `GET /api/v1/me`, or it gets
`403 csrf_failed`. A session keeps the scopes its role had at sign-in until it expires; a person whose groups change
signs in again to pick them up. An expired or ended session gets `401 unauthorized` that says to sign in again, and
with sign-in on every `401` carries `"sign_in_url": "/auth/login"`.

The sign-in routes allow 20 requests a minute from one address and answer `429 rate_limited` with `Retry-After`
past that. When the TCP peer is in `--trusted-proxies`, the server reads `X-Forwarded-For` right-to-left, skipping
trusted proxy addresses, to find the client's address; otherwise it uses the TCP peer directly. A callback that fails answers `400 sign_in_failed` (a state that does not match the cookie, was already
used, or expired), `401 sign_in_failed` (the issuer refused, or its ID token failed verification; the reason is in
the server log) or `403 no_role` (no group maps to a role). Each says to sign in again at `/auth/login`.

### CLI sign-in

`factory login` ([cli.md](cli.md#signing-in)) signs a person in from a terminal by the OAuth device flow, against
the same issuer, with a public client of its own (`--oidc-cli-client-id`).

| Route | Answer |
| --- | --- |
| `GET /auth/cli` | Without a credential: `200 {"issuer", "client_id"}`, the issuer and the CLI's client. `404 sign_in_off` on a server without sign-in, `404 cli_sign_in_off` on one without `--oidc-cli-client-id`; each says what to use instead. |

The CLI then runs the device flow with the issuer itself and sends the ID token it gets as
`Authorization: Bearer <id token>`. The server verifies it on every request: signature against the issuer's JWKS,
issuer, audience (the CLI's client ID, so the web client's tokens are refused), expiry and a subject, then maps the
`groups` claim to a role as for a browser sign-in. An expired token, one from another issuer or for another
audience, or one with a bad signature gets `401 unauthorized` with `error="invalid_token"` in `WWW-Authenticate`
and a message that says to run `factory login` again; a person in no mapped group gets `403 no_role`. A change of
groups takes effect with the next ID token, at the latest when it is refreshed.

### API tokens

| Route | Body | Answer |
| --- | --- | --- |
| `POST /api/v1/tokens` | `{"name": "deploy-bot", "role": "operator"}` or `{"name", "scopes": ["work:enqueue"]}`, with optional `"sources": ["github"]`, `"repos": ["autobutler-org/quark"]`, and `"expires_at": "2027-01-01T00:00:00Z"` | `201` with the token's row and `"token": "fat_..."`, shown this once |
| `GET /api/v1/tokens` | | `200 {"tokens": [{"id", "name", "scopes", "sources", "repos", "created_by", "created_at", "expires_at", "revoked_at"}]}` by name, revoked and expired ones included, never a secret or hash |
| `DELETE /api/v1/tokens/{name}` | | `200` with the revoked row; the token is refused from the next request on. Revoking again keeps the first time. |

A name is lowercase letters, digits, `.`, `_` and `-`, at most 63, and is never reused, even after a revoke. Give a
role or scopes, not both; `expires_at` must be in the future and is optional. Optional `sources` and `repos` (each
`owner/name`, matched without regard to case) restrict `POST /api/v1/work`, `POST /api/v1/work:batch`,
`POST /api/v1/deployments` and `POST /api/v1/change-failures`: empty arrays allow any source or repository, and a
non-empty list refuses missing or unlisted values with `403 forbidden`.

## Health

| Route | Answer |
| --- | --- |
| `GET /healthz` | `200 {"status":"ok"}` while the process is up. |
| `GET /readyz` | `200 {"status":"ready"}` when the database answers and is fully migrated; `503` with code `not_ready` otherwise (returns the error detail on single-listener or internal listeners, and a generic `"not ready"` on the public listener when `--internal-addr` is set). |
| `GET /metrics` | The server's metrics in the Prometheus text format, without the token and without an `X-Request-ID` or access log line. Served on `--metrics-addr` alone when that flag is set. The catalog is in [observability.md](observability.md). |

Every response carries `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`. When `--public-url` uses
`https`, requests arriving over TLS or with `X-Forwarded-Proto: https` from a `--trusted-proxies` peer also receive
`Strict-Transport-Security: max-age=31536000; includeSubDomains`, and trusted `X-Forwarded-Proto: http` requests
(except `/healthz` and `/readyz`) receive `308 Permanent Redirect` to the `--public-url` host over HTTPS.

When `--internal-addr` is set, worker-only protocol routes (`POST /api/v1/workers`,
`POST /api/v1/workers/{id}/heartbeat`, `POST /api/v1/workers/{id}/claim`, `POST /api/v1/steps/{id}/stage`,
`POST /api/v1/steps/{id}/result`, `POST /api/v1/steps/{id}/release`, `PUT /api/v1/steps/{id}/output`, and
`POST /api/v1/work/{id}/codehost-token`) are mounted only on `--internal-addr` and answer `404` on `--addr`.

## Work

| Route | Body | Answer |
| --- | --- | --- |
| `POST /api/v1/work` | an item, see below | `201` with a new item, `200` with an existing one |
| `POST /api/v1/work:batch` | `{"items": [...]}`, 1 to 100 items, see below | `200 {"results": [...]}`, one per item, by index |
| `GET /api/v1/work?state=&source=&repo=&claimed_by=&mine=&limit=&cursor=` | | `200 {"items": [...], "next_cursor": "..."}`, by priority (highest first) then oldest first; `next_cursor` is empty on the last page; `limit` is at most 200 |
| `GET /api/v1/work/{id}` | | `200` item, with `allowed_transitions`: the states a transition may move it to now |
| `PATCH /api/v1/work/{id}` | `{"title"?, "body"?, "priority"?}` | `200` item |
| `POST /api/v1/work/{id}/transitions` | `{"to": "ready", "reason"?: "..."}` | `200` item |
| `GET /api/v1/work/{id}/events` | | `200 {"events": [...]}`, oldest first |
| `GET /api/v1/work/{id}/outputs` | | `200 {"outputs": [...]}` |
| `PUT /api/v1/work/{id}/dependencies/{blocked_by_id}` | | `204` |
| `DELETE /api/v1/work/{id}/dependencies/{blocked_by_id}` | | `204` |
| `GET /api/v1/work/{id}/graph` | | `200 {"graph", "steps", "edges"}`, the item's latest step graph; `404` before it is planned |
| `GET /api/v1/work/{id}/sandboxes` | | `200 {"sandboxes": [...]}`, the item's worker sandboxes that still exist, oldest first; see [Sandbox logs](#sandbox-logs) |
| `GET /api/v1/work/{id}/sandboxes/{name}/logs?tail=` or `?after=` | | `200` a read of the sandbox's worker log; see [Sandbox logs](#sandbox-logs) |
| `GET /api/v1/steps/{id}/output` | | `200` the combined output of the step's latest gate run, as `text/plain`; see [Gate output](#gate-output) |
| `POST /api/v1/work/{id}/claim` | none, or `{}` | `200` item: a person's local claim of a `ready` item; see [Local claims](#local-claims) |
| `POST /api/v1/work/{id}/release` | none, or `{"reason"?}` | `200` item, back in `ready`: the caller gives back its own local claim |
| `POST /api/v1/work/{id}/steal` | | `200` item: the caller (admin) takes an `in_progress` item from whoever works it; see [Local claims](#local-claims) |
| `GET /api/v1/work/{id}/exec?command=&sandbox=&tty=` | | A WebSocket exec session in the item's sandbox (admin); see [Exec sessions](#exec-sessions) |
| `POST /api/v1/work/{id}/replan` | | `200` with the new graph, planned with each repository's `.factory/config.toml` read again; `409 not_replannable` unless the item is `in_progress` or `in_review`; `422 invalid_request` when a config is missing or unusable; `503 config_unavailable` when the code host cannot be read |

`allowed_transitions` is in state table order, and leaves out a move the server would refuse for the item's
dependencies or outputs: `in_progress` while a dependency is unfinished, `completed` without a merged output or with
an open one. A client offers only these moves; the web UI does. It is read without a lock, so a move made meanwhile
can still make the transition answer `409` with the moves allowed then. Only the single-item read carries it.

`GET /api/v1/work` also filters on `claimed_by=<worker id>` or `mine=true` (items claimed locally by the calling
principal, returning an empty list when the caller has never claimed anything locally; combining `mine=true` with
`claimed_by` or sending a value other than `true`/`false` is `422 invalid_request`). States and transition rules are in
[architecture/work.md](architecture/work.md); the step graph, its states and the default template are in
[architecture/graph.md](architecture/graph.md).

## Local claims

A person takes work to their own machine (#12) with `POST /api/v1/work/{id}/claim` and no `worker_id`: the item
moves from `ready` to `in_progress`, held by the caller's **local worker**, a worker of kind `local` named after the
caller's principal (`token:<name>`, `shared-token` or `local`), which the server registers the first time. The
item's graph is handed over and its unfinished steps canceled, as for any local claim
([architecture/workers.md](architecture/workers.md#the-item-protocol-local-claims)). The `claimed` event records the
person as the actor and the worker in its payload. The claim has a lease like every other claim: unless something
heartbeats for that worker (`POST /api/v1/workers/{id}/heartbeat`), the reaper returns the item to `ready` when the
lease ends. Claiming an item that is not `ready` is `409 illegal_transition`.

`POST /api/v1/work/{id}/release` with no `worker_id` gives back the caller's own local claim (`released` event, the
person as the actor); anyone else's is `409 not_claimant`, and one whose lease ran out `409 lease_expired`.

`POST /api/v1/work/{id}/steal` (the `admin` scope) takes an `in_progress` item from whoever works it, a cluster
worker running one of its steps or another person's local claim, and gives it to the caller's local worker. The
graph is handed over, so a cluster worker finds its step missing from its next heartbeat and gets
`409 not_claimant` on its next report; a former local holder gets `409 not_claimant` too. The item stays
`in_progress`. The `stolen` event records the caller as the actor, `worker_id` (the caller's local worker) and
`from_workers` (the workers that held the item or a running step). An item that is not `in_progress`, or that the
caller already holds, is `409 not_stealable`.

With a `worker_id`, `claim` and `release` are the item protocol of a worker outside the cluster, unchanged.

## Exec sessions

`GET /api/v1/work/{id}/exec` (the `admin` scope) opens a shell, or runs a command, in the sandbox of the worker that
holds the item, and bridges it to the caller over a WebSocket (#12). The server runs it through
`sandbox.Runtime.Exec`, the Kubernetes exec API under its own ServiceAccount (`pods/exec`), so people need no cluster
credentials.

- **Query.** `command` once per word (none means `/bin/sh`); `tty=true` for a terminal (stderr then arrives as
  stdout); `sandbox=<name>` to choose when several sandboxes work the item.
- **Which sandbox.** Only the sandbox of a cluster worker that holds a running step of the item's current graph,
  and only while that sandbox runs and serves the item (its key starts with the item's ID). A `ready` item, one
  between steps, one held under a local claim, or a sandbox that is pending or serves another item is
  `409 no_sandbox`, with the reason. Several holders and no `sandbox` is `422 invalid_request` naming them. Without
  the launcher, `503 sandboxes_not_configured`.
- **History.** Once the sandbox is chosen, an `exec_started` event records the caller, `sandbox`, `command` and
  `tty`; when the session ends, however it ends, `exec_ended` records `sandbox`, `duration_seconds`, `exit_code` (-1
  when the command did not exit on its own) and `error`. What is typed and printed is not recorded. Both are also
  logged.
- **Protocol.** After the handshake every message is binary and its first byte is its channel: `0` input, client
  to server (a lone `0` closes the command's input); `1` stdout and `2` stderr, server to client; `3` the last
  message, `{"exit_code": n, "error"?: "..."}` as JSON. The client closing the connection ends the session. A
  session lasts at most an hour. The terminal size is not sent, so a TTY keeps the remote default.
- **Refusals** before the handshake are ordinary JSON errors with their status.

## Workers

`GET /api/v1/workers` lists the workers by name, each with `holds`: what it holds now, an item claimed whole
(`{"work_item_id", "title"}`) or a running step (`{"work_item_id", "title", "step_id", "step_key"}`).

`GET /api/v1/status` is the factory at a glance:
`{"counts": {<every state>: n}, "workers": {"active": n, ...}, "oldest_ready": item | null, "recent_failures": [items]}`.
`oldest_ready` is the item that has waited in `ready` longest; `recent_failures` are the five latest `failed`
items, newest first. `factory status` prints it.

`GET /api/v1/admin/doctor` answers `200 {"version": "...", "checks": [{"name", "status", "detail"?, "fix"?, "command"?}]}`
with the server's version and its own checks (database, code host credential, sandbox runtime, an active cluster
worker), each `pass`, `fail` or `skip`. A failing check is still a `200`. `factory doctor` reads it; the checks are in
[cli.md](cli.md#factory-doctor).

Cluster workers claim steps (`POST /api/v1/workers/{id}/claim`) and report on them under
`/api/v1/steps/{id}/` (`stage`, `result`, `release`, `preview`, and `PUT output` for a gate's output); adapters complete wait steps with
`POST /api/v1/steps/{id}/complete`. Developers claim whole items under `/api/v1/work/{id}/` (`claim`, `stage`,
`result`, `release`, `outputs`). Either kind of claimant gets code host tokens, and the identity to commit as, from
`POST /api/v1/work/{id}/codehost-token`. All of it is specified in [architecture/workers.md](architecture/workers.md), with
the error codes workers handle (`not_claimant`, `lease_expired`, `worker_not_active`, `not_waiting`). A step claim
carries `trace`, the W3C trace context of the attempt; every route accepts a `traceparent` header and continues
that trace ([observability.md](observability.md#traces)).

## Model proxy

When `ANTHROPIC_API_KEY` is set on `factory serve` (#81), the server mounts an Anthropic API reverse proxy at
`/proxy/anthropic/` outside `/api/v1`, and `POST /api/v1/workers` (pod registration) includes `model_proxy_token`
(`fmp_...`) and `model_proxy_path` (`"/proxy/anthropic"`) in its response once.

- **Authentication.** Requests to `/proxy/anthropic/*` send the per-sandbox token in `X-Api-Key` (or
  `Authorization: Bearer`). Worker credentials (`fwc_...`), API tokens (`fat_...`), the shared token, and session
  cookies are refused with `401 unauthorized`. Conversely, `fmp_...` tokens are refused with `401 unauthorized` on
  every `/api/v1/*` route.
- **Scope and revocation.** The token is accepted only while the worker is not `gone` and holds a live lease on an
  `implement`, `review`, or `fix` step. Completing the step, losing the lease, registering a new pod for the sandbox,
  or marking the worker `gone` revokes it immediately.
- **Forwarding.** The server strips `/proxy/anthropic`, removes incoming `X-Api-Key`, `Authorization`, `Cookie`, and
  `X-Forwarded-*` headers, injects its own `ANTHROPIC_API_KEY`, caps request bodies at 32 MiB, clears the per-request
  write deadline, and streams upstream responses (including SSE) unbuffered. When `ANTHROPIC_API_KEY` is unset,
  `/proxy/anthropic/*` is not mounted and returns `404`.

## Previews

Live previews of in-review work (#29) run in dedicated preview sandboxes and are tracked per work item. Internal pod
IPs are kept in Postgres only and never returned in API responses.

### List an item's previews: `GET /api/v1/work/{id}/previews`

Needs `work:read`. Returns `200 {"previews": [...]}` ordered newest first. Each preview includes `id`, `work_item_id`,
`step_id`, `repo`, `branch`, `commit_sha`, `pod_name`, `port`, `url`, `state` (`starting`, `ready`, `stopped`, or
`failed`), `stop_reason`, `created_at`, `ready_at`, `expires_at`, `stopped_at`, `first_opened_by`, and
`first_opened_at`.

### Start or restart a preview: `POST /api/v1/work/{id}/previews/start`

Needs `work:write`. Optional body `{"repo": "owner/name"}` (required when the item has preview steps for multiple
repositories). Stops any active preview for that repository with reason `"restarted"`, resets the repository's
`preview` step to `ready` so the launcher starts a fresh preview sandbox, and answers `200 {"step": ...}`.

### Stop active previews: `POST /api/v1/work/{id}/previews/stop`

Needs `work:write`. Optional body `{"repo": "owner/name", "reason": "..."}`. Stops active previews for the repository
(or all active previews on the item when `repo` is omitted), cancels their running `preview` steps, records
`preview_stopped` events, and answers `200 {"stopped": [...]}`.

### Report preview status (worker-only): `POST /api/v1/steps/{id}/preview`

Worker-only route (mounted on the worker mux and excluded when `--internal-addr` splits worker routes off the public
listener). Body: `{"worker_id", "port", "branch", "commit_sha", "state": "starting" | "ready", "ttl"?}`. Requires the
claimant holding a live lease on the `preview` step, uses the server-verified pod name and IP bound at registration,
updates the preview row and step stage, records `preview_started` or `preview_ready`, and answers `200` with the
updated preview.

## Sandbox logs

Read-only views of the worker sandboxes the launcher ran for an item, for the web UI. They need the launcher
(`factory serve --launcher`); without it both answer `503 sandboxes_not_configured`.

**What this exposes, and to whom.** A worker's log carries the agent transcript: the model's text, the commands it
ran and their output, and the contents of files it read. The worker never logs its own tokens, but a session can
print anything it can read in the sandbox (#48). These routes need `work:read`, so every viewer can read them, and
the server logs each read in its access log.

### List an item's sandboxes: `GET /api/v1/work/{id}/sandboxes`

```json
{"sandboxes": [
  {"name": "worker-3kq9x2m7a1bz", "key": "<item id>/autobutler-org/quark", "repo": "autobutler-org/quark",
   "image": "ghcr.io/autobutler-org/factory-worker:0.4.0", "phase": "running", "created": "2026-11-20T10:00:00Z"}
]}
```

One entry per sandbox (Kubernetes Job) whose sandbox key starts with `<id>/`, live or ended, oldest first. `name` is
what the log route takes; it is also the worker's name in `GET /api/v1/workers`. `key` is the chain's sandbox key,
the `sandbox_key` of its steps in `GET /api/v1/work/{id}/graph`, and `repo` is the key without the item ID. A chain
can have more than one sandbox over time (a new one after the last ended). `phase` is `pending`, `running`,
`succeeded` or `failed`. An ended sandbox stays listed, with a readable log, until Kubernetes deletes its Job an
hour after it ends; the launcher removes a live one once its chain has nothing to run. An unknown item, or one with
no sandboxes left, answers `200 {"sandboxes": []}`.

### Read a sandbox's log: `GET /api/v1/work/{id}/sandboxes/{name}/logs`

Query, one of:

- `tail=N` (1 to 5000, default 500 when neither is sent): the last `N` lines.
- `after=<cursor>`: the lines after the `cursor` of an earlier response. Follow a running sandbox by polling
  with the cursor of the last response.

```json
{
  "sandbox": {"name": "worker-3kq9x2m7a1bz", "key": "...", "repo": "autobutler-org/quark", "image": "...", "phase": "running", "created": "..."},
  "lines": [
    {"time": "2026-11-20T10:00:01.123456789Z", "text": "{\"time\":\"...\",\"level\":\"INFO\",\"msg\":\"claimed a step\"}"},
    {"time": "2026-11-20T10:00:02.5Z", "text": "...", "truncated": true}
  ],
  "cursor": "1763632802500000000-1",
  "more": false,
  "pending": null
}
```

- `lines` are oldest first, each the worker container's output line (stdout and stderr together) without its
  newline, with the time the container runtime received it. Worker lines are JSON (`log/slog` records and the
  agent CLI's stream-json events) but are passed through as text. A line over 16 KiB is cut there and has
  `"truncated": true`; the field is left out otherwise.
- `cursor` is opaque: send it back as `after` unchanged. Reading with it returns exactly the lines after the last one
  this response returned, none repeated and none skipped, however much time passed. With nothing new, `lines` is
  `[]` and `cursor` is the same as the one sent.
- `more` is true when a cap stopped the read before the end of the log: at most 5000 lines and 1 MiB of line text
  per response. Read again with `cursor` at once to get the rest.
- `pending` is set when the worker container has not started, so there is no log yet:
  `{"reason": "ContainerCreating", "message": "..."}`, the container's waiting reason (`ImagePullBackOff`,
  `NoPod` while the Job has not created its pod, and so on). `lines` is then `[]` and `cursor` is `""`: poll again
  with `tail`, not `after`.
- `sandbox.phase` says whether to keep polling: once it is `succeeded` or `failed` the log is complete.

`404 sandbox_not_found` means the item has no such sandbox: it ended and was removed, and its log with it, or the
name belongs to another item's sandbox. The message says so; list the item's sandboxes again. `422 invalid_request`
for a `tail` out of range, a cursor this server did not write, or both `tail` and `after`.

There is no streamed response. Following is polling, every few seconds like the rest of the UI: each read is one
bounded request well inside the server's 60 second response limit ([config.md](config.md)), and a cursor carries
nothing on the server, so polling survives a restart of either side.

## Gate output

When a worker runs a repository's gate (the `gate` step, and the gate inside `fix`), it uploads the gate's combined
stdout and stderr with `PUT /api/v1/steps/{id}/output` ([architecture/workers.md](architecture/workers.md#keep-a-gates-output-put-apiv1stepsidoutputworker_id)),
passed or failed, before it reports the result. The server keeps it in Postgres, in `step_outputs`, so it outlives
the sandbox.

### Read a step's gate output: `GET /api/v1/steps/{id}/output`

`200` with the output as it was printed, `Content-Type: text/plain; charset=utf-8`, `X-Content-Type-Options: nosniff`,
and `Last-Modified` set to when it was stored. `404 not_found` when the step has none: it has not run a gate, its
output was deleted, or there is no such step. Find the step ID, and whether it has an output, in
`GET /api/v1/work/{id}/graph` (`step_outputs`). The web UI links to it from the step on the work item's page.

```sh
curl -sS -H "Authorization: Bearer $FACTORY_API_TOKEN" http://127.0.0.1:8080/api/v1/steps/$STEP/output
```

- **Size.** At most 5 MiB per step. A gate that prints more keeps its first and last 2.5 MiB or so, each cut at a
  line break, with a line between them: `[... N bytes of output cut here; the first A and the last B bytes are kept ...]`.
- **Which run.** One output per step: the latest gate run replaces an earlier one, including the second gate run of
  a `fix` that repaired its own gate.
- **How long.** 30 days. Outputs older than that are deleted whenever a new one is stored, and with their step.
- **The reason.** A failed gate's reason, on the step's result event and the item's `state_reason`, carries the
  lines that look like failures (`--- FAIL`, `FAIL`, `panic:`, `error:`, `Error:`, compiler diagnostics) with a few
  lines of context, then the last 3000 bytes, then this route's path. The lines are a heuristic; the output here
  is the source of truth.

**What this exposes, and to whom.** Gate output is whatever the repository's build and tests print, which can include
file contents, environment details or anything a test logs. The gate runs without the worker's credentials or the
model key ([architecture/worker.md](architecture/worker.md#the-session-boundary)), but the factory does not scan
the output. As with the sandbox logs, it needs `work:read`, so every viewer can read it; a worker credential cannot.
The server logs each read in its access log.

### Enqueueing work

`POST /api/v1/work` takes work by value, or by reference (below):

```json
{
  "source": "github",
  "external_id": "autobutler-org/quark#123",
  "external_url": "https://github.com/autobutler-org/quark/issues/123",
  "title": "add null check to the importer",
  "body": "...",
  "repos": ["autobutler-org/quark"],
  "state": "ready",
  "priority": 0,
  "blocked_by": ["<work item id or source:external_id>"],
  "requires": ["claude"],
  "kind": "feature",
  "fixes_output_id": null
}
```

Only `title` is required. `requires` lists the capabilities a worker needs to be handed the item. `kind` is
`feature` (the default), `fix` or `chore`. A `fix` may name the output (`GET /api/v1/work/{id}/outputs`) it repairs in
`fixes_output_id`; that records a change failure against the deployment that shipped the output ([dora.md](dora.md)),
and `fixes_output_id` on any other kind is `422 invalid_request`. `state` is `design` or `ready` (default `ready`). Unknown fields are refused, as are a title over 1 KiB and a body over 256 KiB.
When the server has an owners allowlist (`--github-webhook-orgs`, [config.md](config.md)), every entry of `repos`
must be `owner/name` with one of those owners, or the item is `422 invalid_request`. When the caller's API token
restricts `sources` or `repos`, an item with a missing or unlisted source or repository is `403 forbidden` (per item
on `POST /api/v1/work:batch`, and after resolving `ref` on by-reference enqueues).
Enqueueing an existing `(source, external_id)` returns that item with `200`, refreshing title and body only while
it is in `design` or `ready`; it never changes the item's state. For work with no `source`, send an
`Idempotency-Key` header: a repeat with the same key returns the first item and creates nothing. The response is:

```json
{"item": {...}, "created": true, "changed": true, "reason": ""}
```

`changed` is false and `reason` says why when an existing item was left as it was.

```sh
curl -sS -X POST http://127.0.0.1:8080/api/v1/work \
  -H "Authorization: Bearer $FACTORY_API_TOKEN" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: nightly-2026-11-18' \
  -d '{"title": "rotate the staging certificates", "repos": ["autobutler-org/infra"]}'
```

`POST /api/v1/work:batch` takes `{"items": [...]}`, 1 to 100 items of the same shape, and makes each on its own, so
an invalid item does not stop the rest. It answers `200` with one result per item, in order:

```json
{"results": [
  {"index": 0, "status": 201, "item": {...}, "created": true, "changed": true, "reason": ""},
  {"index": 1, "status": 422, "error": {"code": "invalid_request", "message": "invalid input: title is required"}}
]}
```

`status` and `error` are what `POST /api/v1/work` would have answered for that item alone. An item may be a
reference too. The batch itself is
refused only when it cannot be read (`400 malformed_request`) or holds no items or more than 100
(`422 invalid_request`). With an `Idempotency-Key` header, item `i` is made with the key `<key>/<i>`, so a retried
batch returns the items the first one made.

**By reference**, the caller sends a tracker URL and the server reads the rest from the tracker, with its own
credential for it:

```json
{"ref": "https://github.com/autobutler-org/quark/issues/123", "state": "ready"}
```

The input adapter that recognizes the URL fills `source`, `external_id`, `external_url`, `title`, `body` and
`repos`, so the item is the one a webhook for the same issue names; `state`, `priority`, `blocked_by` and
`requires` may still be given, and the fields the tracker fills may not (`422 invalid_request`). GitHub resolves
`https://github.com/OWNER/REPO/issues/NUMBER` when the server has a GitHub App
([adapters.md](adapters.md#the-api-input-adapter)). A URL no adapter recognizes, or an issue GitHub does not have,
is `422 invalid_request`, whose message lists the forms the server takes; `502 source_unavailable` when the tracker
cannot be read (no installation token for the repository, or GitHub failed).

Each call to either route is recorded in `inbound_events` under source `api`, like a webhook delivery: the delivery
ID is `work-<random>` or `batch-<random>`, the caller is in `actor`, and the result is `applied` when any item was
created or changed, `ignored` when none was, `rejected` when every item was refused, or `error` when the database
failed. The server logs each call's delivery ID with its result, and `factory adapters replay --source api <id>`
runs a recorded call again ([adapters.md](adapters.md#the-api-input-adapter)).

## Deployments and change failures

The delivery metrics ([dora.md](dora.md)) need to know when a change reached production and when one failed there.
GitHub deployments and releases arrive through the [webhook](#github-events); these routes are for pipelines that do
not use GitHub deployments and for incident tools. Like an enqueue, each call needs the API token, is recorded in
`inbound_events` under source `api` (delivery IDs `deployment-<random>` and `failure-<random>`, replayable), is
checked against the token's optional `sources` and `repos` limits (`403 forbidden`, using the default source `api`
when `source` is omitted), and its `repo` must be owned by an owner in `--github-webhook-orgs` when that is set.

| Route | Body | Answer |
| --- | --- | --- |
| `POST /api/v1/deployments` | a deployment, see below | `200 {"deployment", "changed", "reason"}` |
| `POST /api/v1/change-failures` | a failure, see below | `201 {"change_failure", "created": true}` for a new one, `200` with `"created": false` for one recorded before |

```json
{"repo": "autobutler-org/quark", "environment": "production", "status": "success", "sha": "9fceb02",
 "started_at": "2026-11-02T09:58:00Z", "finished_at": "2026-11-02T10:00:00Z",
 "source": "argo", "external_id": "run-1234", "external_url": "https://..."}
```

`repo`, `environment` and `status` (`success` or `failure`) are required; `finished_at` defaults to now and `source` to
`api`. `(source, external_id)` identifies the deployment: sending it again with the same status and time changes
nothing (`"changed": false` with a reason), and with a new status or time updates it. Without `external_id`, send an
`Idempotency-Key` header, which stands in for it; with neither the call is `422 invalid_request`. A deployment to an
environment that is not production for the repository is not stored: `"deployment": null`, `"changed": false` and a
reason that says how to count it.

```json
{"repo": "autobutler-org/quark", "detected_at": "2026-11-02T11:00:00Z", "deployment_id": 42,
 "fix_work_item_id": "b2e9...", "source": "pager", "external_id": "INC-77", "note": "checkout is down"}
```

Only `repo` is required, with `external_id` or an `Idempotency-Key`. `detected_at` defaults to now. Without
`deployment_id` the failure blames the successful production deployment that was live when it was detected (the last
one finished by then), if any; a `deployment_id` of another repository, or an unknown `fix_work_item_id`, is
`422 invalid_request`. A failure is resolved by the next successful production deployment, as [dora.md](dora.md)
describes; one recorded after that deployment is resolved at once.

## Delivery metrics: `GET /api/v1/metrics/dora`

`GET /api/v1/metrics/dora?repo=&from=&to=&group_by=` returns the delivery metrics of one repository over the window
`[from, to)`, computed from the database alone ([dora.md](dora.md) defines each figure). `repo` is required; `from`
and `to` are RFC 3339 times, `to` defaulting to now and `from` to 30 days before `to`; `group_by` is empty,
`claimant_kind`, `source` or `week`. A missing `repo`, a malformed time, a window that does not end after it starts,
or another `group_by` is `422 invalid_request`. The answer is `200`:

```json
{
  "repo": "autobutler-org/quark", "from": "2026-11-02T00:00:00Z", "to": "2026-11-09T00:00:00Z", "group_by": "week",
  "total": {
    "deployments": 2, "deployment_frequency": 0.2857,
    "lead_time": {"count": 2, "median": 14400, "p90": 43200}, "lead_time_end": "deployed",
    "segments": {"design": {...}, "queue": {...}, "build": {...}, "review": {...}, "release": {...}},
    "flow": {...}, "change_failure_rate": 0.3333,
    "recovery_time": {"count": 1, "median": 3600, "p90": 3600}, "open_failures": 0,
    "rework_rate": 0, "items": ["<work item id>", ...]
  },
  "groups": [{"group": "2026-11-02", ...}],
  "missing": []
}
```

Durations are seconds and frequency is per day. A figure with nothing to compute from is `null`, and so are the
deployment-based ones while the repository has no deployment recorded; then `lead_time_end` is `merged` and `missing`
says how to wire deployments in. `items` are the work items behind the figures, so an outlier can be opened.

## Webhooks

`POST /webhooks/{source}` takes one delivery from a tracker's webhook and hands it to the input adapter for that
source (`internal/adapters`, #7). It needs no API token: each adapter checks its source's signature instead. The
GitHub adapter is `POST /webhooks/github`, served when `FACTORY_GITHUB_WEBHOOK_SECRET` is set
([config.md](config.md)); any other source answers `404 not_found`. What each GitHub event does is in
[GitHub events](#github-events).

The checks run in this order, and the first that fails answers:

| Check | Answer when it fails |
| --- | --- |
| Size: the body is at most 1 MiB | `413 body_too_large` |
| Signature: the adapter verifies it | `401 bad_signature`; nothing is stored, the server logs it |
| Rate: at most 600 deliveries a minute per source, per server replica | `429 rate_limited` |
| Replay: the adapter reads the delivery's ID, which is stored in `inbound_events` | `200 {"result": "replay"}` for an ID already processed or being processed; `400 malformed_request` when there is no ID |
| Parse: the adapter turns the delivery into changes | `400 malformed_request`; stored as `rejected` with the reason |
| Apply: the changes go through the work service, as the adapter | `200 {"result": "applied" or "ignored", "reason": "..."}`; `500 internal` when the database fails, stored as `error` |

A change the state machine refuses, or one about an item the factory does not track, is `ignored` with the reason,
not an HTTP error, so the sender does not retry it forever. A delivery is `applied` when any of its changes did
something; `reason` lists the ones that did nothing. A delivery stored as `error` is applied again when the sender
delivers it again; any stored delivery can be applied again with `factory adapters replay`
([Replay a stored delivery](#replay-a-stored-delivery-post-apiv1adapterssourcedeliveriesidreplay)). The signature check comes before the rate limit, so a request without the secret cannot spend a
source's budget. Every delivery that passes the signature is kept in `inbound_events`
([architecture/work.md](architecture/work.md#tables)) with its headers (less `Authorization` and `Cookie`) and payload.

### GitHub events

The GitHub adapter (`internal/adapters/github`) takes GitHub's webhook with content type `application/json`, checks
`X-Hub-Signature-256` with the secret, takes `X-GitHub-Delivery` as the delivery ID, and refuses (stores as
`rejected`) a delivery from a repository whose owner is not in `--github-webhook-orgs`. An issue is the item
`owner/repo#number` of source `github`, and becomes factory work only once it carries a state label
(`--github-label-prefix`, default `factory:`, plus `design`, `ready` or `blocked`).

| GitHub event | Change |
| --- | --- |
| `issues` labeled `factory:design` or `factory:ready` | Create or refresh the item, then move it to that state |
| `issues` labeled `factory:blocked` | Move to `blocked` |
| `issues` unlabeled `factory:blocked` | Move to `ready` if the issue still has `factory:ready`, otherwise `design` |
| `issues` edited, with a state label | Refresh title and body (only while `design` or `ready`) |
| `issues` closed as completed | Move to `completed` (refused unless every output has merged) |
| `issues` closed as not planned (or duplicate) | Move to `wont_fix` |
| `issues` reopened | Move to `design` |
| `issue_dependencies` `blocked_by_added` / `blocked_by_removed` | Add or remove the dependency; the `blocking_*` copy of the same link is left alone |
| `pull_request` opened (not a draft) or ready for review | Record the output `open` on the item that has not recorded it, named by a closing keyword (`Closes #12`, `fixes owner/repo#12`); the item's state then follows the output rules, `in_review` once its worker or claimant is done |
| `pull_request_review` submitted requesting changes | Move the item that recorded the pull request to `in_progress` |
| `pull_request` closed, merged | Record the output `merged` (`work.Service.ObservePull`); the item completes once every output has landed |
| `pull_request` closed, not merged | Record the output `closed`; an item being worked moves to `blocked` |
| `pull_request` closed, merged, with a body line `Reverts owner/repo#N` | Also record a change failure against the deployment that shipped that pull request ([dora.md](dora.md)) |
| `deployment_status` `success`, `failure` or `error` | Record a production deployment ([Deployments and change failures](#deployments-and-change-failures)) |
| `release` published (not a draft or prerelease) | Record a successful deployment to the environment `release` |

A merge or close goes through the same `work.Service.ObservePull` as the launcher's poll
([architecture/workers.md](architecture/workers.md#polling-the-code-host)), so whichever sees it second changes
nothing. Checks and approvals are left to the poll. Any other event, such as `ping`, is stored as `ignored`.

### List stored deliveries: `GET /api/v1/adapters/deliveries`

Needs the `work:read` scope. Lists the server's configured adapter sources (plus `api`, sorted) and recent stored
delivery metadata from `inbound_events`, newest first, omitting `headers` and `payload` bytes.

Query parameters (all optional):

- `source`: filter by source name (such as `github` or `api`).
- `result`: filter by result (`applied`, `ignored`, `rejected`, `error`, or `processing` for deliveries still in flight
  whose `result` is `NULL`).
- `limit`: positive integer, default `50`, capped at `200`.

An invalid `limit` or unknown `result` answers `422 invalid_request`. The answer is `200`:

```json
{
  "adapters": ["api", "github"],
  "deliveries": [
    {
      "source": "github",
      "delivery_id": "12345678-90ab-cdef-1234-567890abcdef",
      "received_at": "2026-11-20T10:00:00Z",
      "processed_at": "2026-11-20T10:00:01Z",
      "result": "applied",
      "error": "",
      "actor": ""
    }
  ]
}
```

### Replay a stored delivery: `POST /api/v1/adapters/{source}/deliveries/{id}/replay`

Takes the delivery back whatever became of it (`applied`, `ignored`, `rejected`, `error`, or never finished because
the server stopped while applying it), parses its stored headers and payload with the source's adapter again, and
applies the changes. The signature is not checked again: it was when the delivery came, and the secret may have
been rotated since. Needs the API token like every `/api/v1` route. `factory adapters replay` calls it. Source
`api` is a recorded enqueue call, which is enqueued again with the `Idempotency-Key` it was sent with.

`200 {"result": "applied" | "ignored" | "rejected", "reason": "..."}`, recorded in `inbound_events` like a
delivery; `404 not_found` for a delivery that was never stored; `503 adapter_not_configured` when the server has no
adapter for the source; `500 internal`, recorded as `error`, when the database fails. While a replay runs, the same
delivery from the sender is a replay and changes nothing.

## Errors

Every error has the same shape:

```json
{"error": {"code": "illegal_transition", "message": "...", "request_id": "...", "current_state": "design", "allowed": ["ready", "blocked", "wont_fix"]}}
```

| Status | `code` | When |
| --- | --- | --- |
| 400 | `malformed_request` | The body is not JSON, has unknown fields, or has trailing data; or a webhook delivery its adapter cannot read. |
| 401 | `bad_signature` | A webhook delivery whose signature is missing or does not match the adapter's secret. |
| 401 | `unauthorized` | Missing or wrong bearer token; an API token that is malformed, unknown, revoked or expired; an ID token from `factory login` that is expired or fails verification; or a worker's ServiceAccount token or credential that was refused. |
| 400 | `sign_in_failed` | A sign-in callback whose state does not match this browser's, or was used or expired; `401` when the issuer refused or its ID token failed verification. |
| 403 | `csrf_failed` | A write with a sign-in session that lacks the session's `X-CSRF-Token`. |
| 403 | `no_role` | A person signed in, in the browser or with `factory login`, but is in no group `--oidc-roles` maps. |
| 404 | `sign_in_off`, `cli_sign_in_off` | `GET /auth/cli` on a server without sign-in, or without `--oidc-cli-client-id`. |
| 429 | `rate_limited` | Too many sign-in requests from one address in a minute. |
| 403 | `insufficient_scope` | The credential lacks the route's scope. Carries `required_scope`; see [Authentication and roles](#authentication-and-roles). |
| 404 | `not_found` | No such route, item, dependency, step, graph, or input adapter. |
| 404 | `sandbox_not_found` | The item has no such sandbox: it ended and was removed, with its log. |
| 409 | `illegal_transition` | The state machine forbids the move. Carries `current_state` and `allowed`. |
| 409 | `unfinished_dependencies` | Work would start while an item it is blocked by is unfinished. |
| 409 | `outputs_pending` | Completing an item with no merged output or an open one. |
| 409 | `no_outputs` | A worker finished without recording an open or merged output. |
| 409 | `output_conflict` | The output already belongs to another item. |
| 409 | `not_claimant`, `lease_expired`, `worker_not_active` | Worker protocol; see [architecture/workers.md](architecture/workers.md#errors). |
| 409 | `not_waiting` | Completing a step that is not a wait step waiting for its event. |
| 409 | `no_sandbox` | An exec session into an item no cluster worker's running sandbox is working now. |
| 409 | `not_stealable` | Stealing an item that is not `in_progress`, or that the caller already holds. |
| 409 | `not_replannable` | Replanning an item that is not `in_progress` or `in_review`. |
| 403 | `repo_not_allowed` | A code host token was asked for a repository the claim does not cover. |
| 403 | `forbidden`, `workload_identity_required` | An API token writing outside its configured `sources` or `repos` limits, a worker credential acting outside its own worker and chain, or the shared token acting as a worker while the launcher is on; see [architecture/workers.md](architecture/workers.md#workload-identity). |
| 409 | `already_registered` | A worker pod registering a second time. |
| 503 | `sandboxes_not_configured` | A sandbox route on a server started without `--launcher`. |
| 503 | `adapter_not_configured` | Replaying a delivery for a source the server has no input adapter for. |
| 503 | `codehost_not_configured` | `POST /api/v1/work/{id}/codehost-token` on a server started without a GitHub App. |
| 429 | `rate_limited` | A source sent more webhook deliveries in a minute than the server takes. |
| 413 | `body_too_large` | The body is over 1 MiB, or a gate output upload is over 5 MiB. |
| 422 | `invalid_request` | The body parsed but a value is invalid, including an unknown `blocked_by`, or a token's unknown role or scope, taken name, or past expiry. |
| 503 | `config_unavailable` | Replanning while the code host cannot be read; retry later. |
| 502 | `source_unavailable` | Enqueueing by reference while the tracker cannot be read; retry later. |
| 503 | `not_ready` | From `/readyz` only. |
| 500 | `internal` | Anything else; the server log has the details under the same request ID. |

A request whose path exists but whose method does not is answered `405` by Go's router with a plain-text body.
