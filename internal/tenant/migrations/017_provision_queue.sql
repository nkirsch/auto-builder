-- Work for the provision job: the hub queues it here and starts the job, which
-- takes no input from whoever started it.
CREATE TABLE provision_requests (
    id           BIGSERIAL PRIMARY KEY,
    tenant       TEXT NOT NULL DEFAULT '',
    action       TEXT NOT NULL CHECK (action IN ('create', 'sync', 'delete', 'upstream')),
    requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    claimed_at   TIMESTAMPTZ
);

-- repo_created: the provisioner made this app's repo (or took it empty), so it
-- may write to it; it never adopts a repo that already had code.
ALTER TABLE tenants ADD COLUMN repo_created BOOLEAN NOT NULL DEFAULT false;
UPDATE tenants SET repo_created = true WHERE NOT existing AND status <> 'pending';

-- agent: the token the agent holds, good for /mcp and attachments only; the
-- runner's own also reaches the runner API.
ALTER TABLE run_tokens ADD COLUMN agent BOOLEAN NOT NULL DEFAULT false;
