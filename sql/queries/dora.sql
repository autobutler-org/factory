-- name: UpsertDeployment :one
-- A deployment reported again (a later status of the same one) takes the new status and times.
INSERT INTO deployments (repo, environment, sha, status, started_at, finished_at, source, external_id, external_url)
VALUES (@repo, @environment, @sha, @status, sqlc.narg(started_at), @finished_at, @source, @external_id, @external_url)
ON CONFLICT (source, external_id)
DO UPDATE SET status = EXCLUDED.status, finished_at = EXCLUDED.finished_at,
              started_at = coalesce(EXCLUDED.started_at, deployments.started_at),
              sha = coalesce(nullif(EXCLUDED.sha, ''), deployments.sha),
              external_url = coalesce(nullif(EXCLUDED.external_url, ''), deployments.external_url)
WHERE (deployments.status, deployments.finished_at) IS DISTINCT FROM (EXCLUDED.status, EXCLUDED.finished_at)
RETURNING *;

-- name: GetDeploymentBySource :one
SELECT * FROM deployments WHERE source = @source AND external_id = @external_id;

-- name: GetDeployment :one
SELECT * FROM deployments WHERE id = @id;

-- name: AttributeOutputs :exec
-- Gives a successful deployment every merged output of its repository that merged at or before it finished and has
-- no earlier deployment, taking an output from a later one when this one was recorded late.
--
-- ponytail: scans the repository's merged outputs on every deployment; bound it by the previous deployment's time
-- if a repository's history makes that slow.
INSERT INTO output_deployments (output_id, deployment_id)
SELECT o.id, @deployment_id::bigint FROM work_outputs o
WHERE o.repo = @repo AND o.merged_at IS NOT NULL AND o.merged_at <= @finished_at::timestamptz
ON CONFLICT (output_id) DO UPDATE SET deployment_id = EXCLUDED.deployment_id
WHERE (SELECT d.finished_at FROM deployments d WHERE d.id = output_deployments.deployment_id) > @finished_at::timestamptz;

-- name: OutputDeployment :one
-- The successful production deployment that shipped an output.
SELECT d.* FROM output_deployments od JOIN deployments d ON d.id = od.deployment_id WHERE od.output_id = @output_id;

-- name: LatestDeploymentBefore :one
-- The successful production deployment of a repository that was live at a time: the last one finished by then.
SELECT * FROM deployments
WHERE repo = @repo AND status = 'success' AND finished_at <= @at
ORDER BY finished_at DESC, id DESC LIMIT 1;

-- name: InsertChangeFailure :one
-- Recording the same (source, external_id) again inserts nothing.
INSERT INTO change_failures (repo, deployment_id, detected_at, fix_work_item_id, source, external_id, note)
VALUES (@repo, sqlc.narg(deployment_id), @detected_at, sqlc.narg(fix_work_item_id), @source, @external_id, @note)
ON CONFLICT (source, external_id) DO NOTHING
RETURNING *;

-- name: GetChangeFailureBySource :one
SELECT * FROM change_failures WHERE source = @source AND external_id = @external_id;

-- name: GetChangeFailure :one
SELECT * FROM change_failures WHERE id = @id;

-- name: ResolveFailures :exec
-- Resolves the repository's failures that a successful deployment recovers: detected by the time it finished, not
-- blamed on it, and with a fix item only when it ships that item's output. A failure already resolved by a later
-- deployment moves to this one when it was recorded late.
UPDATE change_failures f SET resolved_at = @finished_at::timestamptz, resolved_by_deployment_id = @deployment_id::bigint
WHERE f.repo = @repo AND f.detected_at <= @finished_at::timestamptz
  AND (f.resolved_at IS NULL OR f.resolved_at > @finished_at::timestamptz)
  AND f.deployment_id IS DISTINCT FROM @deployment_id::bigint
  AND (f.fix_work_item_id IS NULL OR EXISTS (
      SELECT 1 FROM output_deployments od JOIN work_outputs o ON o.id = od.output_id
      WHERE od.deployment_id = @deployment_id::bigint AND o.work_item_id = f.fix_work_item_id));

-- name: ResolveFailure :one
-- Resolves one failure by the first successful deployment that recovers it, as ResolveFailures would, for a failure
-- recorded after that deployment.
UPDATE change_failures f SET resolved_at = d.finished_at, resolved_by_deployment_id = d.id
FROM (
    SELECT d.id, d.finished_at FROM deployments d, change_failures c
    WHERE c.id = @id AND d.repo = c.repo AND d.status = 'success' AND d.finished_at >= c.detected_at
      AND d.id IS DISTINCT FROM c.deployment_id
      AND (c.fix_work_item_id IS NULL OR EXISTS (
          SELECT 1 FROM output_deployments od JOIN work_outputs o ON o.id = od.output_id
          WHERE od.deployment_id = d.id AND o.work_item_id = c.fix_work_item_id))
    ORDER BY d.finished_at, d.id LIMIT 1
) d
WHERE f.id = @id
RETURNING f.*;

-- name: GetOutput :one
SELECT * FROM work_outputs WHERE id = @id;

-- name: DoraItems :many
-- The items that name a repository.
SELECT i.id, coalesce(i.source, '')::text AS source, (i.fixes_output_id IS NOT NULL)::boolean AS fix, i.created_at
FROM work_items i
WHERE @repo::text = ANY (i.repos)
ORDER BY i.created_at, i.id;

-- name: DoraItemEvents :many
-- The events of those items that enter ready or leave it for in_progress, oldest first, with the kind of the worker
-- a claimed event names.
SELECT e.work_item_id, e.at, e.type, e.to_state, w.kind AS worker_kind
FROM work_events e
JOIN work_items i ON i.id = e.work_item_id
LEFT JOIN workers w ON w.id::text = e.payload ->> 'worker_id'
WHERE @repo::text = ANY (i.repos)
  AND (e.to_state = 'ready' OR (e.from_state = 'ready' AND e.to_state = 'in_progress'))
ORDER BY e.id;

-- name: DoraOutputs :many
-- A repository's outputs with the deployment that shipped each.
SELECT o.id, o.work_item_id, o.first_commit_at, o.created_at, o.merged_at,
       od.deployment_id, d.finished_at AS deployed_at
FROM work_outputs o
LEFT JOIN output_deployments od ON od.output_id = o.id
LEFT JOIN deployments d ON d.id = od.deployment_id
WHERE o.repo = @repo
ORDER BY o.id;

-- name: DoraDeployments :many
SELECT id, status, finished_at FROM deployments WHERE repo = @repo ORDER BY finished_at, id;

-- name: DoraFailures :many
SELECT id, deployment_id, detected_at, resolved_at FROM change_failures WHERE repo = @repo ORDER BY detected_at, id;

-- name: GetPullOutput :one
SELECT * FROM work_outputs WHERE repo = @repo AND kind = 'pull_request' AND url = @url;

-- name: FirstDeploymentAfter :one
-- The first successful production deployment of a repository that finished at or after a time.
SELECT * FROM deployments
WHERE repo = @repo AND status = 'success' AND finished_at >= @at
ORDER BY finished_at, id LIMIT 1;
