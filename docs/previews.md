# Live previews

Live previews let reviewers open a running build of an in-review pull request directly from the agent's worker pod,
behind factory authentication (#29).

## Enabling previews in a repository

Add a `[preview]` table to `.factory/config.toml` in the repository:

```toml
[preview]
command = "make preview"
port = 3000
ready_path = "/healthz"
ttl = "8h"
```

Fields:

- `command` (required to enable previews): shell command run inside the `session` container (uid `1001`) to build and
  serve the preview.
- `port` (optional, default `3000`): non-privileged TCP port (`1024`-`65535`) the preview server listens on. The
  worker exports `PORT=<port>` to the preview command.
- `ready_path` (optional, default `/`): HTTP path starting with `/` that the worker probes on `127.0.0.1:$PORT`. Any
  `2xx` or `3xx` response marks the preview `ready`.
- `ttl` (optional, default `--preview-default-ttl` / `8h`): Go duration controlling how long the preview stays up
  before automatic shutdown. Capped by `--preview-max-ttl` (default `24h`).

## What the preview command must do

The worker runs `command` inside the isolated `session` container with no factory credentials and no access to
external cluster databases. Your preview target (for example `make preview`) should:

1. **Bind `0.0.0.0:$PORT`.** Binding `127.0.0.1` only accepts local readiness probes and refuses traffic from the
   factory server's reverse proxy. Always honor `$PORT`.
2. **Keep dependencies self-contained.** Start any needed mock backend, SQLite/embedded database, or fixture seed
   inside the preview command itself. Worker pods only have outbound HTTPS egress (GitHub and configured FQDNs) and
   cannot reach production or shared staging services.
3. **Answer `ready_path` with `2xx` or `3xx` once serving.** The worker probes `http://127.0.0.1:$PORT<ready_path>`
   until it succeeds (or fails after the startup timeout).
4. **Exit promptly on `SIGTERM`.** When a preview stops (TTL expiry, PR merge/close, new commit, or manual stop), the
   worker sends `SIGTERM` to the preview process group before the pod terminates.

## Lifecycle and limits

- **Side-branch execution:** After `open_pr` succeeds, the planner unlocks a `preview` step on a dedicated preview
  sandbox (`<item>/<repo>/preview`). Preview failures never fail the work item, block `review`, or block `merge`.
- **Separate concurrency pool:** Preview sandboxes are capped by `--launcher-max-previews` (default `4`) and
  `--launcher-max-previews-per-repo` (default `2`), separate from `--launcher-max-sandboxes` so running previews never
  starve build or review workers.
- **Automatic updates and cleanup:**
  - Pushing a new commit to the pull request stops the stale preview (`new_commit`) and starts a fresh preview for the
    new commit.
  - Merging or closing the pull request stops its preview (`pr_merged` / `pr_closed`).
  - Moving the work item to a terminal state stops active previews (`state_changed`).
  - Reaching the preview's TTL stops it (`ttl_expired`).
  - The launcher syncs a single preview status comment on the pull request (with the preview URL, commit SHA, expiry,
    or ended status).
- **Manual control:** Operators can start/restart or stop previews from the work item page in the web UI, with
  `factory preview list|start|stop`, or via `GET /api/v1/work/{id}/previews` and
  `POST /api/v1/work/{id}/previews/{start,stop}`.
- **Starting and ended pages:** Opening a preview URL while it is `starting` renders an HTML status page that reloads
  every 3 seconds. Opening a `stopped` or `failed` preview URL returns `410 Gone` with the stop reason, a link to a
  newer active preview if one replaced it, and a link to the work item.

## Security model

The domain and cookie design is recorded in [decision 0003](decisions/0003-preview-domain.md):

- **Strict pod routing:** The reverse proxy (`internal/previewproxy`) accepts only single-label subdomains
  `<pod>.<preview-domain>` whose pod name exists in `work_previews`. Unknown hostnames and non-preview pods return
  `404` and are never contacted. Preview hosts never reach `/api/v1/*`, `/webhooks/*`, or the factory UI.
- **Authentication and authorization:** Unauthenticated requests redirect to `<public-url>/auth/preview?pod=...`
  without revealing preview state. `GET /auth/preview` verifies the caller's factory session or token, checks
  `work:read` plus any source and repository restrictions on the caller's principal, and mints a single-use 60-second
  code. The preview host's `/__factory_preview/callback` exchanges the code for a 1-hour host-only
  `__Host-factory_preview` cookie bound to that pod and records the first open (`preview_opened`). Stopping or failing
  a preview deletes its sessions immediately.
- **Credential and cookie scrubbing:** Forwarded requests strip `__Host-factory_*` cookies, `X-CSRF-Token`, spoofed
  `X-Factory-*` headers, and factory bearer tokens (`fat_`, `fwc_`, `fmp_`, shared token), while passing through the
  previewed app's own cookies and setting `X-Factory-User`. Upstream `Set-Cookie` headers targeting `__Host-factory_*`
  or any non-host domain are dropped, and matching `Domain=` attributes are stripped so cookies remain host-only.
- **WebSockets and SSE:** The proxy uses HTTP/1.1 with unbuffered flushing and clears per-request read/write deadlines
  so HMR WebSockets and Server-Sent Events pass through cleanly. Request bodies are capped by
  `--preview-max-request-bytes` (default 10 MiB).
- **Network isolation:** Preview pods carry the label `factory.autobutler.org/preview: "true"`. When `previews.enabled`
  is true in the Helm chart, a separate `CiliumNetworkPolicy` or `NetworkPolicy` (`factory-preview`) allows TCP
  ingress on ports `1024`-`65535` to preview-labeled pods from factory server pods only. Non-preview build and agent
  pods keep default-deny ingress.

## Cluster and IaC prerequisites

Before setting `previews.enabled=true` in the Helm chart:

1. **Choose a separate preview domain** (recommended: a different registrable domain from `ingress.host`, such as
   `previews.example.dev`).
2. **Wildcard DNS:** Create a wildcard A/ALIAS/CNAME record `*.<previews.domain>` pointing at the Ingress controller's
   load balancer address.
3. **Wildcard TLS certificate:** Provision a `kubernetes.io/tls` Secret (default `<release>-preview-tls`, or set
   `previews.tls.secretName`) covering `*.<previews.domain>`. Let's Encrypt requires a DNS-01 solver (for example
   cert-manager with Azure DNS or Cloudflare) for wildcard certificates.
4. **Worker namespace quota:** Ensure the `factory-workers` `ResourceQuota` covers `launcher.maxSandboxes` plus
   `previews.maxConcurrent` concurrent pods (and their CPU, memory, and ephemeral-storage limits).
5. **Ingress proxy timeouts:** Keep long read/send timeouts on the Ingress (for example
   `nginx.ingress.kubernetes.io/proxy-read-timeout: "3600"` and `proxy-send-timeout: "3600"`) so preview WebSockets
   and SSE streams stay open.
