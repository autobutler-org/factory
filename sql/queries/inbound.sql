-- name: ReceiveInbound :one
-- Stores a delivery, or takes back one whose last attempt failed with an error. No row comes back when the delivery
-- was already processed or is being processed now: it is a replay.
INSERT INTO inbound_events (source, delivery_id, headers, payload)
VALUES (@source, @delivery_id, @headers, @payload)
ON CONFLICT (source, delivery_id) DO UPDATE
SET received_at = now(), headers = EXCLUDED.headers, payload = EXCLUDED.payload,
    processed_at = NULL, result = NULL, error = ''
WHERE inbound_events.result = 'error'
RETURNING *;

-- name: FinishInbound :one
UPDATE inbound_events
SET processed_at = now(), result = @result::text, error = @error
WHERE source = @source AND delivery_id = @delivery_id
RETURNING *;
