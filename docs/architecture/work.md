# Work items and their state machine

A work item is one unit of work the factory tracks: an issue from a tracker, or something enqueued directly. The
`internal/work` service is the only code that changes an item's state. Every state change writes a
`work_events` row in the same transaction, so the history of an item is always complete.

## Tables

| Table | What it holds |
| --- | --- |
| `work_items` | The item: its identity (`id`, and `source` plus `external_id` when it lives in a tracker), `title`, `body`, `repos` (an array of opaque repository names), `state`, `stage`, `state_reason`, `priority` (higher first), `attempts`, `outputs_done`, `kind` (`feature`, `fix` or `chore`; default `feature`) and, for a fix, `fixes_output_id`, the output it repairs. |
| `work_events` | Append-only history: who (`actor_kind`, `actor_id`) did what (`type`) and when (`at`), with `from_state`, `to_state` and a JSON `payload`. A trigger rejects every `UPDATE` and `DELETE`. |
| `work_dependencies` | `work_item_id` is blocked by `blocked_by_id`. |
| `work_outputs` | The pull requests and commits an item produced, one row each, possibly across several repositories, with `first_commit_at` (given by the recorder, or when the output was first recorded) and `merged_at` (when it was first seen merged). |
| `deployments` | Production deployments of a repository (#23): `repo`, `environment`, `sha`, `status` (`success` or `failure`), `started_at`, `finished_at`, `source` and `external_id` (unique together), `external_url`. See [dora.md](../dora.md). |
| `output_deployments` | Which deployment shipped each output: the first successful production deployment of its repository that finished at or after the output merged. |
| `change_failures` | Changes that failed in production: `repo`, the `deployment_id` blamed, `detected_at`, `resolved_at` and `resolved_by_deployment_id`, `fix_work_item_id`, `source` and `external_id` (unique together), `note`. |
| `inbound_events` | Each webhook delivery an input adapter received (#7), and each call to the API input adapter (#18, source `api`): `source` and `delivery_id` (unique together), `received_at`, `headers`, `payload`, `actor` (the API caller; empty for a webhook), and once it is done `processed_at`, `result` (`applied`, `ignored`, `rejected` or `error`) and `error`, why it did not simply apply. It is the replay memory, so a delivery sent twice is applied once across restarts and replicas; see [api.md](../api.md#webhooks). |
| `work_graphs`, `work_steps`, `work_step_edges` | The plan of the work as a graph of steps; see [graph.md](graph.md). |

`state` is checked by the database as well as by Go. `(source, external_id)` is unique; both are null for work
that exists only in the factory. A pull request output is unique on `(repo, kind, url)` and a commit on
`(repo, sha)`; recording an output that already belongs to another item is refused.

## States

```mermaid
stateDiagram-v2
    [*] --> design
    [*] --> ready
    design --> ready
    design --> blocked
    design --> wont_fix
    ready --> in_progress
    ready --> design
    ready --> blocked
    ready --> wont_fix
    in_progress --> in_review
    in_progress --> ready: released or retrying
    in_progress --> blocked
    in_progress --> failed
    in_progress --> completed
    in_review --> in_progress: changes requested
    in_review --> completed
    in_review --> blocked
    in_review --> failed
    in_review --> wont_fix
    blocked --> design
    blocked --> ready
    blocked --> wont_fix
    blocked --> completed: its pull requests merged
    failed --> ready: retry
    failed --> wont_fix
    failed --> completed: its pull requests merged
    completed --> design: reopen
    completed --> ready: reopen
    wont_fix --> design: reopen
    wont_fix --> ready: reopen
```

| State | Meaning |
| --- | --- |
| `design` | Being specified, not ready to build |
| `ready` | Can be claimed |
| `in_progress` | Claimed and being worked: by cluster workers step by step, or whole by a developer's local claim, which an admin may steal ([api.md](../api.md#local-claims)) |
| `in_review` | A change exists and is under review |
| `blocked` | Cannot proceed until something outside changes |
| `failed` | Attempts exhausted or a non-retryable failure |
| `completed` | Done |
| `wont_fix` | Declined |

Any move not in the diagram is refused with `ErrIllegalTransition`. The error is a `*TransitionError` that names
the current state and the states the item may move to, which the API returns with its 409.

`Detail` returns an item with the moves `Transition` would accept now: the diagram's, less those the dependency and
completion rules below refuse. Both use the same check, so `GET /api/v1/work/{id}` (`allowed_transitions`) and the
buttons the web UI offers never drift from the rules. A person moves an item back to `ready` to release it from
whoever holds it (the claim is dropped) or to re-queue work that stopped.

## Creating and refreshing items

`Upsert` creates an item in `design` or `ready` (default `ready`). When an item with the same
`(source, external_id)` exists, it refreshes the title, body and URL while the item is in `design` or `ready`,
and leaves it alone once work has started, saying why. It never changes an existing item's state. Concurrent
upserts of the same identity create one item.

## Dependencies

An item with an unfinished dependency stays `ready`; it is not moved to `blocked`. Starting it (`ready` to
`in_progress`) is refused with `ErrUnfinishedDependencies`, and the claim query (#6) skips it. A dependency is
finished when it is `completed` or `wont_fix`. Keeping the item `ready` means nothing has to move it back when the
dependency finishes; `blocked` stays reserved for reasons outside the factory.

There is no cycle check: two items blocked by each other are never started.

## Outputs and completion

The output of the factory is code landed in repositories, so outputs drive the end of an item's life:

1. While an item is `in_progress`, whoever works it records outputs as it pushes (`RecordOutput`). Recording an
   output does not change state, because the worker may still be producing more, possibly in other repositories.
2. When the worker has nothing more to produce, it says so (`FinishOutputs`), which sets `outputs_done`. If any
   output is still `open`, the item moves to `in_review`. If none is open and at least one is `merged`, it moves to
   `completed`. If it has no open or merged output, the call fails with `ErrNoOutputs`.
3. Later updates to an output's status (a pull request merging, recorded by the launcher's poll, the `merge` step or
   the API) re-apply the rule: once no output is open and at least one is merged, the item moves to `completed`.
   The poll records a pull request closed without merging as `closed` and moves an item being worked to `blocked`
   instead (`ObservePull`, [workers.md](workers.md#polling-the-code-host)).
4. A `failed` or `blocked` item is still polled while it has an open pull request, because a person may fix and merge
   what the factory gave up on. When a merge leaves every output of such an item merged (none open, none `closed`),
   the item moves to `completed` with the reason `pull request <url> was merged`. A `closed` output keeps it where it
   is, so a person decides; they can also move it to `completed` themselves once an output has landed.

An item is never `completed` with an output still open: a direct transition to `completed` is refused with
`ErrOutputsPending` unless at least one output is merged and none is open. A commit is `merged` from the start.
A `closed` pull request (abandoned or superseded) does not hold the item back once another output has landed.

Moving back to `design`, `ready` or `in_progress` (a reopen, a retry, changes requested) clears `outputs_done`,
because the work may produce more.

## The step graph

While an item is `in_progress` or `in_review`, its current step graph drives it, and the graph's progress moves the
item through the rules above: see [graph.md](graph.md#the-items-state). Every move to any other state cancels the
unfinished steps of the item's graph, so a graph only runs while its item is being worked. Taking the item from
`ready` again plans a new graph version.
