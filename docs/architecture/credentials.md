# Credentials

Every credential factory uses, who holds it, how long it lives and how it is rotated. Secret names are the chart
defaults ([operations.md](../operations.md#secrets)). The design of the worker rows is
[decision 0002](../decisions/0002-worker-credentials.md).

## The table

| Credential | Held by | Lives | Rotated by | Used for |
| --- | --- | --- | --- | --- |
| Shared API token, `FACTORY_API_TOKEN` | The server (Secret `factory/factory-api-token`); whoever bootstraps the factory | Until rotated | Updating the Secret and restarting the server | The bootstrap admin: every `/api/v1` route (every scope), except acting as a worker while the launcher is on. Creates the first API tokens. Recorded as `shared-token`. **Pending #15:** removing it once sign-in is in use, a breaking operational change to schedule. |
| Worker pod token (projected ServiceAccount token, audience `factory`) | The kubelet, in the worker pod at `/var/run/factory/token` | One hour; the kubelet replaces it before then | The kubelet | Registering the pod's worker, once. The server verifies it with a TokenReview; a second registration from the same pod is refused, so the file is worthless afterwards. Not accepted by the Kubernetes API (wrong audience). |
| Worker credential (`fwc_...`) | The worker process's memory; the server keeps its SHA-256 in `worker_credentials` | The pod's life: until a new pod of the same sandbox registers, or the worker is marked `gone` | Not rotated; every pod gets a new one | Heartbeat, claim, step reports and code host tokens, for its own worker and sandbox key only ([workload identity](workers.md#workload-identity)). |
| GitHub App private key | The server (Secret `factory/factory-github-app`), read once at startup | Until revoked in the App's settings | Generating a new key in GitHub, updating the Secret, restarting the server, then deleting the old key | Signing App JWTs. Never leaves the server. |
| App JWT | The server's memory | 9 minutes | Signed per mint | Minting installation tokens, reading the App's bot identity. |
| Installation token (`ghs_...`) for one repository | The worker's memory and the environment of each git command that talks to the remote; the server for its own reads and merges | One hour | The worker asks again 5 minutes before expiry (`codehost.RefreshingToken`) | git fetch and push, the code host API ([codehost.md](codehost.md#tokens)). Minted only for a worker credential whose live claim covers the repository. |
| Issues-only installation token for one repository | The server's memory, for one request | One hour | Minted per enqueue by reference | Reading one issue for `POST /api/v1/work` with `ref` (`codehost.TokenMinter.MintIssueReader`, `issues: read` alone). Never given to a worker. |
| Model API key, `ANTHROPIC_API_KEY` | Secret `factory-workers/factory-model-api-key`; the worker's environment; the agent session's environment | Until rotated | Updating the Secret; Jobs started after that get the new key | The agent session's calls to the model API. Not given to the gate or git. The session can read it by design. |
| Database URL | Secret `factory/factory-database`; the server and its migrate init container | Until rotated | Updating the Secret and the database role, then restarting the server | Postgres. |
| In-cluster Postgres password | Secret `factory/factory-postgres` (only with `postgres.enabled`) | Until rotated | [operations.md](../operations.md#in-cluster-postgres) | The in-cluster Postgres. |
| The server's Kubernetes ServiceAccount token | The kubelet, in the server pod (mounted only with the launcher on) | One hour; the kubelet replaces it | The kubelet | Creating and deleting worker Jobs, reading their pods and logs, exec, and TokenReviews (`system:auth-delegator`). |
| GitHub webhook secret, `FACTORY_GITHUB_WEBHOOK_SECRET` | Secret `factory/factory-github-webhook` (only with `github.webhookSecretName`); the server's environment; GitHub's webhook settings | Until rotated | Changing it in GitHub and in the server's environment together, then restarting the server; deliveries signed with the old secret in between are refused with `401` and can be redelivered from GitHub | Verifying `X-Hub-Signature-256` on `POST /webhooks/github` ([api.md](../api.md#webhooks)). Never logged or stored. |
| Other tracker webhook secrets | **Pending** #8 | | | Verifying `/webhooks/{source}`. |
| OIDC client secret, `FACTORY_OIDC_CLIENT_SECRET` | The server (Secret `factory/factory-oidc`, only with `oidc.issuer`) | Until rotated at the provider | Creating a new secret at the provider, updating the Secret, restarting the server, then deleting the old one | Exchanging a sign-in's code for its ID token at the issuer. Never leaves the server. |
| Sign-in session (`__Host-factory_session` cookie) | The person's browser (HttpOnly, Secure, SameSite=Strict); the server keeps its SHA-256 in `sessions` | 12 hours, or until the person signs out | Not rotated: signing in again starts a new one | The `/api/v1` routes the person's role allows, mapped from their groups at sign-in; writes also need the session's CSRF token ([api.md](../api.md#sign-in)). Recorded under the person's email. |
| Sign-in attempt (`__Host-factory_sign_in` cookie: the OIDC state) | The browser, during sign-in; the server keeps the state's SHA-256, the nonce and the PKCE verifier in `sign_ins` | 10 minutes, and one use | Not rotated | Tying the issuer's callback to the browser that started the sign-in. |
| CLI sign-in (`factory login`): an ID token, and a refresh token when the issuer gives one | The person: `factory/login.json` under their user config directory, mode `0600` (a file others can read is refused); the server keeps nothing | The ID token's lifetime, set by the issuer (often an hour); refreshed with the refresh token, for as long as the issuer allows | Refreshed automatically by any command within a minute of expiry; when the issuer refuses, `factory login` again. Signing in to another server replaces it; deleting the file signs out | Every command's bearer token for the server it was obtained for, when `FACTORY_API_TOKEN` is unset. Obtained by the OAuth device flow with the public client `--oidc-cli-client-id`; the server verifies it as it verifies a browser sign-in's (signature, issuer, audience, expiry) on every request and maps the same groups to the same role. Recorded under the person's email. Never printed. |
| API token (`fat_...`) | Its holder (a person's or script's `FACTORY_API_TOKEN`); the server keeps its SHA-256 in `api_tokens` | Until revoked, or until its optional expiry | Not rotated in place: an admin creates one under a new name, the holder switches, the admin revokes the old one (`factory tokens revoke`, effective on the next request) | The `/api/v1` routes its scopes allow ([api.md](../api.md#authentication-and-roles)); never acting as a worker while the launcher is on. Created by an admin with `factory tokens create`, shown once. Recorded as `token:<name>`. **Pending #15:** limiting a token to named sources or repositories (#18). |
| Metrics bearer token | **None.** `/metrics` is served without a credential | | | The managed add-on scrapes it inside the cluster, and its labels carry no IDs or names ([observability.md](../observability.md)). An optional token stays open under #13. |

## What a worker sandbox holds

A worker pod holds the projected ServiceAccount token file, the model API key in the worker's environment, and,
after registering, its worker credential in the worker's memory. It has no Kubernetes API token
(`automountServiceAccountToken: false`, and the projected token's audience is not the API server's) and no shared
API token. Code host tokens exist only in the worker's memory and in the git commands it runs.

An agent session and the gate run in the same container, as the same user, as children of the worker. They can
read the token file (spent) and, the session, the model key. The worker credential and code host tokens are out of
their reach: the worker is non-dumpable, and git gets a token only after every other process is killed and the
clone is reset. The details and what remains are in [worker.md](worker.md#the-session-boundary).

The model key is the one credential a session holds by design. It does not expire and works from anywhere, so a
session that sends it out gives it away until it is rotated. A per-sandbox or proxied key is #81.
