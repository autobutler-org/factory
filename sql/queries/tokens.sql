-- name: CreateAPIToken :one
INSERT INTO api_tokens (name, scopes, sources, repos, token_hash, created_by, expires_at)
VALUES (@name, @scopes, @sources::text[], @repos::text[], @token_hash, @created_by, @expires_at)
RETURNING *;

-- name: APITokenByHash :one
SELECT * FROM api_tokens WHERE token_hash = @token_hash;

-- name: ListAPITokens :many
SELECT * FROM api_tokens ORDER BY name;

-- name: RevokeAPIToken :one
-- Revoking twice keeps the first time.
UPDATE api_tokens SET revoked_at = coalesce(revoked_at, now()) WHERE name = @name RETURNING *;
