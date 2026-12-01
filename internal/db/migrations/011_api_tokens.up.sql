-- API tokens for people and scripts (#15). An admin creates one with a set of scopes (internal/auth); the token
-- itself is shown once and kept here only as its SHA-256. Revoking keeps the row, so a name is never reused and
-- the events a token recorded still name it.
CREATE TABLE api_tokens (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    name       text        NOT NULL UNIQUE CHECK (name ~ '^[a-z0-9][a-z0-9._-]{0,62}$'),
    scopes     text[]      NOT NULL CHECK (cardinality(scopes) > 0),
    token_hash bytea       NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    created_by text        NOT NULL CHECK (created_by <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz,
    revoked_at timestamptz
);
