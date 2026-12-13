# Operations

How to install and run factory on Kubernetes with the Helm chart in [`deploy/chart`](../deploy/chart). The
values for our cluster are in
[`deploy/chart/values-autobutler.yaml`](../deploy/chart/values-autobutler.yaml).
[`deploy/chart/values-dev.yaml`](../deploy/chart/values-dev.yaml) are for a local kind cluster only
([development.md](development.md)).

## What gets installed

In the release namespace (`factory`):

- A Deployment running `factory serve`, one replica, with a ServiceAccount of its own.
- A Service on port 80 (default type `LoadBalancer`) in front of the server's port 8080. With `ingress.enabled=true`
  (see [Public ingress and TLS](#public-ingress-and-tls)), the chart also creates an Ingress with TLS, an internal
  ClusterIP Service `factory-internal` on port `internalService.port` (8081) for cluster workers, and a dedicated
  `metrics` container port (`metrics.port`, 9090) so `/metrics` and worker-protocol routes are never reachable through
  the Ingress. The same public address serves the web UI at `/`, gated behind sign-in or an API token.
- An init container `migrate` in each server pod that runs `factory migrate up` before the server starts.
- With `postgres.enabled=true`, an in-cluster Postgres: a StatefulSet, a headless Service `factory-postgres`, a
  NetworkPolicy, and, with `postgres.persistence.retainStorageClass.create=true`, a cluster-scoped StorageClass
  `factory-postgres`. See [In-cluster Postgres](#in-cluster-postgres).
- A `PodMonitor` (`azmonitoring.coreos.com/v1`), only with `metrics.podMonitor.enabled=true`: Azure's managed
  Prometheus scrapes the server's `/metrics` through it ([observability.md](observability.md)). Off by default, since
  only clusters with the managed metrics add-on have the CRD; on in our cluster's values.
- A NetworkPolicy for the server pods, only with `networkPolicy.server.enabled=true`. Off by default. See
  [Server NetworkPolicy](#server-networkpolicy).

In the worker namespace (`workers.namespace`, default `factory-workers`):

- The ServiceAccount `factory-worker`, with no RoleBindings and no automounted token.
- A Role and RoleBinding that let the server's ServiceAccount manage worker Jobs: `batch` `jobs` create, get, list,
  delete; `pods` get, list; `pods/log` get; `pods/exec` create, get.
- A policy for worker pods (label `app.kubernetes.io/name: factory-worker`): no ingress; egress to cluster DNS, the
  factory server pods on 8080 (or `internalService.port` when `ingress.enabled=true`), and HTTPS. With `networkPolicy.cilium=true` it is a `CiliumNetworkPolicy` that limits
  HTTPS to the hosts in `workers.egress.fqdns` (GitHub and the model API by default; our cluster's values add the
  package registries a gate downloads from, such as `pub.dev`, `proxy.golang.org` and `registry.npmjs.org`. A gate
  that needs another host fails at its first download: add the host to that list and upgrade the release). Otherwise it is a plain NetworkPolicy that
  allows 443 to any address outside `workers.egress.denyCidrs`.

  A worker pod on a freshly started node has been seen to fail its first lookup (`Could not resolve host:
  github.com`) and succeed ten seconds later. The likely cause, not confirmed, is that Cilium has not yet programmed
  the FQDN policy, which proxies DNS, for the new endpoint. The worker waits for up to two minutes for registration
  and for git against the code host to reach their hosts, and logs `the network is not ready; waiting` while it
  does (docs/architecture/worker.md). A step that fails with `the network was not ready` points at cluster DNS or
  this policy.

The chart creates no namespaces and no Secrets. The worker Jobs are created by the server, not by the chart.

## Prerequisites

From the cluster checklist in [decisions/0001-agent-runtime.md](decisions/0001-agent-runtime.md#cluster-prerequisites-for-the-infrastructure-engineer):

- Kubernetes 1.33 or newer.
- The namespaces `factory` and `factory-workers` exist. `factory-workers` enforces the Pod Security `restricted` (or
  at least `baseline`) level and has a ResourceQuota that matches `launcher.maxSandboxes`.
- A CNI that enforces NetworkPolicy. Hostname egress rules (`networkPolicy.cilium=true`) need Cilium with FQDN
  policy.
- Worker nodes with enough ephemeral storage for clones: the largest repositories times the workers per node, plus
  build output.
- Image pulls from `ghcr.io/autobutler-org` are allowed.
- A Postgres database reachable from the `factory` namespace, or `postgres.enabled=true` to run one in the cluster.
- Optional: a gVisor RuntimeClass, set with `launcher.runtimeClassName`.

## Secrets

Create these before installing. The names are the chart defaults.

| Namespace | Secret | Key | Holds |
| --- | --- | --- | --- |
| `factory` | `factory-database` | `url` | Postgres URL for the server and its migrate init container |
| `factory` | `factory-postgres` | `password` | Password of the in-cluster Postgres (only with `postgres.enabled`) |
| `factory` | `factory-api-token` | `token` | Bearer token for `/api/v1` |
| `factory` | `factory-github-app` | `private-key.pem` | GitHub App private key (only with `github.appId`) |
| `factory` | `factory-github-webhook` | `secret` | GitHub webhook secret (only with `github.webhookSecretName`) |
| `factory` | `factory-jira-webhook` | `secret` | Jira webhook secret (only with `jira.webhookSecretName`) |
| `factory` | `factory-oidc` | `client-secret` | OIDC client secret (only with `oidc.issuer`; [Sign-in](#sign-in)) |
| `factory` | `factory-model-api-key` | `api-key` | Model API key held by the server proxy (only with `modelProxy.enabled`; [Model API proxy](#model-api-proxy)) |
| `factory-workers` | `factory-model-api-key` | `api-key` | Model API key given directly to workers as `ANTHROPIC_API_KEY` (only when `modelProxy.enabled` is false) |

```sh
token="$(openssl rand -hex 32)"
kubectl -n factory create secret generic factory-database --from-literal=url='postgres://...'
kubectl -n factory create secret generic factory-api-token --from-literal=token="$token"
kubectl -n factory create secret generic factory-github-app --from-file=private-key.pem=./app.private-key.pem
kubectl -n factory-workers create secret generic factory-model-api-key --from-literal=api-key='sk-ant-...'
```

The GitHub webhook is off by default. To take GitHub's issue and pull request events at `POST /webhooks/github`,
create the Secret, set `github.webhookSecretName: factory-github-webhook` and `github.webhookOrgs` (the repository
owners to take deliveries from), and register the webhook in GitHub as [adapters.md](adapters.md#registering-the-github-webhook)
describes. GitHub must be able to reach the server, which the cluster cannot offer yet (it has no public address or
TLS; see [Known limitations](#known-limitations)); until then the launcher's poll records merges and closes, and
issues are enqueued through the API. Enqueueing an issue by its URL (`factory work enqueue <url>`) reads it with the
GitHub App, which needs the **Issues: read** repository permission for that.

```sh
kubectl -n factory create secret generic factory-github-webhook --from-literal=secret="$(openssl rand -hex 32)"
```

The Jira webhook is also off by default. To take Jira Cloud deliveries at `POST /webhooks/jira`, create
`factory-jira-webhook` with the key `secret`, set `jira.webhookSecretName: factory-jira-webhook` and `jira.projects`
(the Jira project keys to track), and register the webhook in Jira as [adapters.md](adapters.md#registering-the-jira-webhook)
describes.

```sh
kubectl -n factory create secret generic factory-jira-webhook --from-literal=secret="$(openssl rand -hex 32)"
```

To rotate the API token, update `factory-api-token` and restart the server. Workers do not hold it: each worker pod
registers with its own projected ServiceAccount token, which the server verifies with a TokenReview (the chart binds
the server's ServiceAccount to `system:auth-delegator` for that). Every credential, who holds it and how it rotates
is in [architecture/credentials.md](architecture/credentials.md).

## Model API proxy

By default, worker pods mount `factory-workers/factory-model-api-key` as `ANTHROPIC_API_KEY`. To keep the real
Anthropic key off worker pods (#81), enable the in-server model API proxy:

1. Create the Secret in the server namespace (`factory`):

   ```sh
   kubectl -n factory create secret generic factory-model-api-key --from-literal=api-key='sk-ant-...'
   ```

2. Enable the proxy in your Helm values and upgrade:

   ```yaml
   modelProxy:
     enabled: true
     apiKeySecretName: factory-model-api-key
   ```

When `modelProxy.enabled` is true, the server mounts `ANTHROPIC_API_KEY` from `factory/factory-model-api-key`, issues a
per-sandbox proxy token (`fmp_...`) to each worker pod on registration, sets `FACTORY_MODEL_PROXY=true` on worker Jobs
instead of mounting `workers.modelKeySecretName`, and removes `api.anthropic.com` from the worker
`CiliumNetworkPolicy`. Each proxy token is accepted at `/proxy/anthropic/` only while its worker holds a live lease on
an `implement`, `review`, or `fix` step. Once enabled and verified, delete the old Secret
`factory-workers/factory-model-api-key`.

To rotate the Anthropic API key with the proxy enabled:

```sh
kubectl -n factory create secret generic factory-model-api-key \
  --from-literal=api-key='sk-ant-new-...' --dry-run=client -o yaml | kubectl apply -f -
kubectl -n factory rollout restart deployment/factory
kubectl -n factory rollout status deployment/factory
```

After the server restarts with the new key, revoke the old key in the Anthropic console. Running workers do not hold
the real key and need no restart.

## Install

```sh
helm upgrade --install factory deploy/chart -n factory \
  -f deploy/chart/values-autobutler.yaml \
  --set image.tag=<release>
```

`image.tag` sets both the server and worker image tags; `workers.image.tag` overrides the worker's. Our cluster's
values set `github.appId` (not secret) and `service.type: ClusterIP`; on another cluster, leave `github.appId` empty
to run without a GitHub App. On our cluster a release tag does this for you ([Deploying a
release](#deploying-a-release)). Then:

```sh
kubectl -n factory rollout status deployment/factory
kubectl -n factory get service factory
```

## API tokens

The shared token in `factory-api-token` is the bootstrap admin. Use it to give each person and script its own API
token, with the least role or scopes it needs ([api.md](api.md#authentication-and-roles)):

```sh
export FACTORY_SERVER=http://127.0.0.1:8080   # after the port-forward below
factory tokens create alice --role operator
factory tokens create nightly-enqueue --scopes work:enqueue --expires-in 2160h
factory tokens list
factory tokens revoke nightly-enqueue
```

Each token is printed once; hand it over as that holder's `FACTORY_API_TOKEN`. Their changes are recorded on item
timelines as `token:<name>`. Revoking takes effect on the next request. To rotate a token, create one under a new
name, switch the holder to it, then revoke the old one. Rotating the shared token itself is unchanged: update the
Secret and restart the server; API tokens are not affected.

## Sign-in

People can sign in to the web UI with any OpenID Connect provider; which one we run is still open (#15). The chart
leaves it off. To turn it on:

1. Register a client at the provider: a confidential web application using the authorization code flow, with the
   redirect URI `https://<the factory's address>/auth/callback` and the scopes `openid`, `email` and `profile`. Have
   the provider put the person's groups in the ID token's `groups` claim. Note the issuer URL, the client ID and the
   client secret.
2. Store the secret: `kubectl -n factory create secret generic factory-oidc --from-literal=client-secret='...'`.
3. Set the chart values and upgrade:

   ```yaml
   oidc:
     issuer: https://login.example.com/
     clientId: factory
     roles: factory-admins=admin,factory-devs=operator,factory-viewers=viewer
     publicUrl: https://factory.example.com
     clientSecretName: factory-oidc
   ```

The server reads the issuer's discovery document when it starts and will not start if it cannot reach it: check the
pod's log for `--oidc-issuer`. Session cookies are `Secure`, so sign-in needs HTTPS in front of the server, which the
chart does not provide yet ([Known limitations](#known-limitations)). A person in no mapped group is refused with
`no_role`. A session lasts 12 hours with the role it had at sign-in. To rotate the client secret, create a new one at
the provider, update `factory-oidc`, restart the server, then delete the old one; sessions survive it.

For `factory login` from a terminal, also register a second client: a public (native) application with no secret
that allows the device authorization grant and, if the provider offers it, refresh tokens (`offline_access`), with
the same `groups` claim. Set its ID as `oidc.cliClientId`. People then run `factory login --server
https://factory.example.com` and approve the code in a browser; the sign-in is stored in their user config directory
and refreshes on its own. Without `oidc.cliClientId`, `factory login` says the server signs people in from the
browser only.

This has been tested only against a fake issuer in the test suite, not yet against a real provider.

## Public ingress and TLS

To serve the web UI and API on a public HTTPS address such as `https://factory.cloud.autobutler.org`, keep
`service.type: ClusterIP`, configure [Sign-in](#sign-in), and enable the chart's Ingress:

```yaml
service:
  type: ClusterIP

ingress:
  enabled: true
  className: webapprouting.kubernetes.azure.com   # or your cluster's ingress class
  host: factory.cloud.autobutler.org
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt-prod
    # Keep admin WebSocket exec sessions (up to 1 hour) from timing out at the proxy.
    nginx.ingress.kubernetes.io/proxy-read-timeout: "3600"
    nginx.ingress.kubernetes.io/proxy-send-timeout: "3600"
  tls:
    enabled: true
    secretName: factory-tls   # defaults to <release>-tls

proxy:
  # Set to the ingress controller's pod or node CIDR so the server trusts its forwarded headers.
  trustedCidrs:
    - 10.244.0.0/16

oidc:
  issuer: https://login.example.com/
  clientId: factory
  roles: factory-admins=admin,factory-devs=operator,factory-viewers=viewer
  publicUrl: https://factory.cloud.autobutler.org
  clientSecretName: factory-oidc
```

When `ingress.enabled` is true, the chart isolates public and internal traffic automatically:

- The public listener (`0.0.0.0:8080`, behind the Ingress) serves the web UI, `/auth/*`, `/webhooks/{source}`,
  `/healthz`, `/readyz` (with generic `"not ready"` errors on failure), and human/CLI `/api/v1/*` routes. Worker-only
  routes (`POST /api/v1/workers`, heartbeats, step claims/stage/result/release, gate output uploads, and code host
  token minting) are not mounted there and answer `404`.
- Cluster workers talk exclusively to the internal ClusterIP Service `factory-internal` (`FACTORY_INTERNAL_ADDR`,
  default port `8081`), which mounts the full API including worker-protocol routes. Worker NetworkPolicies switch to
  that port.
- Prometheus scraping moves to a separate listener (`FACTORY_METRICS_ADDR`, default port `9090`), and the `PodMonitor`
  scrapes port `metrics`. `/metrics` is no longer served on port `8080`.
- With `proxy.trustedCidrs` (`FACTORY_TRUSTED_PROXIES`) set to the ingress controller's CIDR and an `https` public URL,
  the server sends `Strict-Transport-Security`, redirects forwarded HTTP requests (`X-Forwarded-Proto: http`, except
  `/healthz` and `/readyz`) to HTTPS with `308 Permanent Redirect`, and reads `X-Forwarded-For` right-to-left (skipping
  trusted proxies) so sign-in rate limiting applies per client IP instead of sharing one bucket for every user.

### TLS choices

- **cert-manager:** install cert-manager with a `ClusterIssuer` (for example Let's Encrypt) and set
  `ingress.annotations["cert-manager.io/cluster-issuer"]`. cert-manager populates and renews `ingress.tls.secretName`
  automatically.
- **AKS App Routing:** set `ingress.className: webapprouting.kubernetes.azure.com` and attach a Key Vault certificate
  with `kubernetes.azure.com/tls-cert-keyvault-uri`, or create `factory-tls` (`kubernetes.io/tls`) yourself and set
  `ingress.tls.secretName`.

### Rotating certificates and OIDC secrets

- **TLS certificate:** cert-manager renews certificates before expiry without restarting the server. For a manually
  managed Secret, replace the `kubernetes.io/tls` Secret in `factory` (`kubectl -n factory create secret tls ...
  --dry-run=client -o yaml | kubectl apply -f -`); the ingress controller reloads it.
- **OIDC client secret:** create a new client secret at the identity provider, update `factory/factory-oidc` (key
  `client-secret`), roll the server (`kubectl -n factory rollout restart deployment/factory`), verify sign-in works,
  then delete the old secret at the provider. Existing user sessions survive the rotation.

### Taking the UI off the internet

To remove public access immediately without stopping workers or the API inside the cluster:

```sh
helm upgrade factory deploy/chart -n factory --reuse-values --set ingress.enabled=false
```

This deletes the `Ingress` resource. The server stays reachable via `kubectl -n factory port-forward service/factory 8080:80`
while `service.type` is `ClusterIP`.

## Live previews

To serve authenticated live previews of in-review pull requests ([previews.md](previews.md),
[decision 0003](decisions/0003-preview-domain.md)), configure a wildcard DNS record (`*.<previews.domain>`) pointing
at your Ingress controller, provision a wildcard TLS certificate Secret (typically via cert-manager with DNS-01),
and enable `previews` alongside `ingress`:

```yaml
previews:
  enabled: true
  domain: previews.example.dev
  tls:
    enabled: true
    secretName: factory-preview-tls
  defaultTtl: "8h"
  maxTtl: "24h"
  maxConcurrent: 4
  maxPerRepo: 2
```

When `previews.enabled` is true:

- The Ingress adds a wildcard rule for `*.<previews.domain>` routing `/` to the factory Service's `http` port, and
  (when `previews.tls.enabled` is true) a TLS entry for `*.<previews.domain>`.
- The server deployment receives `FACTORY_PREVIEW_DOMAIN`, `FACTORY_PREVIEW_DEFAULT_TTL`, `FACTORY_PREVIEW_MAX_TTL`,
  `FACTORY_LAUNCHER_MAX_PREVIEWS`, `FACTORY_LAUNCHER_MAX_PREVIEWS_PER_REPO`, `FACTORY_PREVIEW_MAX_REQUEST_BYTES`, and
  `FACTORY_PREVIEW_IDLE_TIMEOUT`.
- A separate `CiliumNetworkPolicy` or `NetworkPolicy` (`factory-preview`) in `workers.namespace` allows TCP ingress
  on ports `1024`-`65535` exclusively to pods labeled `factory.autobutler.org/preview: "true"` from this release's
  server pods. Non-preview build and agent pods remain default-deny ingress. When `networkPolicy.server.enabled` is
  true, the server policy also adds matching egress to preview-labeled pods.
- Size the `factory-workers` `ResourceQuota` for `launcher.maxSandboxes + previews.maxConcurrent` concurrent pods.

## Enqueue a first item

With the server running, port-forward its Service and read the API token from its Secret:

```sh
kubectl -n factory port-forward service/factory 8080:80 &
export FACTORY_API_TOKEN="$(kubectl -n factory get secret factory-api-token -o jsonpath='{.data.token}' | base64 -d)"
```

POST one item to `/api/v1/work` with a title, a body and the repositories to work on. The `Idempotency-Key` header
makes a repeat of the same request return the first item instead of creating another
([api.md](api.md#enqueueing-work)):

```sh
id="$(curl -sS -X POST http://127.0.0.1:8080/api/v1/work \
  -H "Authorization: Bearer $FACTORY_API_TOKEN" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: first-item' \
  -d '{"title": "fix a typo in the README", "body": "README.md says \"recieve\"; make it \"receive\".", "repos": ["autobutler-org/quark"]}' \
  | jq -r .item.id)"
echo "$id"
```

The item starts in `ready`. The launcher plans it, moves it to `in_progress`, and starts a worker Job for it. With a
GitHub App, each repository needs a `.factory/config.toml` on its default branch and the App installed on it;
without one the item goes to `blocked` with the reason. Watch it:

```sh
curl -sS -H "Authorization: Bearer $FACTORY_API_TOKEN" "http://127.0.0.1:8080/api/v1/work/$id/events" | jq
curl -sS -H "Authorization: Bearer $FACTORY_API_TOKEN" "http://127.0.0.1:8080/api/v1/work/$id/graph" | jq
kubectl -n factory-workers get jobs -l app.kubernetes.io/name=factory-worker --watch
```

The events list the item's transitions, oldest first, with the reason for any block. The graph answers `404` until
the item is planned, then shows each step and its state. The web UI at `http://127.0.0.1:8080/` shows the same item.

Check the whole setup with `factory doctor`, through the port-forward and token above:

```sh
FACTORY_SERVER=http://127.0.0.1:8080 factory doctor
```

Each failing check prints its fix; [cli.md](cli.md#factory-doctor) lists the checks.

## Upgrade

On our cluster a release tag upgrades it ([Deploying a release](#deploying-a-release)). Elsewhere, run the same
`helm upgrade --install` with the new `image.tag`. Each new server pod runs the migrations in its
`migrate` init container before the server starts. If they fail, the new pod never becomes ready, the old pod keeps
serving, and the kubelet retries with backoff. Add `--wait` to make `helm upgrade` fail when that happens. To read
the migration's output:

```sh
kubectl -n factory logs deployment/factory -c migrate
```

### Upgrading to workload identity

The release that moves workers from the shared token to their pods' ServiceAccount tokens (#15) changes the server
and the worker image together: an old worker cannot register with the new server (it sends no ServiceAccount token),
and a new worker cannot register with an old server (it sends no shared token). Roll it out in this order:

1. Let running sandboxes finish, or accept that their steps return to `ready` when their leases expire: with the
   launcher off for a moment (`launcher.enabled=false`), no new Jobs start.
2. `helm upgrade` the chart at the new release. That updates the server image, adds the ClusterRoleBinding to
   `system:auth-delegator`, and points `launcher.image`'s default at the same release's worker image. Wait for the
   rollout (`kubectl -n factory rollout status deployment/factory`).
3. Rebuild every image built `FROM` the worker image, such as quark's, from the new release's tag, and push it under
   the same allowed prefix. A derived image still on the old base registers, ignores the credential it gets back, and
   is refused (`401`) on its first heartbeat; its chain uses up the step's attempts until the image is rebuilt.
4. Turn the launcher back on. A worker that logs `the session boundary does not hold` refuses to run sessions on
   this runtime (for example a RuntimeClass that does not honor non-dumpable processes); remove
   `launcher.runtimeClassName` or see [worker.md](architecture/worker.md#the-session-boundary). The first Job's log
   shows `registered`; `kubectl -n factory logs deployment/factory`
   shows `worker pod registered` with the sandbox and pod.
5. Delete the Secret `factory-workers/factory-worker-api-token`; nothing reads it any more.

If registration fails with `500` and the server log says `system:auth-delegator`, the ClusterRoleBinding is missing:
the chart was not upgraded, or the cluster forbids Helm from creating cluster-scoped objects.

## Worker Jobs

```sh
kubectl -n factory-workers get jobs -l app.kubernetes.io/name=factory-worker
kubectl -n factory-workers logs job/<name> --all-containers --prefix
```

Kubernetes deletes a finished Job an hour after it ends, and its log with it. Without cluster access, the API serves
the same log to any holder of the API token: `GET /api/v1/work/{id}/sandboxes` lists an item's sandboxes and
`GET /api/v1/work/{id}/sandboxes/{name}/logs` reads one ([api.md](api.md#sandbox-logs)). The server reads it with the
`pods/log` get its Role grants in the worker namespace.

The web UI shows the same log. A work item's page has a **Worker logs** section with a pane per sandbox, and the
Workers page links each worker that holds work to its log (`/work/{id}/sandboxes/{name}`). A pane follows a running
sandbox every 5 seconds unless **Pause following** or the global **Pause updates** is on, and stops once the sandbox
has ended. It keeps the last 1000 lines; older lines are only in `kubectl logs`. Lines show as time, level and message
for the worker's own records and as a one-line summary for agent events; **Show raw lines** shows them as written.

## Giving a repository its own tools

The worker image carries what every repository needs. A repository that needs more, such as Flutter, gets an image
of its own instead of adding to the shared one:

1. Write a Dockerfile `FROM ghcr.io/autobutler-org/factory-worker:<tag>` that installs the tools and keeps the
   contract at the top of [`Dockerfile.worker`](../Dockerfile.worker): `tini -- factory` as the entrypoint, keeping
   uid `1000` (`factory`) and uid `1001` (`session`) in gid `1000`, ending as `USER 1000:1000`, every tool on `PATH`
   with any runtime cache writable by uid `1001` / gid `1000` (no other environment variable reaches the gate or a
   session, and the gate's `HOME` is an empty scratch directory), and Claude Code left installed under `/home/session`.
2. Build it for the worker nodes' architecture (arm64 here) and push it under a prefix in `launcher.allowedImages`
   (`ghcr.io/autobutler-org/` in our cluster's values), public or otherwise pullable without credentials: the Jobs
   have no `imagePullSecrets`. Keep it small enough to pull within `launcher.pendingTimeout`.
3. Name it in the repository's `.factory/config.toml` with a tag or digest:
   `image = "ghcr.io/autobutler-org/quark-worker:1.4.0"`.

The next item planned for the repository runs in that image. An item already planned keeps the image it was planned
with until it is replanned. An image outside the allowlist, or written without a tag or digest, blocks the item with
the reason; it never falls back to the default image. The image runs in the cluster with the model API key and a
code host token, so the allowlist (`launcher.allowedImages`, `--launcher-allowed-images`) is the control on what
code may run there; leave it empty to keep every repository on the default image.

The base tag pins the worker binary as well. The server and the worker promise each other no compatibility across
versions yet, so rebuild each derived image from the new base tag when you cut a factory release, and bump the tag in
the repository's config.

## Server NetworkPolicy

With `networkPolicy.enabled` and `networkPolicy.server.enabled` both true, the chart puts the server pods in default
deny and allows:

- Ingress on 8080 (or `internalService.port` when `ingress.enabled=true`) from worker pods (`app.kubernetes.io/name: factory-worker` in `workers.namespace`), and on 8080 (plus `metrics.port` when metrics run on a separate port) from each peer in `networkPolicy.server.ingressFrom`.
- Egress to cluster DNS (`k8s-app: kube-dns` in `kube-system`), to the in-cluster Postgres pods on 5432 when
  `postgres.enabled` is true, and to `networkPolicy.server.egress.ports` (443, 5432, 6443) on
  `networkPolicy.server.egress.cidrs` (`0.0.0.0/0`). That covers the Kubernetes API (443 on AKS, 6443 on most
  self-managed clusters), the code host and an external Postgres wherever they are. Narrow the CIDRs once you know
  their addresses; an API server or database left out stops the server (readiness fails, launcher errors).

It is off by default, and off in our cluster's values, because what else must reach the server depends on the
cluster. Before turning it on, list in `ingressFrom` every source that applies:

- A `LoadBalancer` Service: the clients' addresses as an `ipBlock` (`0.0.0.0/0` for one open to the internet). With
  `externalTrafficPolicy: Cluster` the source may be a node address instead.
- The metrics scraper, once `/metrics` exists (#13): on AKS, the managed Prometheus pods in `kube-system` (check
  their labels with `kubectl -n kube-system get pods --show-labels | grep ama-metrics`).
- The API server's Service proxy, which the deploy workflow's `/readyz` check uses. On AKS it arrives through the
  konnectivity agent in `kube-system`; on other clusters, from the control plane's addresses.

`kubectl port-forward` and the kubelet's probes are not affected. On Cilium, check after enabling that the server
still reaches the API server (`kubectl -n factory logs deploy/factory` shows launcher errors if not): Cilium gives
the API server a reserved identity that CIDR rules may not select. The policy has not yet been enabled on a live
cluster.

## Turning the launcher off

```sh
helm upgrade factory deploy/chart -n factory --reuse-values --set launcher.enabled=false
```

The server then behaves as it did before the launcher existed and starts no Jobs. The worker namespace resources stay
in place.

## Cutting a release

Push a tag `vX.Y.Z` on `main`. The `images` workflow builds both images for linux/amd64 and linux/arm64 and pushes
`ghcr.io/autobutler-org/factory` and `ghcr.io/autobutler-org/factory-worker` tagged `X.Y.Z`, `vX.Y.Z` and
`latest`, with the version stamped into the binary. Pull requests build both images without pushing. Once both are
pushed, the same run packages `deploy/chart` with chart version and `appVersion` `X.Y.Z` and pushes it as an OCI
artifact to `oci://ghcr.io/autobutler-org/charts/factory`, then deploys the tag to our cluster
([Deploying a release](#deploying-a-release)). Locally, `make build/image` and `make build/image/worker` build the
two images.

Install or upgrade from the published chart instead of a checkout:

```sh
helm upgrade --install factory oci://ghcr.io/autobutler-org/charts/factory --version X.Y.Z -n factory -f values.yaml
```

Its default image tag is `X.Y.Z`, the images of the same release. The first push creates the `charts/factory` package
on ghcr.io with the organization's default visibility; make it public, like the images, if clusters pull it without
credentials. The deploy workflow still installs from the checked-out tag, which holds the same chart.

## Deploying a release

The `deploy` workflow ([`.github/workflows/deploy.yml`](../.github/workflows/deploy.yml)) upgrades the `factory`
release in the `factory` namespace of the `autobutler-factory` AKS cluster. `images.yml` calls it after both images
and the chart for a `v*` tag are published; it never runs before they exist. It:

1. Checks out the tag, so the chart and [`deploy/chart/values-autobutler.yaml`](../deploy/chart/values-autobutler.yaml)
   are the tagged ones.
2. Logs in to Azure with GitHub OIDC (`azure/login`) as the deploy identity `id-autobutler-factory-deploy`. No Azure
   credential is stored in GitHub.
3. Gets a kubeconfig with `az aks get-credentials` and converts it with `kubelogin convert-kubeconfig -l azurecli`
   (local accounts are off; Kubernetes access is Entra with Azure RBAC).
4. Runs `helm upgrade --install factory deploy/chart -n factory -f deploy/chart/values-autobutler.yaml --set
   image.tag=<tag> --rollback-on-failure --wait --timeout 10m`. `--rollback-on-failure` is Helm 4's name for
   `--atomic`: a release that is not ready within ten minutes is rolled back to the previous revision and the job
   fails, with the previous release still serving.
5. Writes the Helm history, the rollout status, the server and worker image, and the pods to the job summary.
6. Checks `/readyz` through the API server's Service proxy
   (`kubectl get --raw /api/v1/namespaces/factory/services/factory:http/proxy/readyz`), so no public address is
   needed.

One deploy runs at a time (concurrency group `deploy-production`), and a running deploy is never canceled. If several
are queued, GitHub keeps only the newest.

### Rolling back

Run the workflow by hand with the earlier tag: Actions, `deploy`, Run workflow, `tag: v1.2.3`, or

```sh
gh workflow run deploy.yml --repo autobutler-org/factory -f tag=v1.2.3
```

It deploys that tag's chart, values and images the same way. Only tags that contain `deploy/chart/values-autobutler.yaml`
can be deployed this way; for an older tag, deploy by hand. `helm rollback factory <revision> -n factory` also works
from a machine with cluster access.

Migrations run in the server pod's `migrate` init container, so an upgrade applies them, and a rollback does not undo
them. Rolling back is safe only if the earlier version runs against the newer schema: keep every migration backward
compatible for one release (add columns and tables; drop or rename in the release after).

Running worker Jobs keep the image they started with until they finish; the launcher starts new Jobs on the new tag.
The deploy does not wait for them. The server and worker promise no compatibility across versions yet
([Giving a repository its own tools](#giving-a-repository-its-own-tools)), so a worker on the old image may fail its
step against the new server, and that step then fails or is retried under the lease rules
([architecture/workers.md](architecture/workers.md)). That is accepted for now; to avoid it, tag when
`kubectl -n factory-workers get jobs` shows none running.

### Deploying by hand

If GitHub Actions is down, run the same steps from a checkout of the tag with your own access (see
[`modules/factory/README.md`](https://github.com/autobutler-org/iac/blob/main/modules/factory/README.md) in iac for
the roles you need):

```sh
git checkout v1.2.3
az aks get-credentials --resource-group autobutler-factory --name autobutler-factory
kubelogin convert-kubeconfig -l azurecli
helm upgrade --install factory deploy/chart -n factory -f deploy/chart/values-autobutler.yaml \
  --set image.tag=v1.2.3 --rollback-on-failure --wait --timeout 10m
```

### Setup

The `production` GitHub environment holds the workflow's variables. None is secret, and the workflow reads no secret:

| Variable | Value |
| --- | --- |
| `AZURE_CLIENT_ID` | the iac output `factory_deploy_identity_client_id` |
| `AZURE_TENANT_ID` | the Entra tenant id |
| `AZURE_SUBSCRIPTION_ID` | the subscription holding `autobutler-factory` |
| `AKS_RESOURCE_GROUP` | `autobutler-factory` |
| `AKS_CLUSTER_NAME` | `autobutler-factory` |

The deploy identity trusts only the OIDC subject
`repo:autobutler-org@217851255/factory@1463156387:environment:production`, so only a job in that environment can
log in as it ([iac#127](https://github.com/autobutler-org/iac/issues/127)). Restrict the environment's deployment
branches and tags to `main` and `v*`, and add required reviewers there to gate deploys; the workflow does not change.

What the deploy identity may do, from iac `modules/factory/cluster.tf`, at the scope of the whole cluster:

- Azure Kubernetes Service Cluster User Role: fetch the kubeconfig.
- Azure Kubernetes Service RBAC Cluster Admin: every Kubernetes verb in every namespace.

That is more than the upgrade needs. The chart writes in `factory` and `factory-workers` and one cluster-scoped
StorageClass, and the checks read pods and proxy to the Service. Narrowing it to those namespaces is
[iac#128](https://github.com/autobutler-org/iac/issues/128).

## Dashboards and alerts

The dashboards and alert rules are in [`deploy/observability`](../deploy/observability); what they read is in
[observability.md](observability.md). They are Azure resources outside the cluster (the Managed Grafana instance and
the managed Prometheus workspace, provisioned in `autobutler-org/iac`), so the chart does not install them and has no
switch for them. Load them by hand until iac does. Nobody has loaded them into our Grafana or workspace yet, so the
commands below are what should work, not what was run.

Dashboards, with the `amg` extension of the Azure CLI and a role on the Grafana instance that may edit dashboards:

```sh
az grafana dashboard import -g <resource group> -n <grafana name> \
  --definition deploy/observability/dashboards/factory-overview.json --overwrite true
az grafana dashboard import -g <resource group> -n <grafana name> \
  --definition deploy/observability/dashboards/factory-adapters.json --overwrite true
```

Each dashboard has a `Prometheus` variable; pick the managed Prometheus data source there. The Adapters dashboard
shows no data until the adapter metrics land with #7.

Alert rules: managed Prometheus takes rules as Azure Prometheus rule groups, not as rule files. Convert
`deploy/observability/alerts/factory.rules.yaml` with Azure's
[az-prom-rules-converter](https://github.com/Azure/prometheus-collector/tree/main/tools/az-prom-rules-converter) into
an ARM template scoped to the workspace and the cluster, and deploy it with `az deployment group create`, or write the
same rules into iac's `azurerm_monitor_alert_prometheus_rule_group`. Route the alerts with an action group there. When
a rule changes here, load it again.

### What each alert means

| Alert | Means | What to do |
| --- | --- | --- |
| `FactoryReadyWorkWaiting` | An item has been in `ready` for over an hour. | Check the launcher is on and starting Jobs (`kubectl -n factory-workers get jobs`), and the server log for `launcher`. An item whose dependencies are unfinished, or that waits out its retry delay, also sits in `ready`; `GET /api/v1/work?state=ready` shows which. |
| `FactoryNoClusterWorkers` | Ready work exists and no cluster worker has been active for 15 minutes. | The launcher is off or its Jobs fail to start: check `launcher.enabled`, `kubectl -n factory-workers get pods`, the worker image pull, and the namespace's ResourceQuota. |
| `FactoryFailureRatioHigh` | Over a quarter of the items that ended in 6 hours failed. | Read the failed items' reasons (`GET /api/v1/status` lists the latest, and each item's events say why). A broken gate, an expired model key or a code host outage fails many items at once. |
| `FactoryLeaseExpirationsSpiking` | Claims lose their lease: workers stop heartbeating. | Worker pods are being killed (node pressure, evictions, OOM) or cannot reach the server; check the worker Jobs' pods and the network policy. |
| `FactoryStuckRevocationsSpiking` | Claims are revoked for going without a stage report for `--stuck-after`. | Sessions hang. Read the step's worker log ([Worker Jobs](#worker-jobs)); a model API outage or a session waiting for input looks like this. |
| `FactoryItemsWaitingOnPeople` | An item has been `blocked` or `in_review` for over 3 days. | A person has to act: unblock it, review and merge its pull request, or mark it `wont_fix`. |
| `FactoryAdapterErrors` | A tracker's deliveries are failing or rejected (#7). | Bad signatures mean the webhook secret differs between the tracker and the factory; `error` means the server failed to apply them, and its log says why. |
| `FactoryAdapterSilent` | A tracker has sent nothing for 24 hours (#7). | Check the webhook still exists and delivers in the tracker's settings. A quiet tracker can also just be quiet. |
| `FactoryPreviewStuckStarting` | A live preview has stayed in `starting` for more than 10 minutes (#29). | Read the preview sandbox logs (`factory logs` or `kubectl -n factory-workers logs`) and verify the repository's `preview.command` binds `0.0.0.0:$PORT` and answers `preview.ready_path` with 2xx/3xx. |

## In-cluster Postgres

Azure will not create the managed flexible server for our subscription, so for now Postgres runs in the cluster
(`postgres.enabled=true`, set in our cluster's values). It is one Postgres 17 pod with its data on an Azure disk.
**There are no backups.**

### Secrets

The chart creates no Secrets. Create the password, then the URL the server reads, before installing. The password
is hex so it needs no escaping in the URL:

```sh
password="$(openssl rand -hex 24)"
kubectl -n factory create secret generic factory-postgres --from-literal=password="$password"
kubectl -n factory create secret generic factory-database \
  --from-literal=url="postgres://factory:${password}@factory-postgres.factory.svc.cluster.local:5432/factory?sslmode=disable"
```

The host is `<release>-postgres.<namespace>.svc.cluster.local`; the commands above are for release `factory` in
namespace `factory`. The user and database are `postgres.user` and `postgres.database` (both `factory`).

`sslmode=disable` is acceptable here because the connection never leaves the cluster network and the chart's
NetworkPolicy admits port 5432 only from this release's server pods. It is still unencrypted traffic between
pods, a known gap.

The password Secret is read only when the data directory is first created. Changing it later does not change the
password. To rotate, change it in Postgres, then update both Secrets and restart the server:

```sh
kubectl -n factory exec -it factory-postgres-0 -- psql -U factory -d factory -c "ALTER USER factory PASSWORD '<new>'"
```

### Install

Run the `helm upgrade --install` from [Install](#install). On a first install the database is still starting when
the server pod starts: its `migrate` init container fails and is retried with backoff (the pod shows
`Init:Error` or `Init:CrashLoopBackOff` for a minute or two) until Postgres answers, then the server starts.

```sh
kubectl -n factory rollout status statefulset/factory-postgres
kubectl -n factory rollout status deployment/factory --timeout=10m
```

### Connecting

```sh
kubectl -n factory exec -it factory-postgres-0 -- psql -U factory -d factory
```

The socket connection inside the pod needs no password. Nothing outside the server pods can reach port 5432 while
`networkPolicy.enabled` is true; use `kubectl exec` or `kubectl port-forward` for anything else.

### What survives what

The data is on the claim `data-factory-postgres-0`, backed by an Azure disk. With our cluster's values the claim
uses the chart's StorageClass `factory-postgres` (`reclaimPolicy: Retain`, StandardSSD_LRS); with the cluster
default `managed-csi` the reclaim policy is Delete.

| Event | Data |
| --- | --- |
| Pod restart, crash, or rollout | Kept. The same disk is mounted again. |
| Node drain, upgrade, or replacement | Kept. The disk detaches and attaches to the new node. An LRS disk is zonal, so the pod can only run on a node in the disk's zone; with none there it stays Pending. |
| `helm uninstall` | Kept. Helm never deletes a StatefulSet's claims, and the claim retention policy is Retain. Installing again with the same release name and namespace reuses the claim. The StorageClass is deleted, which does not affect the bound volume. |
| Scaling the StatefulSet down | Kept, for the same reason. |
| Deleting the claim | With the Retain class, the PersistentVolume and the disk are kept (the volume becomes Released; a human must clear its `claimRef` to bind it again). With `managed-csi` or any Delete class, the disk is deleted and the data is gone. |
| Deleting the AKS cluster | **Gone.** A dynamically provisioned disk lives in the cluster's node resource group (`MC_...`), which Azure deletes with the cluster, whatever the reclaim policy. |

There are no backups. Take a dump before anything risky:

```sh
kubectl -n factory exec factory-postgres-0 -- pg_dump -U factory -d factory --format=custom > factory.dump
```

### Moving to a managed server later

1. Stop writes: `kubectl -n factory scale deployment/factory --replicas=0`.
2. Dump: the `pg_dump` command above.
3. Restore into the new server, which must exist with an empty database:
   `pg_restore --no-owner --dbname='<new url>' factory.dump`.
4. Point the server at it: `kubectl -n factory create secret generic factory-database --from-literal=url='<new url>'
   --dry-run=client -o yaml | kubectl apply -f -`.
5. `helm upgrade --install ... --set postgres.enabled=false` (or set it in your values). The server comes back on the
   new database. The claim and disk stay until deleted by hand:
   `kubectl -n factory delete pvc data-factory-postgres-0`, then the Released PersistentVolume and its disk.

### Limitations

- One replica: the database, and so the server, is down while the pod restarts or moves to another node.
- No backups. Losing the disk or the cluster loses the data.
- No TLS between the server and Postgres (`sslmode=disable`).
- Major-version upgrades are manual: a new major cannot open the old data directory, so dump, install the new major
  on a new claim, and restore. `renovate.json` keeps Renovate on Postgres 17.
- Deferred: backups, replication, TLS for the database connection, a metrics exporter, and a disk owned by Terraform
  outside the node resource group.

## Known limitations

- Without `ingress.enabled` (the default), the Service serves plain HTTP with no TLS. Enable `ingress` with TLS
  and OIDC sign-in ([Public ingress and TLS](#public-ingress-and-tls)) before exposing the server to users.
- People sign in with OIDC only once a provider is chosen and configured ([Sign-in](#sign-in)), and only over HTTPS;
  until then they and scripts use API tokens an admin creates, or the shared bootstrap token. `factory login` needs
  the same provider and a public client for the device flow. The shared bootstrap token is still in use; removing it
  is a breaking change to schedule once people sign in. Workers hold none of these.
- Every credential with `work:read`, viewers included, can read every worker's log, which carries the agent transcript: command output and
  file contents the session printed. Logs are not kept after a worker Job is deleted.
- `/metrics` needs no credential. It carries counts and durations only, no IDs or names; enable `ingress.enabled` or
  `metrics.separatePort` to move it off the public HTTP port onto its own cluster-internal port (`9090`).
- No traces are exported: the chart does not set `OTEL_EXPORTER_OTLP_ENDPOINT` until a destination is chosen
  ([observability.md](observability.md#traces)).
- Dashboards and alert rules are loaded by hand, not by the chart or iac yet
  ([Dashboards and alerts](#dashboards-and-alerts)), and have not been tried against our Grafana yet.
- The server pods' NetworkPolicy is off by default and untried on a live cluster
  ([Server NetworkPolicy](#server-networkpolicy)).
- The in-cluster Postgres has no backups and one replica ([In-cluster Postgres](#in-cluster-postgres)).
