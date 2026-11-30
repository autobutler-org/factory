-- Delivery metrics (#23): production deployments, which outputs each one shipped, and the change failures recorded
-- against them. docs/dora.md has the definitions and the attribution rule.

-- A production deployment of a repository, from a webhook (GitHub deployment_status or release) or the API. Only
-- deployments to an environment the repository counts as production are stored.
CREATE TABLE deployments (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    repo         text        NOT NULL CHECK (repo <> ''),
    environment  text        NOT NULL CHECK (environment <> ''),
    sha          text        NOT NULL DEFAULT '',
    status       text        NOT NULL CHECK (status IN ('success', 'failure')),
    started_at   timestamptz,
    finished_at  timestamptz NOT NULL,
    source       text        NOT NULL CHECK (source <> ''),
    external_id  text        NOT NULL CHECK (external_id <> ''),
    external_url text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (source, external_id),
    CHECK (started_at IS NULL OR started_at <= finished_at)
);

CREATE INDEX deployments_repo ON deployments (repo, finished_at);

-- Which outputs a deployment shipped: each output goes to the first successful production deployment of its
-- repository that finished at or after it merged. A time-order rule, not a commit-ancestry check.
CREATE TABLE output_deployments (
    output_id     bigint PRIMARY KEY REFERENCES work_outputs (id),
    deployment_id bigint NOT NULL REFERENCES deployments (id)
);

CREATE INDEX output_deployments_deployment ON output_deployments (deployment_id);

-- A change that failed in production. deployment_id is the deployment blamed (null when none is known); it is
-- resolved by the next successful production deployment that ships the fix item's output or, with no fix item, the
-- next one after it was detected. (source, external_id) makes recording one idempotent.
CREATE TABLE change_failures (
    id                        bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    repo                      text        NOT NULL CHECK (repo <> ''),
    deployment_id             bigint      REFERENCES deployments (id),
    detected_at               timestamptz NOT NULL,
    resolved_at               timestamptz,
    resolved_by_deployment_id bigint      REFERENCES deployments (id),
    fix_work_item_id          uuid        REFERENCES work_items (id),
    source                    text        NOT NULL CHECK (source <> ''),
    external_id               text        NOT NULL CHECK (external_id <> ''),
    note                      text        NOT NULL DEFAULT '',
    created_at                timestamptz NOT NULL DEFAULT now(),
    UNIQUE (source, external_id),
    CHECK ((resolved_at IS NULL) = (resolved_by_deployment_id IS NULL))
);

CREATE INDEX change_failures_repo ON change_failures (repo, detected_at);

-- When an output's first commit was made (by default, when it was recorded) and when it merged.
ALTER TABLE work_outputs ADD COLUMN first_commit_at timestamptz, ADD COLUMN merged_at timestamptz;
UPDATE work_outputs SET first_commit_at = created_at, merged_at = CASE WHEN status = 'merged' THEN updated_at END;
ALTER TABLE work_outputs
    ALTER COLUMN first_commit_at SET NOT NULL,
    ALTER COLUMN first_commit_at SET DEFAULT now(),
    ADD CONSTRAINT work_outputs_merged_at CHECK ((status = 'merged') = (merged_at IS NOT NULL));

-- What kind of work an item is, and for a fix, the output it repairs.
ALTER TABLE work_items
    ADD COLUMN kind            text   NOT NULL DEFAULT 'feature' CHECK (kind IN ('feature', 'fix', 'chore')),
    ADD COLUMN fixes_output_id bigint REFERENCES work_outputs (id),
    ADD CONSTRAINT work_items_fixes_only_fix CHECK (fixes_output_id IS NULL OR kind = 'fix');
