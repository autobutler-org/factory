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

-- name: GetPreviewByID :one
SELECT * FROM work_previews WHERE id = @id;

-- name: ListPreviewsByWorkItem :many
SELECT * FROM work_previews WHERE work_item_id = @work_item_id ORDER BY created_at DESC, id;

-- name: ListActivePreviews :many
SELECT * FROM work_previews WHERE state IN ('starting', 'ready') ORDER BY created_at DESC, id;

-- name: ListExpiredPreviews :many
SELECT * FROM work_previews
WHERE state IN ('starting', 'ready') AND expires_at <= @now
ORDER BY expires_at
LIMIT @max_rows;

-- name: ListActivePreviewsForItemRepo :many
SELECT * FROM work_previews
WHERE work_item_id = @work_item_id AND lower(repo) = lower(@repo) AND state IN ('starting', 'ready')
ORDER BY created_at DESC, id;

-- name: PreviewSandboxEnded :one
SELECT (
    coalesce(bool_or(state IN ('stopped', 'failed')), false)
    AND NOT coalesce(bool_or(state IN ('starting', 'ready')), false)
)::boolean
FROM work_previews
WHERE work_item_id = @work_item_id
  AND (pod_name = @sandbox_name::text OR left(pod_name, length(@sandbox_name::text) + 1) = @sandbox_name::text || '-');

-- name: ListPreviewsForCommentSync :many
WITH latest_previews AS (
    SELECT DISTINCT ON (work_item_id, lower(repo))
        id, work_item_id, repo, branch, commit_sha, port, url, state, stop_reason,
        pr_comment_id, expires_at, stopped_at
    FROM work_previews
    ORDER BY work_item_id, lower(repo), created_at DESC, id DESC
),
latest_pulls AS (
    SELECT DISTINCT ON (work_item_id, lower(repo))
        work_item_id, repo, url, status
    FROM work_outputs
    WHERE kind = 'pull_request'
    ORDER BY work_item_id, lower(repo), id DESC
),
prior_comments AS (
    SELECT work_item_id, lower(repo) AS repo_lower, max(pr_comment_id)::bigint AS max_comment_id
    FROM work_previews
    WHERE pr_comment_id > 0
    GROUP BY work_item_id, lower(repo)
)
SELECT p.id, p.work_item_id, p.repo, p.branch, p.commit_sha, p.port, p.url,
       p.state, p.stop_reason, p.expires_at,
       p.pr_comment_id AS own_comment_id,
       coalesce(nullif(p.pr_comment_id, 0), pc.max_comment_id, 0)::bigint AS effective_comment_id,
       o.url AS pr_url, o.status AS pr_status
FROM latest_previews p
JOIN latest_pulls o ON o.work_item_id = p.work_item_id AND lower(o.repo) = lower(p.repo)
LEFT JOIN prior_comments pc ON pc.work_item_id = p.work_item_id AND pc.repo_lower = lower(p.repo)
WHERE o.status = 'open'
   OR (coalesce(nullif(p.pr_comment_id, 0), pc.max_comment_id, 0) > 0
       AND p.stopped_at IS NOT NULL
       AND p.stopped_at >= now() - interval '1 hour')
ORDER BY p.work_item_id, p.repo;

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

-- name: LatestActivePreviewForItemRepo :one
SELECT * FROM work_previews
WHERE work_item_id = @work_item_id AND lower(repo) = lower(@repo) AND state IN ('starting', 'ready')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: CreatePreviewAuthCode :exec
INSERT INTO preview_auth_codes (code_hash, pod_name, work_item_id, subject, name, scopes, return_to, expires_at)
VALUES (@code_hash, @pod_name, @work_item_id, @subject, @name, @scopes, @return_to, now() + make_interval(secs => @ttl_seconds::float8));

-- name: TakePreviewAuthCode :one
-- A code works once: taking it deletes it, expired or not.
DELETE FROM preview_auth_codes WHERE code_hash = @code_hash RETURNING *, expires_at > now() AS live;

-- name: DeleteExpiredPreviewAuthCodes :exec
DELETE FROM preview_auth_codes WHERE expires_at <= now();

-- name: CreatePreviewSession :one
INSERT INTO preview_sessions (session_hash, pod_name, work_item_id, subject, name, scopes, expires_at)
VALUES (@session_hash, @pod_name, @work_item_id, @subject, @name, @scopes, now() + make_interval(secs => @ttl_seconds::float8))
RETURNING *;

-- name: GetPreviewSession :one
SELECT * FROM preview_sessions WHERE session_hash = @session_hash;

-- name: DeleteExpiredPreviewSessions :exec
DELETE FROM preview_sessions WHERE expires_at <= now();

-- name: DeletePreviewSessionsByPod :exec
DELETE FROM preview_sessions WHERE pod_name = @pod_name;
