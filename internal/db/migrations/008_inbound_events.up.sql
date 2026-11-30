-- Webhook deliveries the input adapters received (#7): one row per (source, delivery_id), so a delivery that comes
-- again is caught across restarts and replicas, and an operator can see what a webhook did. A delivery whose
-- signature fails is not stored. result is null while the delivery is being applied; error says why a delivery was
-- ignored, rejected or failed.
CREATE TABLE inbound_events (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source       text        NOT NULL CHECK (source <> ''),
    delivery_id  text        NOT NULL CHECK (delivery_id <> ''),
    received_at  timestamptz NOT NULL DEFAULT now(),
    headers      jsonb       NOT NULL DEFAULT '{}',
    payload      bytea       NOT NULL,
    processed_at timestamptz,
    result       text        CHECK (result IN ('applied', 'ignored', 'rejected', 'error')),
    error        text        NOT NULL DEFAULT '',
    UNIQUE (source, delivery_id),
    CHECK ((processed_at IS NULL) = (result IS NULL))
);

CREATE INDEX inbound_events_received ON inbound_events (received_at);
