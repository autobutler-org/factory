-- name: GraphTraceparent :one
-- The W3C traceparent of the attempt that planned a graph, which its
-- planned event carries; empty when tracing was off.
SELECT coalesce(payload ->> 'traceparent', '')::text AS traceparent
FROM work_events
WHERE work_item_id = @work_item_id AND type = 'planned' AND payload ->> 'graph_id' = @graph_id::text
ORDER BY id DESC
LIMIT 1;
