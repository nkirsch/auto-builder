-- Sonnet and Opus 5.5 boards move to 5.6; new boards start on Sonnet 5.6
ALTER TABLE settings ALTER COLUMN agent_model SET DEFAULT 'claude-sonnet-5-6';
UPDATE settings SET agent_model = replace(agent_model, '-5-5', '-5-6')
    WHERE agent_model IN ('claude-sonnet-5-5', 'claude-opus-5-5');
UPDATE settings SET chat_model = replace(chat_model, '-5-5', '-5-6')
    WHERE chat_model IN ('claude-sonnet-5-5', 'claude-opus-5-5');
