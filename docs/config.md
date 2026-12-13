# Configuration

Every flag can also be set with an environment variable named `FACTORY_` plus the flag name in upper case, with
dashes turned into underscores: `--database-url` is `FACTORY_DATABASE_URL`. A flag given on the command line
wins over the environment.

## `factory serve`

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `--addr` | `FACTORY_ADDR` | `127.0.0.1:8080` with authentication off, `:8080` with it on | Address the HTTP API listens on. |
| `--internal-addr` | `FACTORY_INTERNAL_ADDR` | unset | Separate listen address for internal cluster traffic (including worker-protocol routes). When set, `--addr` excludes worker-only routes (`404`) and returns a generic `"not ready"` error on `/readyz` failures. |
| `--metrics-addr` | `FACTORY_METRICS_ADDR` | unset | Separate listen address serving only `GET /metrics`. When set, `/metrics` is not served on `--addr`. |
| `--trusted-proxies` | `FACTORY_TRUSTED_PROXIES` | unset | Comma-separated CIDRs of reverse proxies whose `X-Forwarded-For` and `X-Forwarded-Proto` headers are trusted (empty trusts none). Used for per-client sign-in rate limiting, HSTS, and HTTP-to-HTTPS redirects. |
| `--allow-unauthenticated` | `FACTORY_ALLOW_UNAUTHENTICATED` | `false` | Serve on a non-loopback `--addr` with authentication off. Anyone who reaches the server is admin; it logs a warning at startup. |
| `--database-url` | `FACTORY_DATABASE_URL` | none, required | Postgres URL, for example `postgres://factory:factory@127.0.0.1:5432/factory?sslmode=disable`. |
| `--lease` | `FACTORY_LEASE` | `5m` | How long a claim lasts without a heartbeat. A worker silent this long is marked gone. |
| `--stuck-after` | `FACTORY_STUCK_AFTER` | `3h` | A claim with no stage report for this long is revoked and counted as an attempt. |
| `--max-attempts` | `FACTORY_MAX_ATTEMPTS` | `3` | Failed attempts before a step (and so its item), or a locally claimed item, is `failed`. |
| `--retry-delay` | `FACTORY_RETRY_DELAY` | `1m` | How long a retried step or item waits before it is handed out again. |
| `--github-app-id` | `FACTORY_GITHUB_APP_ID` | unset | GitHub App that mints workers' repository tokens. Set it together with `--github-app-key-file`, or leave both unset. |
| `--github-app-key-file` | `FACTORY_GITHUB_APP_KEY_FILE` | unset | Path to the App's PEM private key. Read once at startup and never logged. |
| `--github-api-url` | `FACTORY_GITHUB_API_URL` | `https://api.github.com` | GitHub REST API base URL; for GitHub Enterprise, `https://<host>/api/v3`. Off github.com workers commit as `factory`, not the App's bot ([commit identity](architecture/codehost.md#commit-identity)). |
| none | `FACTORY_GITHUB_WEBHOOK_SECRET` | unset | The GitHub webhook's secret. When set, `POST /webhooks/github` takes GitHub's deliveries ([api.md](api.md#github-events)), and `--github-webhook-orgs` is required. Environment only. |
| `--github-webhook-orgs` | `FACTORY_GITHUB_WEBHOOK_ORGS` | unset | Comma-separated repository owners (organizations or users) the factory takes work for: the only owners whose GitHub webhook deliveries are taken, and whose repositories work enqueued through the API may name in `repos` ([api.md](api.md#enqueueing-work)). Unset, enqueued work may name any repository. |
| `--github-label-prefix` | `FACTORY_GITHUB_LABEL_PREFIX` | `factory:` | Prefix of the issue labels that name a state: the prefix plus `design`, `ready` or `blocked`. |
| none | `FACTORY_JIRA_WEBHOOK_SECRET` | unset | The Jira webhook's HMAC-SHA256 secret. When set, `POST /webhooks/jira` takes Jira's deliveries ([adapters.md](adapters.md#the-jira-adapter)), and `--jira-projects` is required. Environment only. |
| `--jira-projects` | `FACTORY_JIRA_PROJECTS` | unset | Comma-separated Jira project keys the factory tracks (case-insensitive), such as `FAC,ENG`. Required with `FACTORY_JIRA_WEBHOOK_SECRET`. |
| `--jira-base-url` | `FACTORY_JIRA_BASE_URL` | unset | Jira site base URL for issue browse links (`<url>/browse/<KEY>`). Unset, derived from each webhook's `issue.self`. |
| `--jira-repo-source` | `FACTORY_JIRA_REPO_SOURCE` | `components` | Where target repositories are read from on Jira issues: `components`, `labels`, or `custom_field`. |
| `--jira-repo-field` | `FACTORY_JIRA_REPO_FIELD` | unset | Jira custom field ID for target repositories. Required when `--jira-repo-source=custom_field`. |
| `--jira-repo-prefix` | `FACTORY_JIRA_REPO_PREFIX` | unset | Optional prefix stripped from Jira repository labels or components, such as `repo:`. When set, only entries with the prefix count. |
| `--jira-repo-org` | `FACTORY_JIRA_REPO_ORG` | unset | Optional default repository owner prepended as `<owner>/<name>` when a repository value has no `/`. |
| `--jira-ready-status` | `FACTORY_JIRA_READY_STATUS` | `Ready` | Jira status name mapped to `ready`. |
| `--jira-review-status` | `FACTORY_JIRA_REVIEW_STATUS` | `In Review` | Jira status name mapped to `in_review`. |
| `--jira-blocked-status` | `FACTORY_JIRA_BLOCKED_STATUS` | `Blocked` | Jira status name mapped to `blocked`. |
| `--jira-flag-field` | `FACTORY_JIRA_FLAG_FIELD` | `customfield_10021` | Jira custom field ID for the Flagged / Impediment field. |
| `--jira-status-map` | `FACTORY_JIRA_STATUS_MAP` | unset | Comma-separated `status=state` overrides for Jira statuses, such as `Triage=design,QA=in_review`. |
| none | `FACTORY_API_TOKEN` | unset | The shared token, the bootstrap admin: with it set, every `/api/v1` route needs it or an API token ([api.md](api.md#authentication-and-roles)). Environment only, so it does not show up in process listings. With `--launcher` it cannot act as a worker ([workload identity](architecture/workers.md#workload-identity)). |
| none | `OTEL_EXPORTER_OTLP_ENDPOINT` | unset | Where to export spans over OTLP/HTTP (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` also turns it on). The other `OTEL_EXPORTER_OTLP_*` settings, such as `_HEADERS`, apply. Unset, nothing is exported and nothing connects ([observability.md](observability.md#traces)). |
| `--oidc-issuer` | `FACTORY_OIDC_ISSUER` | unset | OIDC issuer URL people sign in with ([Sign-in](#sign-in)). Unset leaves sign-in off. |
| `--oidc-client-id` | `FACTORY_OIDC_CLIENT_ID` | none, required with `--oidc-issuer` | The factory's client ID at the issuer. |
| none | `FACTORY_OIDC_CLIENT_SECRET` | none, required with `--oidc-issuer` | The client secret. Environment only, so it does not show up in process listings. |
| `--oidc-roles` | `FACTORY_OIDC_ROLES` | none, required with `--oidc-issuer` | Comma-separated `group=role` pairs, such as `factory-admins=admin,factory-devs=operator`, mapping a group in the ID token's `groups` claim to `viewer`, `operator` or `admin`. |
| `--oidc-cli-client-id` | `FACTORY_OIDC_CLI_CLIENT_ID` | unset | The public client `factory login` signs in with by the device flow ([CLI sign-in](api.md#cli-sign-in)). Needs `--oidc-issuer`; unset leaves CLI sign-in off. |
| `--public-url` | `FACTORY_PUBLIC_URL` | none, required with `--oidc-issuer` | The URL people reach the factory at, such as `https://factory.example.com`. The OIDC redirect URI is it plus `/auth/callback`. When its scheme is `https`, HTTPS responses include `Strict-Transport-Security` and trusted forwarded HTTP requests redirect with `308 Permanent Redirect`. |
| `--launcher` | `FACTORY_LAUNCHER` | `false` | Run the launcher: start worker sandboxes as Kubernetes Jobs and run server-side steps (`merge`). Needs in-cluster config. |
| `--launcher-namespace` | `FACTORY_LAUNCHER_NAMESPACE` | `factory-workers` | Namespace the worker Jobs run in. |
| `--launcher-image` | `FACTORY_LAUNCHER_IMAGE` | none, required with `--launcher` | Default worker image, for every chain whose repository names no `image`. |
| `--launcher-allowed-images` | `FACTORY_LAUNCHER_ALLOWED_IMAGES` | unset | Comma-separated image repository prefixes a repository's `image` may come from, such as `ghcr.io/autobutler-org/`. A prefix ending in `/` allows every repository under it; one without allows that one repository. Unset lets no repository choose its image. Read when planning too, so it applies with `--launcher` off. |
| `--launcher-server-url` | `FACTORY_LAUNCHER_SERVER_URL` | none, required with `--launcher` | URL workers reach this server at, such as `http://factory.factory.svc.cluster.local:80`. |
| `--launcher-max-sandboxes` | `FACTORY_LAUNCHER_MAX_SANDBOXES` | `4` | Most worker sandboxes alive at once. Keep the worker namespace's ResourceQuota in step. |
| `--launcher-max-previews` | `FACTORY_LAUNCHER_MAX_PREVIEWS` | `4` | Most preview sandboxes alive at once, tracked separately from `--launcher-max-sandboxes` so previews never starve build or review workers. `0` disables preview sandboxes. |
| `--launcher-max-previews-per-repo` | `FACTORY_LAUNCHER_MAX_PREVIEWS_PER_REPO` | `2` | Most preview sandboxes alive at once for any single repository. `0` applies no per-repository cap. |
| `--launcher-pending-timeout` | `FACTORY_LAUNCHER_PENDING_TIMEOUT` | `10m` | Destroy a worker sandbox still pending after this long (an image that will not pull, a pod that cannot be scheduled), with a logged reason, so it stops holding a slot; its chain gets a new one. `0` never does. |
| `--launcher-poll-interval` | `FACTORY_LAUNCHER_POLL_INTERVAL` | `1m` | How often the launcher reads each open pull request of the items being worked, blocked or failed from GitHub, to complete wait steps and record merges ([workers.md](architecture/workers.md#polling-the-code-host)). One GraphQL request per pull request per poll; at least `10s`, the launcher's pass. Needs a GitHub App. |
| `--launcher-capabilities` | `FACTORY_LAUNCHER_CAPABILITIES` | `claude-code` | Comma-separated capabilities the worker image registers. Items that require anything else are neither planned nor given a sandbox. |
| `--launcher-service-account` | `FACTORY_LAUNCHER_SERVICE_ACCOUNT` | `factory-worker` | ServiceAccount of worker pods. A worker registers with a projected token of this ServiceAccount; the server accepts no other. |
| `--launcher-node-selector` | `FACTORY_LAUNCHER_NODE_SELECTOR` | unset | `key=value,...` node selector for worker pods. |
| `--launcher-tolerations` | `FACTORY_LAUNCHER_TOLERATIONS` | unset | Tolerations for worker pods: `key=value:Effect` (operator Equal) or `key:Effect` (operator Exists), comma-separated. |
| `--launcher-requests` | `FACTORY_LAUNCHER_REQUESTS` | `cpu=1,memory=2Gi,ephemeral-storage=10Gi` | Worker container requests. Only `cpu`, `memory` and `ephemeral-storage`. |
| `--launcher-limits` | `FACTORY_LAUNCHER_LIMITS` | `cpu=4,memory=8Gi,ephemeral-storage=20Gi` | Worker container limits. |
| `--launcher-model-key-secret` | `FACTORY_LAUNCHER_MODEL_KEY_SECRET` | `factory-model-api-key` | Secret in the worker namespace whose key `api-key` workers get as `ANTHROPIC_API_KEY`. Ignored when `ANTHROPIC_API_KEY` is set on the server (setting it explicitly alongside `ANTHROPIC_API_KEY` is a usage error). |
| none | `ANTHROPIC_API_KEY` | unset | When set, the server proxies Anthropic model API calls at `/proxy/anthropic/` using per-sandbox tokens (`fmp_...`), sets `FACTORY_MODEL_PROXY=true` on worker Jobs, and omits `--launcher-model-key-secret` from worker pods. Environment only. |
| `--model-proxy-upstream` | `FACTORY_MODEL_PROXY_UPSTREAM` | `https://api.anthropic.com` | Upstream Anthropic API base URL for `/proxy/anthropic/` when `ANTHROPIC_API_KEY` is set. |
| `--preview-domain` | `FACTORY_PREVIEW_DOMAIN` | unset | Base DNS domain for live preview URLs (`<pod>.<domain>`) and the authenticated preview reverse proxy ([previews.md](previews.md)). Unset leaves preview proxying off. |
| `--preview-default-ttl` | `FACTORY_PREVIEW_DEFAULT_TTL` | `8h` | Default live preview lifetime when a repository's `.factory/config.toml` sets no `preview.ttl`. |
| `--preview-max-ttl` | `FACTORY_PREVIEW_MAX_TTL` | `24h` | Maximum live preview lifetime; caps any repository's configured `preview.ttl`. |
| `--preview-max-request-bytes` | `FACTORY_PREVIEW_MAX_REQUEST_BYTES` | `10485760` (10 MiB) | Maximum request body size in bytes forwarded to a live preview server. |
| `--preview-idle-timeout` | `FACTORY_PREVIEW_IDLE_TIMEOUT` | `5m` | Idle connection timeout for upstream live preview proxy connections. |
| `--launcher-runtime-class` | `FACTORY_LAUNCHER_RUNTIME_CLASS` | unset | RuntimeClass of worker pods, such as `gvisor`. |

Authentication is on when `FACTORY_API_TOKEN` or `--oidc-issuer` is set. With it on, `--addr` defaults to `:8080`,
every interface. With it off, a request without an API token acts as the local admin: `--addr` defaults to
`127.0.0.1:8080`, the server refuses any `--addr` that is not a loopback address unless `--allow-unauthenticated` is
given, and it logs a warning at startup either way. The shared token creates API tokens with roles and scopes
(`factory tokens create`) for people and scripts; with `--oidc-issuer`, people sign in instead ([Sign-in](#sign-in)). Workers the
launcher starts already authenticate as their pods, verified with a TokenReview, which needs the server's
ServiceAccount bound to the ClusterRole `system:auth-delegator` (the chart does it). `--launcher-api-token-secret` is
gone: workers get no shared token. Every credential is listed in
[architecture/credentials.md](architecture/credentials.md).

### Sign-in

With `--oidc-issuer`, `--oidc-client-id`, `--oidc-roles`, `--public-url` and `FACTORY_OIDC_CLIENT_SECRET` set,
people sign in to the web UI with the OIDC authorization code flow ([api.md](api.md#sign-in)); setting some but not
all of them is a usage error. The server reads the issuer's discovery document at startup and refuses to start
when it cannot, naming `--oidc-issuer`. Nothing is specific to one provider: any issuer with discovery, the code
flow with PKCE, and a `groups` claim in its ID tokens works. Sign-in cookies are `Secure`, so browsers send them only
over HTTPS (and to `localhost`): put TLS in front of the server before turning sign-in on. Without `--oidc-issuer`
nothing about authentication changes; API tokens and the shared token work either way.

`--oidc-cli-client-id` also lets people sign in from a terminal with `factory login`. It names a second client at
the issuer: a public one (no secret) that allows the OAuth device authorization grant, and ideally refresh tokens
(`offline_access`), with the same `groups` claim. The server tells the CLI the issuer and this client at
`GET /auth/cli` and accepts the ID tokens issued to it as bearer tokens ([api.md](api.md#cli-sign-in)).

Without a GitHub App, `POST /api/v1/work/{id}/codehost-token` answers `503 codehost_not_configured`. The token flow
is in [architecture/codehost.md](architecture/codehost.md#tokens).

With `--launcher` off (the default) the server starts no sandboxes and runs no steps itself; it behaves as it did
before the launcher existed. With it on, the server needs a ServiceAccount allowed to manage Jobs in the worker
namespace, and server-side steps run only when a GitHub App is configured; without one the server logs a warning at
startup and `merge` steps stay `ready`. The launcher and what a worker receives are described in
[architecture/workers.md](architecture/workers.md#the-launcher); deploying it is [operations.md](operations.md).

Durations use Go's syntax: `90s`, `5m`, `3h`. The lease settings are explained in
[architecture/workers.md](architecture/workers.md).

`factory serve` refuses to start against a database that is behind its migrations and says to run
`factory migrate up`.

Fixed limits: request bodies are capped at 1 MiB (a worker's gate output upload at 5 MiB, a live preview request at `--preview-max-request-bytes`, default 10 MiB, and a model proxy request at 32 MiB), headers must arrive within 10 seconds, a request must be read
within 30 seconds and answered within 60 (cleared per request on `/proxy/anthropic/` and on proxied live preview requests for streaming and WebSocket connections), and shutdown waits up to 10 seconds for requests in flight.

## `factory migrate`

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `--database-url` | `FACTORY_DATABASE_URL` | none, required | Postgres URL. |

## `factory worker`

Runs inside a worker sandbox; see [architecture/worker.md](architecture/worker.md). The Job sets `FACTORY_URL`,
`FACTORY_SANDBOX`, `FACTORY_SANDBOX_KEY`, `FACTORY_WORK_DIR`, `FACTORY_CLONE_DIR`, `FACTORY_SESSION_SOCKET`,
`FACTORY_HARNESSES`, and `FACTORY_TOKEN_FILE` (plus `FACTORY_MODEL_PROXY=true` when the server proxies model calls).

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `--url` | `FACTORY_URL` | none, required | The factory server, for example `http://factory:8080`. |
| `--token-file` | `FACTORY_TOKEN_FILE` | unset | The pod's projected ServiceAccount token, sent once to register; the worker uses the credential the server answers with from then on. |
| none | `FACTORY_API_TOKEN` | unset | Bearer token when `--token-file` is not set: for a worker outside Kubernetes against a server without `--launcher`. |
| none | `OTEL_EXPORTER_OTLP_ENDPOINT` | unset | Where to export spans over OTLP/HTTP (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` also turns it on). The other `OTEL_EXPORTER_OTLP_*` settings, such as `_HEADERS`, apply. Unset, nothing is exported and nothing connects ([observability.md](observability.md#traces)). |
| `--contained` | `FACTORY_CONTAINED` | `false` | Legacy single-container boundary mode: refuse to start unless a child process cannot read the worker's memory, and kill every other process of the user before a git command gets a code host token ([the session boundary](architecture/worker.md#the-session-boundary)). Linux only. Never set it on a shared machine. |
| `--model-proxy` | `FACTORY_MODEL_PROXY` | `false` | Route Anthropic agent sessions through the factory server's model API proxy using the per-sandbox token issued at registration. Keeps the token in worker memory and injects `ANTHROPIC_BASE_URL` and `ANTHROPIC_API_KEY` into agent sessions only. Fails fast if the server does not return a proxy token. |
| `--sandbox` | `FACTORY_SANDBOX` | the host name | The worker's name: the sandbox it runs in. The same name registers as the same worker. |
| `--sandbox-key` | `FACTORY_SANDBOX_KEY` | unset | Claim only this chain's steps (`<item id>/<owner>/<repo>`). |
| `--work-dir` | `FACTORY_WORK_DIR` | `$TMPDIR/factory-worker` | Where shared working-tree checkouts live, one per sandbox key. |
| `--clone-dir` | `FACTORY_CLONE_DIR` | `--work-dir` | Where worker-private bare clones and git indexes live, one per sandbox key (`/var/lib/factory/clones` in Kubernetes Jobs). |
| `--session-socket` | `FACTORY_SESSION_SOCKET` | unset | Unix domain socket of the session container's `factory session-agent` (`/run/factory-session/exec.sock` in Kubernetes Jobs). When set, agent sessions and repository gates run in the session container instead of as children, and the non-dumpable startup check still runs as defense in depth. |
| `--harnesses` | `FACTORY_HARNESSES` | `claude-code,grok` | Agent CLIs to use, in order. Those not installed or not logged in are skipped; none left is an error. |
| `--git-url` | `FACTORY_GIT_URL` | `https://github.com` | Base of clone URLs: `<git-url>/<owner>/<repo>.git`. |
| `--github-api-url` | `FACTORY_GITHUB_API_URL` | `https://api.github.com` | GitHub REST API base URL. |

## `factory session-agent`

Runs inside the worker pod's `session` sidecar container (uid `1001`, gid `1000`) to execute agent sessions and
repository gate commands sent by the worker over a Unix domain socket.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--socket` | `/run/factory-session/exec.sock` | Unix domain socket path to listen on (or probe with `--ping`). |
| `--ping` | `false` | Verify that a running session agent answers on `--socket` and exit `0` (used by Kubernetes `startupProbe`). |

The model API key (`ANTHROPIC_API_KEY`, `XAI_API_KEY`) — or, with `--model-proxy`, the per-sandbox proxy token and
`ANTHROPIC_BASE_URL` — is passed to agent sessions only, never to the gate or git. Fixed limits: one git command
10 minutes, a session silent for 15 minutes is killed, one API call 30 seconds, the release on shutdown 10 seconds.

### `.factory/config.toml`

Each repository the worker changes keeps its settings on its default branch:

| Key | Default | Meaning |
| --- | --- | --- |
| `gate` | none, required | Shell command a change must pass, run in the checkout. |
| `gate_timeout` | `30m` | How long the gate may run. |
| `session_timeout` | `2h` | How long one agent session may run. |
| `review_rounds` | `3` | Review rounds to plan; `0` skips review. |
| `require_approval` | `false` | Wait for a human approval before merge. Without it, the merge still waits for one when a session changed the gate ([worker.md](architecture/worker.md#prompts)). |
| `after` | `[]` | Repositories of the same item whose chains finish first. |
| `image` | the server's `--launcher-image` | The dev container image this repository's sandboxes run in: a full reference with registry host and a tag or digest, such as `ghcr.io/autobutler-org/quark-worker:1.4.0` or `...@sha256:<digest>`. It must be under a prefix in the server's `--launcher-allowed-images`. See [operations.md](operations.md#giving-a-repository-its-own-tools). |
| `[automate] merge` | `"on"` | `"off"` leaves the pull request for a person. |
| `[delivery] production_environments` | `["production"]` | The deployment environments whose deployments count as production for the delivery metrics ([dora.md](dora.md)). A deployment to any other environment is not stored. |
| `[preview] command` | none, required when `[preview]` is set | Shell command that starts a live preview server for in-review work. |
| `[preview] port` | none, required when `[preview]` is set | Unprivileged TCP port (`1024`–`65535`) the preview server listens on. |
| `[preview] ready_path` | unset | Optional HTTP path starting with `/` polled to determine when the preview is ready. |
| `[preview] ttl` | `8h` | Optional positive Go duration after which the preview expires. |

Unknown keys are an error. Two readers use the file. The worker reads `gate`, `gate_timeout` and `session_timeout`
from its checkout of the base branch, and a missing file or `gate` fails the item's `workspace` step for good. The
server reads the whole file when it plans an item, through the code host at each repository's default branch with an
installation token for that repository, and plans with `review_rounds`, `require_approval`, `after`,
`[automate] merge`, `image`, and `[preview]`:

- A missing or invalid file, or an `image` that is malformed or not allowed, moves the item to `blocked` with a
  reason that names the repository and the problem. Fix the file, then move the item back to `ready`.
- When the code host cannot be read (an outage, a token that cannot be minted), the item stays `ready`, a
  `plan_deferred` event records why, and it is tried again after `--retry-delay`. Other items are planned meanwhile.
- Without a GitHub App the server cannot read the file and plans every repository with the defaults above; it logs a
  warning at startup.

The `planned` event records, per repository, the default branch, the commit the file was read at, and the chosen
image. The config is part of the graph's `inputs_hash`. A change to the file after an item was planned does not
reach that item until it is replanned (`POST /api/v1/work/{id}/replan`), which reads it again.

### Checks that read the pull request text

A fix session can correct a pull request's title or description without pushing a commit. A check that reads that
text (title format, attribution) passes afterwards only if its workflow runs again when the pull request is edited,
so give such a workflow `types: [opened, edited, reopened, synchronize]` on `pull_request`, as this repository's
`pr-title.yml` does. A check that runs only on a push keeps its old failure, and the item fails after its fix rounds.
