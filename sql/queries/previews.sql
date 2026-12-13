-- name: UpsertPreview :one
INSERT INTO work_previews (
    work_item_id, step_id, repo, branch, commit_sha, pod_name, pod_ip, port, url, state, ready_at, expires_at
)
VALUES (
    @work_item_id, @step_id, @repo, @branch, @commit_sha, @pod_name, @pod_ip, @port, @url, @state,
    CASE WHEN @state::text = 'ready' THEN now() ELSE NULL END,
    @expires_at
)
ON CONFLICT (pod_name) DO UPDATE
SET branch = CASE WHEN EXCLUDED.branch <> '' THEN EXCLUDED.branch ELSE work_previews.branch END,
    commit_sha = CASE WHEN EXCLUDED.commit_sha <> '' THEN EXCLUDED.commit_sha ELSE work_previews.commit_sha END,
    pod_ip = CASE WHEN EXCLUDED.pod_ip <> '' THEN EXCLUDED.pod_ip ELSE work_previews.pod_ip END,
    port = EXCLUDED.port,
    url = CASE WHEN EXCLUDED.url <> '' THEN EXCLUDED.url ELSE work_previews.url END,
    state = EXCLUDED.state,
    ready_at = CASE WHEN EXCLUDED.state = 'ready' AND work_previews.ready_at IS NULL THEN now() ELSE work_previews.ready_at END,
    expires_at = EXCLUDED.expires_at,
    stop_reason = '',
    stopped_at = NULL
RETURNING *;

-- name: GetPreviewByPod :one
SELECT * FROM work_previews WHERE pod_name = @pod_name;

-- name: ListPreviewsByWorkItem :many
SELECT * FROM work_previews WHERE work_item_id = @work_item_id ORDER BY created_at DESC, id;

-- name: ListActivePreviews :many
SELECT * FROM work_previews WHERE state IN ('starting', 'ready') ORDER BY created_at DESC, id;

-- name: ListExpiredPreviews :many
SELECT * FROM work_previews
WHERE state IN ('starting', 'ready') AND expires_at <= now()
ORDER BY expires_at
LIMIT @max_rows;

-- name: StopPreview :one
UPDATE work_previews
SET state = 'stopped', stop_reason = @stop_reason, stopped_at = now()
WHERE id = @id AND state IN ('starting', 'ready')
RETURNING *;

-- name: StopActivePreviewsForItemRepo :many
UPDATE work_previews
SET state = 'stopped', stop_reason = @stop_reason, stopped_at = now()
WHERE work_item_id = @work_item_id AND lower(repo) = lower(@repo) AND state IN ('starting', 'ready')
RETURNING *;

-- name: StopActivePreviewsForItem :many
UPDATE work_previews
SET state = 'stopped', stop_reason = @stop_reason, stopped_at = now()
WHERE work_item_id = @work_item_id AND state IN ('starting', 'ready')
RETURNING *;

-- name: FailPreviewByStep :many
UPDATE work_previews
SET state = 'failed', stop_reason = @stop_reason, stopped_at = now()
WHERE step_id = @step_id AND state IN ('starting', 'ready')
RETURNING *;

-- name: StopPreviewByStep :many
UPDATE work_previews
SET state = 'stopped', stop_reason = @stop_reason, stopped_at = now()
WHERE step_id = @step_id AND state IN ('starting', 'ready')
RETURNING *;

-- name: SetPreviewCommentID :exec
UPDATE work_previews SET pr_comment_id = @pr_comment_id WHERE id = @id;

-- name: RecordPreviewFirstOpen :execrows
UPDATE work_previews
SET first_opened_by = @actor, first_opened_at = now()
WHERE id = @id AND first_opened_at IS NULL;
