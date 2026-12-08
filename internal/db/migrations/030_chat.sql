-- a member's conversations with Claude, about the board or one item
CREATE TABLE chats (
    id         SERIAL PRIMARY KEY,
    login      TEXT NOT NULL,
    item_id    INT REFERENCES items(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX chats_login ON chats (login, updated_at DESC);

CREATE TABLE chat_messages (
    id         SERIAL PRIMARY KEY,
    chat_id    INT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    role       TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
    body       TEXT NOT NULL,
    -- Claude's proposed ask or reply: {"kind": "ask"|"reply", "item", "title", "body"}
    suggestion JSONB,
    -- the item the member filed or replied on from the suggestion
    used_item  INT,
    cost_usd   NUMERIC(10, 4),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX chat_messages_chat ON chat_messages (chat_id, id);
CREATE INDEX chat_messages_cost ON chat_messages (created_at) WHERE cost_usd IS NOT NULL;

-- chat is off until an admin turns it on; chat_model '' uses agent_model
ALTER TABLE settings ADD COLUMN chat_on BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN chat_model TEXT NOT NULL DEFAULT '';
