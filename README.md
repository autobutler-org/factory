# factory

factory is the autobutler-org software factory. It takes work from any tracker, records it and its state in
Postgres, hands it to agent workers running in our Kubernetes cluster, and shows what is happening at every
moment. It ships as one Go binary, `factory`.

It is early. The plan and its issues are in the epic, [#1](https://github.com/autobutler-org/factory/issues/1).

## Development

```sh
make setup   # download modules and build the dev tools pinned in go.mod
make help    # list every target
make check   # format, tidy, lint, sqlc, migration, and test checks, for Go and the web UI (needs Node, web/.nvmrc)
make build   # ./build/factory, serving the web UI and the API
make serve/web   # the web UI's dev server, proxying /api to a factory serve you started
make serve/postgres && make test/db   # run the database tests against a local Postgres (needs Docker)
make test/e2e   # the worker's end-to-end tests, against the same Postgres
```

[docs/development.md](docs/development.md) runs the whole factory locally with a fake code host and a fake agent:
`make dev/serve` and `make dev/worker` with no cluster, or `make dev/up` for the whole system in a local kind cluster.

Run the server against a migrated database with `factory migrate up` then `factory serve`, and a worker with
`factory worker --url ...`; [docs/config.md](docs/config.md) lists the settings and [docs/api.md](docs/api.md) the
routes. The server serves the web UI on every other path: a board of work by state, each item with its step graph
and timeline, and the workers. From it a person creates a work item and moves one to any state the server allows,
with a reason. People sign in with the OIDC provider when one is configured, or enter an API token once per tab; it refreshes every 5 seconds until
**Pause updates** in the header stops it. From a terminal, `factory login` signs in with the same provider
([docs/cli.md](docs/cli.md#signing-in)). Trackers reach it through input adapters:
[docs/adapters.md](docs/adapters.md) covers the GitHub webhook. [docs/operations.md](docs/operations.md) covers the container images and installing the Helm chart in
`deploy/chart`, which each release also publishes to `oci://ghcr.io/autobutler-org/charts/factory`. Metrics are at
`/metrics`, and traces are exported over OTLP when `OTEL_EXPORTER_OTLP_ENDPOINT` is set;
[docs/observability.md](docs/observability.md) covers both.

See [AGENTS.md](AGENTS.md) for the layout and conventions, and [CONTRIBUTING.md](CONTRIBUTING.md) for how to
open a pull request.

## License

[MIT No Attribution](LICENSE).
