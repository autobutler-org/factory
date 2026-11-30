# Development

How to run the factory on your own machine. There are two loops: one with no cluster, for changing server and worker
code quickly, and one on a local [kind](https://kind.sigs.k8s.io) cluster that runs the whole system as it is
deployed.

In their default mode neither needs a GitHub account or a model key. The code host is `fakegh` ([`cmd/fakegh`](../cmd/fakegh)), a fake of
the GitHub API for one repository, `dev/hello`, that also serves that repository over git's smart HTTP protocol and
acts as the GitHub App that mints installation tokens. The agent is the fake agent: [`cmd/fakeagent/claude`](../cmd/fakeagent/claude)
stands in for the `claude` CLI and runs [`cmd/fakeagent`](../cmd/fakeagent) with a fixed script. Both are development
code: they are in no released binary or image.

## The no-cluster loop

For changing the API, the planner, the state machine, and the step implementations. There is no launcher in this
loop: you run the worker yourself.

Needs Go, Docker (for the compose Postgres), `git`, `curl` and `openssl`.

1. In one terminal, `make dev/serve`. It starts the compose Postgres, applies the migrations, starts `fakegh` on
   `127.0.0.1:8081` (it seeds `dev/hello` in `build/dev/git` on first start), and runs `factory serve` on
   `127.0.0.1:8080` with the API token `factory-dev` and `fakegh` as its GitHub App. `air` rebuilds and restarts the
   server on every Go change. Ctrl-C stops the server and `fakegh`; `make clean/postgres` stops Postgres.

2. Enqueue an item:

   ```sh
   curl -sS -X POST http://127.0.0.1:8080/api/v1/work \
     -H 'Authorization: Bearer factory-dev' -H 'Content-Type: application/json' \
     -d '{"source": "dev", "external_id": "hello-1", "title": "add hello.txt", "repos": ["dev/hello"]}'
   ```

   Change `external_id` for each new item: the same one returns the existing item.

3. In another terminal, `make dev/worker`. It runs `factory worker` on the host with the fake agent first on `PATH`,
   cloning from and pushing to `fakegh`. It works until the server has no step left to hand out, then exits. The
   item ends `in_review` with a pull request in `fakegh`:

   ```sh
   curl -sS -H 'Authorization: Bearer factory-dev' http://127.0.0.1:8080/api/v1/work?state=in_review
   curl -sS -H 'Authorization: Bearer factory-dev' http://127.0.0.1:8081/repos/dev/hello/pulls
   ```

`DEV_PORT` and `FAKEGH_PORT` move the two ports, for example `make dev/serve DEV_PORT=9080`; pass the same to
`make dev/worker`. A new migration needs a restart of `make dev/serve`, which applies migrations only when it starts.

### What the fakes do

- `fakegh` keeps pull requests, comments and minted tokens in memory; restarting it forgets them, while the git
  repository in `build/dev/git` stays. `rm -rf build/dev/git` reseeds it. It verifies the App JWT the server signs
  with `build/dev/github-app.pem`, a key `make dev/serve` generates once, and accepts git and API calls only with a
  token it minted or `factory-dev`. Every branch's head commit is the same fixed SHA, and it reports no check runs.
- The seeded `dev/hello` has a README and a `.factory/config.toml` whose gate is `test -f hello.txt`.
- The fake agent writes `hello.txt` and the pull request text for an implement session, passes every review, and
  writes `fixed.txt` for a gate fix.

## The kind loop

The whole system as it is deployed: the chart, the server with its launcher, Postgres in the cluster, and a worker
Job per sandbox, admitted under Pod Security `restricted` and a ResourceQuota. Use it for the chart, the launcher,
the sandbox package, the images and anything that only shows up with a real API server.

Needs Docker, [kind](https://kind.sigs.k8s.io), `kubectl`, `helm` and `openssl`; the Makefile pins the versions CI
installs (`KIND_VERSION`, `KUBECTL_VERSION`, `HELM_VERSION`), and `make dev/doctor` wants at least their minor
version. Go and Node are not needed: the images build them. Give Docker at least 4 GiB of memory.

```sh
make dev/doctor   # Docker running, kind, kubectl and helm recent enough, memory, ports; each failure prints its fix
make dev/up       # create or update everything below; safe to run again
```

`make dev/up` runs the `dev/doctor` checks first and stops before changing anything if one fails. Then it:

1. Creates the kind cluster `factory-dev` from [`dev/kind.yaml`](../dev/kind.yaml), unless it exists: a control
   plane, which also runs the server, Postgres and `fakegh`, and a worker node with the label and taint of our real
   worker pool (`factory.autobutler.org/workers=true`).
2. Builds the server image, the worker image, and the development images from [`Dockerfile.dev`](../Dockerfile.dev)
   for the host's architecture, and loads them with `kind load`. No registry, no push.
3. Applies [`dev/cluster.yaml`](../dev/cluster.yaml): the `factory` and `factory-workers` namespaces, both enforcing
   Pod Security `restricted`, and a ResourceQuota `workers` sized for two sandboxes.
4. Creates the Secrets with generated values, kept in `build/dev/kind` so a second run reuses them.
5. Deploys `fakegh` ([`dev/fakegh.yaml`](../dev/fakegh.yaml)), then installs the chart with
   [`deploy/chart/values-dev.yaml`](../deploy/chart/values-dev.yaml): Postgres in the cluster, the launcher on, the
   Service as `ClusterIP`. The server's RBAC is the chart's, unchanged.
6. Port-forwards the API to `127.0.0.1:8080` and `fakegh` to `127.0.0.1:8081`, and prints the URL, the token and the
   next commands.

Then enqueue an item with the curl it prints:

```sh
export FACTORY_API_TOKEN=$(cat build/dev/kind/api-token)
curl -sS -X POST http://127.0.0.1:8080/api/v1/work -H "Authorization: Bearer $FACTORY_API_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"source": "dev", "external_id": "hello-1", "title": "add hello.txt", "repos": ["dev/hello"]}'
```

The launcher starts a worker Job in `factory-workers`; within a few minutes the item is `in_review` with a pull
request in `fakegh` (`curl -sS -H "Authorization: Bearer $FACTORY_API_TOKEN" http://127.0.0.1:8081/repos/dev/hello/pulls`).
The web UI is at <http://127.0.0.1:8080> and asks for the same token.

| Target | Does |
| --- | --- |
| `make dev/reload` | Rebuilds and loads the images and restarts the server, for the edit and retry cycle. New worker Jobs run the new worker image. |
| `make dev/logs` | Follows the server's log and the newest worker Job's. |
| `make dev/down` | Deletes the cluster, its port-forwards and `build/dev/kind`. Nothing is left: no cluster, no container, no volume. |

`fakegh` keeps its state in memory, and a reload does not restart it. After changing `cmd/fakegh`, run
`make dev/up` again and `kubectl --context kind-factory-dev -n factory rollout restart deployment/fakegh`.

## Three modes

The cluster is local; GitHub and the model are not. `MODE` picks where they come from, for example
`make dev/up MODE=real-agent`. Pass the same `MODE` to `make dev/reload`.

| Mode | Code host | Agent | Needs |
| --- | --- | --- | --- |
| `fake` (default) | `fakegh` in the cluster, with the seeded `dev/hello` | The fake agent, in the `worker-fake` image | Nothing. Offline once the images are built. CI runs this mode. |
| `real-agent` | `fakegh` | Claude Code, in the `worker-real-agent` image | `ANTHROPIC_API_KEY` in your environment |
| `real` | github.com through a GitHub App you provide | Claude Code, in the released worker image's build | `ANTHROPIC_API_KEY`, `GITHUB_APP_ID`, `GITHUB_APP_KEY_FILE` (the App's `.pem`), and a test repository with the App installed |

The two development worker images are the worker image with only the environment changed (`FACTORY_GIT_URL` and
`FACTORY_GITHUB_API_URL` point at `fakegh`), plus, for `worker-fake`, the fake agent first on `PATH` as `claude`. In
`real` mode the chart gets your App's ID and key and talks to api.github.com, `fakegh` is not deployed, and you
enqueue an item for your test repository: replace `dev/hello` in the curl with it. The App needs the permissions in
[architecture/codehost.md](architecture/codehost.md) and must be installed on that repository.

`real-agent` and `real` are built but have not been run end to end: they need a model key and a GitHub App, which CI
does not have. The first person to run `real` mode should open a pull request on a test repository, then record the
result here.

## Differences from our cluster

- kind's default network does not enforce the worker egress policy as our Cilium cluster does, and that policy would
  not let workers reach `fakegh` in the cluster, so `values-dev.yaml` turns `networkPolicy` off. The egress rules are
  not exercised here. Running Cilium in kind (`CNI=cilium`, which #35 suggests) is not built.
- No managed Prometheus or Grafana, no load balancer, no Entra sign-in, and no TLS.
- Storage is a local path on the kind node and is lost with `make dev/down`.
- Worker sandboxes ask for less (250m CPU and 512Mi to start) than in our cluster, and at most two run at once.
- `fakegh` gives every branch the same head commit and reports no checks; see [What the fakes do](#what-the-fakes-do).

## In CI

Two jobs in [`ci.yml`](../.github/workflows/ci.yml) run these loops on every pull request they cover
([`path-filters.yml`](../.github/path-filters.yml)):

- `dev-loop` runs `make dev/serve`, the curl above, and `make dev/worker`, and checks the item is `in_review` with a
  pull request in `fakegh`.
- `kind` installs the pinned kind, kubectl and helm, with no Go, and runs `make dev/up` in `fake` mode, the curl, and
  waits for `in_review` and the pull request. Then it runs `make dev/up` again, makes a server change and times
  `make dev/reload` until the server reports the new build, and checks `make dev/down` leaves no cluster, container
  or Docker volume. On failure it uploads `kind-diagnostics`: the server's, `fakegh`'s and each worker pod's logs,
  the pods', Jobs' and quota's descriptions, the cluster's events, and the item with its events, graph, outputs and
  sandboxes. Start a stuck item there: the item's events say which step it reached, and the worker pod's log and
  description say why it went no further.

## Troubleshooting

| Symptom | Fix |
| --- | --- |
| `Port 8080 is in use` | Stop what listens there (`lsof -i :8080`), or move the loop with `DEV_PORT=<port>`. |
| `Docker is not running` | Start Docker Desktop, or the docker daemon. |
| `make dev/worker`: `No factory server answers` | Start `make dev/serve` in another terminal first. |
| `make dev/up`: `kind is not installed` or another check fails | Run the command the check prints, then `make dev/up` again. `make dev/doctor` repeats the checks alone. |
| A pod is in `ErrImageNeverPull` (image not loaded) | The image was not loaded into the cluster. Run `make dev/reload`; check `docker exec factory-dev-control-plane crictl images` lists `factory`, `factory-worker-dev` and `factory-fakegh`. On Docker Desktop with the containerd image store, a failing `kind load` is fixed by upgrading kind. |
| A worker pod stays `Pending` | `kubectl --context kind-factory-dev -n factory-workers describe pod` names the reason: `exceeded quota` means two sandboxes already run; `untolerated taint` or `didn't match node selector` means the worker node lost its label or taint (recreate the cluster with `make dev/down dev/up`); `Insufficient memory` means Docker needs more memory. |
| `make dev/up`: `port 8080 is in use` | Stop what listens there, or `make dev/up DEV_PORT=9080 FAKEGH_PORT=9081`. A port-forward from an earlier `make dev/up` is stopped and started again by the next one. |
| The API stops answering after a while | The port-forward broke (it does when the server pod restarts). `make dev/up` or `make dev/reload` starts it again. |
| An item is stuck | `make dev/logs`, then `curl -sS -H "Authorization: Bearer $FACTORY_API_TOKEN" http://127.0.0.1:8080/api/v1/work/<id>/events`, and `kubectl --context kind-factory-dev -n factory-workers describe pods`. |
| The worker exits at once and the item stays `ready` | The item has no repository the server can plan, or was enqueued before `fakegh` was up. Enqueue it again with a new `external_id`. |
