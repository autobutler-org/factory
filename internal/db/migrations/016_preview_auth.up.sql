-- Per-preview authentication codes and host-scoped preview sessions (#29).
-- An auth code is minted on the main factory origin (GET /auth/preview) after
-- verifying the caller's session and repository access, then exchanged once on
-- the preview host's callback for a host-scoped __Host-factory_preview session.
CREATE TABLE preview_auth_codes (
    code_hash    bytea       PRIMARY KEY CHECK (octet_length(code_hash) = 32),
    pod_name     text        NOT NULL CHECK (pod_name <> ''),
    work_item_id uuid        NOT NULL REFERENCES work_items(id) ON DELETE CASCADE,
    subject      text        NOT NULL CHECK (subject <> ''),
    name         text        NOT NULL CHECK (name <> ''),
    scopes       text[]      NOT NULL CHECK (cardinality(scopes) > 0),
    return_to    text        NOT NULL,
    expires_at   timestamptz NOT NULL
);

CREATE INDEX preview_auth_codes_expires_idx ON preview_auth_codes (expires_at);

CREATE TABLE preview_sessions (
    session_hash bytea       PRIMARY KEY CHECK (octet_length(session_hash) = 32),
    pod_name     text        NOT NULL CHECK (pod_name <> ''),
    work_item_id uuid        NOT NULL REFERENCES work_items(id) ON DELETE CASCADE,
    subject      text        NOT NULL CHECK (subject <> ''),
    name         text        NOT NULL CHECK (name <> ''),
    scopes       text[]      NOT NULL CHECK (cardinality(scopes) > 0),
    expires_at   timestamptz NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX preview_sessions_pod_idx ON preview_sessions (pod_name);
CREATE INDEX preview_sessions_expires_idx ON preview_sessions (expires_at);
