-- name: ReceiveInbound :one
-- Stores a delivery, or takes back one whose last attempt failed with an error. No row comes back when the delivery
-- was already processed or is being processed now: it is a replay.
INSERT INTO inbound_events (source, delivery_id, headers, payload, actor)
VALUES (@source, @delivery_id, @headers, @payload, @actor)
ON CONFLICT (source, delivery_id) DO UPDATE
SET received_at = now(), headers = EXCLUDED.headers, payload = EXCLUDED.payload, actor = EXCLUDED.actor,
    processed_at = NULL, result = NULL, error = ''
WHERE inbound_events.result = 'error'
RETURNING *;

-- name: FinishInbound :one
UPDATE inbound_events
SET processed_at = now(), result = @result::text, error = @error
WHERE source = @source AND delivery_id = @delivery_id
RETURNING *;

-- name: GetPullRequestItem :one
-- The item that recorded a pull request.
SELECT i.* FROM work_items i
JOIN work_outputs o ON o.work_item_id = i.id
WHERE o.kind = 'pull_request' AND o.repo = @repo AND o.url = @url;

-- name: TakeInbound :one
-- Takes a stored delivery back to apply it again, whatever became of it: a replay after a fix.
UPDATE inbound_events
SET processed_at = NULL, result = NULL, error = ''
WHERE source = @source AND delivery_id = @delivery_id
RETURNING *;
