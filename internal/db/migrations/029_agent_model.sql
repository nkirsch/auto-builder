-- the model a run's agent uses (claude --model); admins pick it on /admin
ALTER TABLE settings ADD COLUMN agent_model TEXT NOT NULL DEFAULT 'claude-sonnet-5-5';
