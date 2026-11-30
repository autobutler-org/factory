# Development

How to run the factory on your own machine. There are two loops: one with no cluster, for changing server and worker
code quickly, and one on a local [kind](https://kind.sigs.k8s.io) cluster that runs the whole system as it is
deployed.

Neither needs a GitHub account or a model key. The code host is `fakegh` ([`cmd/fakegh`](../cmd/fakegh)), a fake of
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

## Troubleshooting

| Symptom | Fix |
| --- | --- |
| `Port 8080 is in use` | Stop what listens there (`lsof -i :8080`), or move the loop with `DEV_PORT=<port>`. |
| `Docker is not running` | Start Docker Desktop, or the docker daemon. |
| `make dev/worker`: `No factory server answers` | Start `make dev/serve` in another terminal first. |
| The worker exits at once and the item stays `ready` | The item has no repository the server can plan, or was enqueued before `fakegh` was up. Enqueue it again with a new `external_id`. |
