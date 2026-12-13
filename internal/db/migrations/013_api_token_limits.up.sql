-- Optional per-token source and repository restrictions (#15). Empty arrays mean unrestricted, so existing tokens
-- keep working unchanged across a rolling upgrade.
ALTER TABLE api_tokens
    ADD COLUMN sources text[] NOT NULL DEFAULT '{}',
    ADD COLUMN repos   text[] NOT NULL DEFAULT '{}';
