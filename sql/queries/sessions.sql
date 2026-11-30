-- name: StartSignIn :exec
INSERT INTO sign_ins (state_hash, nonce, verifier, return_to, expires_at)
VALUES (@state_hash, @nonce, @verifier, @return_to, now() + make_interval(secs => @ttl_seconds::float8));

-- name: TakeSignIn :one
-- A state works once: taking it deletes it, expired or not.
DELETE FROM sign_ins WHERE state_hash = @state_hash RETURNING *, expires_at > now() AS live;

-- name: DeleteExpiredSignIns :exec
DELETE FROM sign_ins WHERE expires_at <= now();

-- name: CreateSession :one
INSERT INTO sessions (id_hash, subject, name, scopes, expires_at)
VALUES (@id_hash, @subject, @name, @scopes, now() + make_interval(secs => @ttl_seconds::float8))
RETURNING *;

-- name: SessionByHash :one
SELECT * FROM sessions WHERE id_hash = @id_hash;

-- name: DeleteSession :exec
DELETE FROM sessions WHERE id_hash = @id_hash;

-- name: DeleteExpiredSessions :exec
DELETE FROM sessions WHERE expires_at <= now();
