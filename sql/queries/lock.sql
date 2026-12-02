-- name: TryAdvisoryLock :one
-- A session-level advisory lock: held until unlocked or the connection ends,
-- so a replica that dies mid-pass releases it. Advisory locks are shared by
-- the whole database, so the key is hashed with the schema: factories, or
-- tests, in other schemas of one database never hold each other's locks.
SELECT pg_try_advisory_lock(hashtextextended(current_schema() || '/' || @key::bigint, 0))::boolean AS locked;

-- name: AdvisoryUnlock :exec
SELECT pg_advisory_unlock(hashtextextended(current_schema() || '/' || @key::bigint, 0));

-- name: LockRepoDelivery :exec
-- Serializes the transactions that record a repository's deployments and change failures, so attributing outputs
-- and resolving failures see each other's rows. Released at commit.
SELECT pg_advisory_xact_lock(hashtext('delivery:' || @repo::text));
