-- Live previews of in-review work (#29). Records each preview server started by
-- a worker pod, its verified pod name/IP and port, its URL, and its lifecycle
-- state, and keeps pod_name on worker_credentials so the server can map a
-- worker's preview report to its verified Kubernetes pod.
ALTER TABLE worker_credentials
    ADD COLUMN pod_name text NOT NULL DEFAULT '';

CREATE TABLE work_previews (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    work_item_id    uuid NOT NULL REFERENCES work_items(id) ON DELETE CASCADE,
    step_id         uuid NOT NULL REFERENCES work_steps(id) ON DELETE CASCADE,
    repo            text NOT NULL,
    branch          text NOT NULL DEFAULT '',
    commit_sha      text NOT NULL DEFAULT '',
    pod_name        text NOT NULL UNIQUE,
    pod_ip          text NOT NULL DEFAULT '',
    port            int NOT NULL,
    url             text NOT NULL DEFAULT '',
    state           text NOT NULL CHECK (state IN ('starting', 'ready', 'stopped', 'failed')),
    stop_reason     text NOT NULL DEFAULT '',
    pr_comment_id   bigint NOT NULL DEFAULT 0,
    created_at      timestamptz NOT NULL DEFAULT now(),
    ready_at        timestamptz,
    expires_at      timestamptz NOT NULL,
    stopped_at      timestamptz,
    first_opened_by text NOT NULL DEFAULT '',
    first_opened_at timestamptz
);

CREATE INDEX work_previews_item_idx ON work_previews (work_item_id, created_at DESC);
CREATE INDEX work_previews_active_idx ON work_previews (state, expires_at) WHERE state IN ('starting', 'ready');
