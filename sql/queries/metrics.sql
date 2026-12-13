-- The queries behind internal/telemetry's metrics. None of them writes.

-- name: LastEventID :one
SELECT coalesce(max(id), 0)::bigint AS id FROM work_events;

-- name: CountItemsBySourceAndState :many
-- Work that exists only in the factory has no source; it counts as 'factory'.
SELECT state, coalesce(source, 'factory')::text AS source, count(*) AS items
FROM work_items
GROUP BY 1, 2;

-- name: CountWorkersByKindAndState :many
SELECT kind, state, count(*) AS workers FROM workers GROUP BY kind, state;

-- name: CountPreviewsByState :many
SELECT state, count(*) AS previews
FROM work_previews
WHERE state IN ('starting', 'ready')
GROUP BY state;

-- name: EventsForMetrics :many
-- Events after a cursor that are at least settle_seconds old, oldest first,
-- each with what its metrics need from earlier events of the same item:
--   in_state_seconds: for a state change, how long the item was in from_state.
--   prev_stage, stage_seconds: for an event that follows a stage report on the
--     same claim (a step's, or the item's own), that stage and how long it ran;
--     for preview_ready, seconds since its matching preview_started event.
--   prev_status: for output_recorded, the status the same output had last.
--   reason: for preview_stopped and preview_failed, the recorded reason.
SELECT e.id, e.type, e.actor_kind,
       coalesce(e.from_state, '')::text AS from_state,
       coalesce(e.to_state, '')::text AS to_state,
       coalesce(i.source, 'factory')::text AS source,
       coalesce(e.payload ->> 'outcome', '')::text AS outcome,
       coalesce(e.payload ->> 'kind', '')::text AS kind,
       coalesce(e.payload ->> 'status', '')::text AS status,
       coalesce(e.payload ->> 'reason', '')::text AS reason,
       coalesce(extract(epoch FROM e.at - entered.at), 0)::float8 AS in_state_seconds,
       coalesce(prev.payload ->> 'stage', '')::text AS prev_stage,
       coalesce(extract(epoch FROM e.at - prev.at), 0)::float8 AS stage_seconds,
       coalesce(prev.payload ->> 'status', '')::text AS prev_status
FROM work_events e
JOIN work_items i ON i.id = e.work_item_id
LEFT JOIN LATERAL (
    SELECT p.at FROM work_events p
    WHERE e.from_state IS NOT NULL AND p.work_item_id = e.work_item_id AND p.id < e.id AND p.to_state IS NOT NULL
    ORDER BY p.id DESC LIMIT 1
) entered ON true
LEFT JOIN LATERAL (
    SELECT p.at, p.payload FROM work_events p
    WHERE p.work_item_id = e.work_item_id AND p.id < e.id AND CASE
        WHEN e.type = 'output_recorded' THEN
            p.type = 'output_recorded' AND p.payload ->> 'output_id' = e.payload ->> 'output_id'
        WHEN e.type = 'preview_ready' THEN
            p.type = 'preview_started' AND p.payload ->> 'preview_id' = e.payload ->> 'preview_id'
        WHEN e.type IN ('step_stage_reported', 'step_result_reported', 'step_released', 'step_lease_expired', 'step_stuck') THEN
            p.type IN ('step_claimed', 'step_stage_reported') AND p.payload ->> 'step_id' = e.payload ->> 'step_id'
        WHEN e.type IN ('stage_reported', 'result_reported', 'released', 'lease_expired', 'stuck') THEN
            p.type IN ('claimed', 'stage_reported')
        ELSE false
    END
    ORDER BY p.id DESC LIMIT 1
) prev ON true
WHERE e.id > @after_id AND e.at < now() - make_interval(secs => @settle_seconds::float8)
ORDER BY e.id
LIMIT @max_rows;

-- name: OldestItemAgeByState :many
-- How long the item longest in each state has been in it.
SELECT state, extract(epoch FROM now() - min(state_changed_at))::float8 AS seconds
FROM work_items
GROUP BY state;
