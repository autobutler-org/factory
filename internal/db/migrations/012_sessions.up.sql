-- Sign-in for people (#15). A sign_ins row is one OIDC authorization request in flight, keyed by the SHA-256 of
-- its state; the callback deletes it, so a state works once, and only for ten minutes. A sessions row is a
-- signed-in person, keyed by the SHA-256 of the cookie's session ID, with the scopes their role had at sign-in.
CREATE TABLE sign_ins (
    state_hash bytea       PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    nonce      text        NOT NULL CHECK (nonce <> ''),
    verifier   text        NOT NULL CHECK (verifier <> ''),
    return_to  text        NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE INDEX sign_ins_expires ON sign_ins (expires_at);

CREATE TABLE sessions (
    id_hash    bytea       PRIMARY KEY CHECK (octet_length(id_hash) = 32),
    subject    text        NOT NULL CHECK (subject <> ''),
    name       text        NOT NULL CHECK (name <> ''),
    scopes     text[]      NOT NULL CHECK (cardinality(scopes) > 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);

CREATE INDEX sessions_expires ON sessions (expires_at);
