package db

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Chat is one member's conversation with Claude, about the board or an item.
type Chat struct {
	ID        int
	Login     string
	ItemID    *int
	ItemTitle string // "" without an item
	CreatedAt time.Time
	UpdatedAt time.Time
	First     string // list queries only: the opening message
}

// Suggestion is an ask or a reply Claude drafted for the member to post.
type Suggestion struct {
	Kind  string `json:"kind"` // "ask" or "reply"
	Item  int    `json:"item,omitempty"`
	Title string `json:"title,omitempty"`
	Body  string `json:"body"`
}

type ChatMessage struct {
	ID         int
	ChatID     int
	Role       string // "user" or "assistant"
	Body       string
	Suggestion *Suggestion
	UsedItem   *int
	CostUSD    *float64
	CreatedAt  time.Time
}

const chatCols = `c.id, c.login, c.item_id, coalesce(i.title, ''), c.created_at, c.updated_at`

// CreateChat starts login's chat, about itemID when it isn't nil.
func (s *Store) CreateChat(ctx context.Context, login string, itemID *int) (int, error) {
	var id int
	err := s.Pool.QueryRow(ctx, `INSERT INTO chats (login, item_id) VALUES ($1, $2) RETURNING id`, login, itemID).Scan(&id)
	return id, err
}

func (s *Store) Chat(ctx context.Context, id int) (Chat, error) {
	var c Chat
	err := s.Pool.QueryRow(ctx, `SELECT `+chatCols+` FROM chats c LEFT JOIN items i ON i.id = c.item_id WHERE c.id = $1`, id).
		Scan(&c.ID, &c.Login, &c.ItemID, &c.ItemTitle, &c.CreatedAt, &c.UpdatedAt)
	return c, notFound(err)
}

// Chats lists login's chats, latest first, with each one's opening message.
func (s *Store) Chats(ctx context.Context, login string, limit int) ([]Chat, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+chatCols+`,
			coalesce((SELECT body FROM chat_messages m WHERE m.chat_id = c.id ORDER BY id LIMIT 1), '')
		FROM chats c LEFT JOIN items i ON i.id = c.item_id
		WHERE c.login = $1 ORDER BY c.updated_at DESC LIMIT $2`, login, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Chat, error) {
		var c Chat
		err := r.Scan(&c.ID, &c.Login, &c.ItemID, &c.ItemTitle, &c.CreatedAt, &c.UpdatedAt, &c.First)
		return c, err
	})
}

// LatestChat is login's most recent chat about itemID (nil: about the board).
func (s *Store) LatestChat(ctx context.Context, login string, itemID *int) (Chat, error) {
	var c Chat
	err := s.Pool.QueryRow(ctx, `SELECT `+chatCols+` FROM chats c LEFT JOIN items i ON i.id = c.item_id
		WHERE c.login = $1 AND c.item_id IS NOT DISTINCT FROM $2 ORDER BY c.updated_at DESC LIMIT 1`, login, itemID).
		Scan(&c.ID, &c.Login, &c.ItemID, &c.ItemTitle, &c.CreatedAt, &c.UpdatedAt)
	return c, notFound(err)
}

// AddChatMessage appends a message to a chat and bumps it.
func (s *Store) AddChatMessage(ctx context.Context, chatID int, role, body string, sug *Suggestion, costUSD *float64) (int, error) {
	var raw []byte
	if sug != nil {
		var err error
		if raw, err = json.Marshal(sug); err != nil {
			return 0, err
		}
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var id int
	if err := tx.QueryRow(ctx, `INSERT INTO chat_messages (chat_id, role, body, suggestion, cost_usd)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, chatID, role, body, raw, costUSD).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE chats SET updated_at = now() WHERE id = $1`, chatID); err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

func scanChatMessage(r pgx.Row) (ChatMessage, error) {
	var m ChatMessage
	var raw []byte
	if err := r.Scan(&m.ID, &m.ChatID, &m.Role, &m.Body, &raw, &m.UsedItem, &m.CostUSD, &m.CreatedAt); err != nil {
		return m, notFound(err)
	}
	if raw != nil {
		m.Suggestion = &Suggestion{}
		if err := json.Unmarshal(raw, m.Suggestion); err != nil {
			return m, err
		}
	}
	return m, nil
}

const chatMessageCols = `id, chat_id, role, body, suggestion, used_item, cost_usd::float8, created_at`

func (s *Store) ChatMessages(ctx context.Context, chatID int) ([]ChatMessage, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+chatMessageCols+` FROM chat_messages WHERE chat_id = $1 ORDER BY id`, chatID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ChatMessage, error) { return scanChatMessage(r) })
}

func (s *Store) ChatMessage(ctx context.Context, id int) (ChatMessage, error) {
	return scanChatMessage(s.Pool.QueryRow(ctx, `SELECT `+chatMessageCols+` FROM chat_messages WHERE id = $1`, id))
}

// UseSuggestion records the item a suggestion was posted to; ErrNotFound if
// it already was, so it's posted once.
func (s *Store) UseSuggestion(ctx context.Context, messageID, itemID int) error {
	return s.execOne(ctx, `UPDATE chat_messages SET used_item = $2
		WHERE id = $1 AND suggestion IS NOT NULL AND used_item IS NULL`, messageID, itemID)
}

// ChatMessagesSince counts login's own messages since t, for a rate limit.
func (s *Store) ChatMessagesSince(ctx context.Context, login string, t time.Time) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM chat_messages m JOIN chats c ON c.id = m.chat_id
		WHERE c.login = $1 AND m.role = 'user' AND m.created_at > $2`, login, t).Scan(&n)
	return n, err
}

// Spend30 is the board's agent and chat cost over the last 30 days and its limit.
func (s *Store) Spend30(ctx context.Context) (spent, limit float64, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT
			(SELECT coalesce(sum(cost_usd), 0)::float8 FROM runs WHERE created_at > now() - interval '30 days') +
			(SELECT coalesce(sum(cost_usd), 0)::float8 FROM chat_messages WHERE created_at > now() - interval '30 days'),
			(SELECT spend_limit_usd::float8 FROM settings)`).Scan(&spent, &limit)
	return spent, limit, err
}

// ChatSettings: whether the board's chat is on, and its model ("" uses the agent's).
func (s *Store) ChatSettings(ctx context.Context) (on bool, model string, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT chat_on, chat_model FROM settings`).Scan(&on, &model)
	return on, model, err
}

// ChatModel is the model the chat uses: its own, else the agent's.
func (s *Store) ChatModel(ctx context.Context) (string, error) {
	var model string
	err := s.Pool.QueryRow(ctx, `SELECT coalesce(nullif(chat_model, ''), agent_model) FROM settings`).Scan(&model)
	return model, err
}

func (s *Store) SetChatOn(ctx context.Context, on bool) error {
	_, err := s.Pool.Exec(ctx, `UPDATE settings SET chat_on = $1`, on)
	return err
}

// SetChatModel picks the chat's model: one of AgentModels, or "" for the agent's.
func (s *Store) SetChatModel(ctx context.Context, model string) error {
	if model != "" && !slices.ContainsFunc(AgentModels, func(m ModelOption) bool { return m.ID == model }) {
		return fmt.Errorf("unknown model %q", model)
	}
	_, err := s.Pool.Exec(ctx, `UPDATE settings SET chat_model = $1`, model)
	return err
}
