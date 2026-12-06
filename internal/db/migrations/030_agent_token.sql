-- SHA-256 of the token the run's agent holds: good for /mcp and attachments,
-- not the runner API (claim, token, stage, finish), which takes token_hash's.
ALTER TABLE runs ADD COLUMN agent_token_hash BYTEA;
CREATE UNIQUE INDEX runs_agent_token_hash ON runs (agent_token_hash) WHERE agent_token_hash IS NOT NULL;
