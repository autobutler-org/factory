-- Per-sandbox model API proxy tokens (#81). A cluster worker receives a
-- random token alongside its worker credential at registration; the server
-- keeps only its SHA-256 here and accepts it only while the worker holds a
-- live lease on an agent session step (implement, review, fix).
ALTER TABLE worker_credentials
    ADD COLUMN model_proxy_hash bytea UNIQUE,
    ADD COLUMN pod_ip text NOT NULL DEFAULT '';
