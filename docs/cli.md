# The `factory` command line

`factory` is the server, the worker, and the tool people use from a terminal. Every subcommand follows the
conventions below. The settings of `serve`, `worker` and `migrate` are in [config.md](config.md).

## Conventions

- `factory`, `factory -h`, `factory <group>` (such as `factory migrate`) and `factory <command> -h` print usage. With
  no arguments, or a group alone, the usage goes to stderr and the exit code is 2; asked for with `-h`, it goes to
  stdout and the exit code is 0.
- Exit codes: `0` success, `2` usage error (an unknown command or flag, a missing or extra argument), `1` runtime
  error.
- An error says what to do next: a usage error ends with `Run 'factory <command> --help' for usage.`, and a runtime
  error names the fix, for example `database is behind this binary's migrations: run 'factory migrate up'`.
- Flags may come before, between, or after a command's arguments. They are spelled `--name`; Go's `flag` package
  also accepts `-name`.
- One command table in `cmd/factory/commands.go` holds every command's name, arguments, summary and description,
  and each command defines its flags with their help text. `factory --help`, each command's usage, and dispatch are
  all generated from it, and so is shell completion, so neither can drift from behavior.

## Talking to a server

The commands that call the API (`status`, `tokens ...`, `work ...`, `workers ...`, `doctor`) take:

- the server's URL from `--server`, else `FACTORY_SERVER`. Neither set is a usage error that says to set one.
- the bearer token from `FACTORY_API_TOKEN`: an API token an admin created with `factory tokens create`, or the
  token the server was started with. There is deliberately no flag, so the token stays out of process listings.
- without `FACTORY_API_TOKEN`, the sign-in `factory login` stored for that server, if there is one. A sign-in for
  another server is never sent.
- `--output table` (the default) or `--output json`. JSON is the API's reply, indented, for scripts.

Their errors name the fix: a server that cannot be reached, a missing or refused token (revoked or expired ones say
to ask an admin for another), a sign-in that expired or was refused (run `factory login` again), a token without the
scope a command needs, an unknown item, or a route an older server does not have. When a server with sign-in
answers `401` and no `FACTORY_API_TOKEN` is set, a terminal is asked `Sign in now with 'factory login'? [Y/n]`, as it
is when the stored sign-in has expired; a run that is not on a terminal only gets the error and exit code 1.

## Signing in

`factory login [--server URL]` signs a person in with the server's identity provider by the OAuth device flow
(RFC 8628):

1. It asks the server which issuer and client to use (`GET /auth/cli`, [api.md](api.md#cli-sign-in)). A server
   without sign-in, or without a CLI client, says so, and the error names `FACTORY_API_TOKEN` as the other way in.
2. It asks the issuer for a code, prints the verification URL and the code on stderr, and polls the issuer at the
   interval it gives, slowing down when told to, until the person approves in a browser on any device, denies, the
   code expires (15 minutes when the issuer names no expiry), or the command is interrupted. Each request to the
   issuer times out after 10 seconds.
3. It verifies the ID token, asks the server who it is (`GET /api/v1/me`), and only if the server accepts it stores
   it, with the refresh token if the issuer gave one, in `factory/login.json` under the user config directory
   (`os.UserConfigDir`: `~/.config` on Linux, `~/Library/Application Support` on macOS), mode `0600`. A file others
   can read is refused until it is `chmod 600`. The tokens are never printed.

A command whose stored ID token expires within a minute refreshes it first and stores the new one; when the issuer
refuses, the command fails and says to run `factory login` again. Signing in to another server replaces the stored
sign-in; deleting the file signs out. `FACTORY_API_TOKEN`, when set, is sent instead.

## Commands

| Command | Does |
| --- | --- |
| `factory adapters replay <delivery> [--source S]` | Parse and apply a stored webhook delivery again (`POST /api/v1/adapters/{source}/deliveries/{id}/replay`), after a fix to its adapter or a server that stopped while applying it; `--source` defaults to `github`. Prints `applied`, `ignored` or `rejected` and why; a delivery still `rejected` exits 1. See [adapters.md](adapters.md#replaying-a-delivery). |
| `factory completion bash\|zsh\|fish` | Print a completion script generated from the command table: commands, groups, and each command's flags. Load it with `source <(factory completion bash)` (or `zsh`), or `factory completion fish \| source`. |
| `factory doctor [--worker]` | Check the setup; see below. |
| `factory login [--server URL]` | Sign in from this terminal by the device flow and store the sign-in; see [Signing in](#signing-in). |
| `factory migrate up`, `down`, `status` | Apply, roll back one, or report the database migrations. |
| `factory serve` | Serve the HTTP API and the web UI. |
| `factory status` | Work counts by state, workers by state, the item waiting in `ready` longest, and the five latest failures (`GET /api/v1/status`). |
| `factory tokens create <name> --role R \| --scopes S,... [--sources S,...] [--repos R,...] [--expires-in D]` | Create an API token (admin) and print it on stdout, once; the summary goes to stderr. Optional `--sources` and `--repos` limit enqueue and delivery writes. Roles and scopes are in [api.md](api.md#authentication-and-roles). |
| `factory tokens list` | The API tokens: name, scopes, source and repository limits, active, expired or revoked, created when and by whom. Never their secrets. |
| `factory tokens revoke <name>` | Revoke a token; the server refuses it from the next request on. |
| `factory version` | Print the version, commit, and build date stamped into the binary. |
| `factory work checkout <id>` | Print the setup for a locally claimed item: per repository, a `git clone` and a switch to the branch a worker would use (the remote one when it was pushed), then the item's title, source link and body. It runs nothing. An item not claimed locally says to claim or steal it. |
| `factory work claim <id>` | Claim a `ready` item for your own machine, held by your local worker (`POST /api/v1/work/{id}/claim`). Prints when the claim's lease ends: nothing in the CLI renews it, so the item goes back to `ready` then. An item already being worked says who to ask and how to steal it; one in another state says how to make it ready. |
| `factory work enqueue --title T [--body B] [--repos R,...] [--state design\|ready] ...` | Enqueue work by value; `--file F` (or `-` for stdin) sends a JSON item as `POST /api/v1/work` takes it. A repeat of a sourced item or an `--idempotency-key` returns the first. `factory work enqueue <url>` enqueues a tracker item by reference (a GitHub issue URL), with only `--state`, `--priority`, `--blocked-by` and `--requires` beside it. `--from-file F.jsonl` (or `-`) enqueues one JSON item per line, 100 to a `POST /api/v1/work:batch`; it prints each result by line, names each refused line on stderr, and then exits 1. |
| `factory work exec <id> [--sandbox NAME] [-- command...]` | Open a shell, or run a command, in the sandbox working an item (admin), through the server ([api.md](api.md#exec-sessions)). A terminal gets a TTY in raw mode; otherwise input is piped. Exits with the command's exit code. An item with no running sandbox, or with several and no `--sandbox`, says what to do. |
| `factory work list [--state S] [--source S] [--repo R] [--claimed-by ID \| --mine] [--limit N] [--cursor C]` | A table of work items, highest priority first, then oldest. The next page's cursor goes to stderr. `--mine` filters to items you have claimed locally (cannot be combined with `--claimed-by`). |
| `factory work logs <id> [-f]` | Print the last lines of the worker log of the item's newest running sandbox (or newest sandbox), and with `-f`/`--follow` keep polling for new lines every two seconds until interrupted. `--output json` prints one JSON object per line. An item with no sandbox says so and how to see its state. |
| `factory work move <id> <state> [--reason R]` | Ask the state machine to move an item. When it refuses, the states the item may move to from where it is are printed, and the exit code is 1. |
| `factory work preview <id> [start\|stop] [--repo R] [--json]` | List an item's live previews (repo, state, URL, time remaining, commit SHA), or start/restart or stop them. |
| `factory work release <id> [--reason R]` | Give back an item you hold under a local claim; it goes back to `ready`, not counted as an attempt. Someone else's claim, or one whose lease ran out, says what to do instead. |
| `factory work show <id>` | One item, its latest step graph, and its event timeline. |
| `factory work steal <id>` | Take an `in_progress` item from the cluster worker or person working it, as your local claim (admin). The timeline records you and who it was taken from. |
| `factory worker` | Run the step executor in a worker sandbox. |
| `factory workers list` | The worker registry: name, kind, state, version, last seen, and what each holds. |

## `factory doctor`

Each check prints `pass`, `fail` or `skip`; a failure prints its fix. A `skip` does not apply here (the sandbox
runtime with the launcher off, a version that is not a release) and does not fail doctor. Doctor exits 1 when any
check fails, and its last line names every failing check.

Without `--worker` it checks the server named by `--server` or `FACTORY_SERVER`:

| Check | How |
| --- | --- |
| server reachable | `GET /healthz` answers. |
| stored sign-in | The sign-in `factory login` stored for this server: `pass` with who and until when (refreshing it if it is about to expire) and the scopes the server gives it; `fail` when it has expired and cannot be refreshed, with the fix `factory login`; `fail` when there is none and the server asks for a sign-in; `skip` when there is none and the server needs none, or `FACTORY_API_TOKEN` is set. |
| token accepted | `GET /api/v1/admin/doctor` accepts `FACTORY_API_TOKEN`, or else the stored sign-in. |
| version compatible | The server's version and this binary's are the same release, or releases with the same major and minor version. A build that is not a release (`dev`, a bare commit) is skipped. |
| database reachable and migrated | Server side: the readiness check. Behind on migrations offers `factory migrate up`. |
| code host credential | Server side: the GitHub App authenticates and is installed somewhere (`GET /app/installations`). Fails with no App configured. |
| sandbox runtime reachable | Server side: the launcher lists its worker Jobs. Skipped with the launcher off. |
| cluster worker active | Server side: at least one cluster worker is `active`. With the launcher on, a worker starts only when an item is ready, so an idle factory fails this check. |

With `--worker`, run inside a worker image, it checks the machine instead: `git` runs, each agent CLI in
`--harnesses` is installed and logged in (its model credential; one not ready is skipped while another is, and
all fail when none is), and `--work-dir` is writable. `--work-dir` and `--harnesses` default to
`FACTORY_WORK_DIR` and `FACTORY_HARNESSES`, as `factory worker` reads them.

Not checked yet, and listed as such rather than passed: each adapter's secret (#7, #8) and the telemetry exporter
(#13). Each check lands with its feature.

On a terminal, a failed check whose fix is a factory command asks `Run '<command>' now? [Y/n]` and runs it on yes.
Two checks have one today: the database check, `factory migrate up`, which reads `FACTORY_DATABASE_URL` on this
machine, and the stored sign-in, `factory login --server <the server>`.
A run that is not on a terminal never asks.

## Tests

`cmd/factory/testdata/` holds golden files: the help text of `factory`, every group, and every command, each read
command's table and JSON output against a fake server, and the output of each command's error paths. A test fails
when an error path's output names no next step. `make test` compares against them; after an intended change,
`make test/golden` rewrites them, and the diff is part of the pull request.
