package board

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/nkirsch/auto-builder/internal/auth"
	"github.com/nkirsch/auto-builder/internal/chat"
	"github.com/nkirsch/auto-builder/internal/db"
)

// stubChat answers by calling one tool, if set, then saying text.
type stubChat struct {
	tool    string
	input   string
	text    string
	cost    float64
	calls   int
	model   string
	system  string
	history []chat.Turn
}

func (s *stubChat) Reply(ctx context.Context, model, system string, history []chat.Turn, tools []chat.Tool) (chat.Result, error) {
	s.calls++
	s.model, s.system, s.history = model, system, history
	for _, t := range tools {
		if t.Name == s.tool {
			if _, err := t.Run(ctx, json.RawMessage(s.input)); err != nil {
				return chat.Result{}, err
			}
		}
	}
	return chat.Result{Text: s.text, CostUSD: s.cost}, nil
}

func chatPost(b *Board, m db.Member, path string, form url.Values, h http.HandlerFunc, pathValues ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(pathValues); i += 2 {
		r.SetPathValue(pathValues[i], pathValues[i+1])
	}
	r = r.WithContext(auth.WithMember(r.Context(), m))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func TestChatSuggestAskThenFile(t *testing.T) {
	ctx := context.Background()
	b, g := dbBoard(t)
	s := b.Store
	momo := db.Member{Login: "momo", Role: "member", Name: "Momoko K"}
	s.UpsertMember(ctx, momo.Login, momo.Role, "test")
	item, _ := s.CreateItem(ctx, "Gallery page", "Show my drawings", "momo")
	stub := &stubChat{tool: "suggest_ask", input: `{"title": "Bigger gallery thumbnails", "body": "Make them twice as big."}`,
		text: "Here's a draft.", cost: 0.02}
	b.Chat = stub
	s.SetChatOn(ctx, true)

	w := chatPost(b, momo, "/chat", url.Values{"item": {"1"}, "body": {"can the pictures be bigger?"}}, b.chatSend)
	if loc := w.Header().Get("Location"); loc != "/chat/1#end" {
		t.Fatalf("send redirect %q (%d %s)", loc, w.Code, w.Body)
	}
	if !strings.Contains(stub.system, "Momoko K") || !strings.Contains(stub.system, "Show my drawings") {
		t.Fatalf("system prompt lacks the person or the item:\n%s", stub.system)
	}
	msgs, _ := s.ChatMessages(ctx, 1)
	if len(msgs) != 2 || msgs[1].Suggestion == nil || msgs[1].Suggestion.Title != "Bigger gallery thumbnails" {
		t.Fatalf("messages %+v", msgs)
	}
	if spent, _, _ := s.Spend30(ctx); spent < 0.019 {
		t.Fatalf("chat cost not in spend: %v", spent)
	}
	if g.activity != 0 {
		t.Fatal("chatting woke the gate")
	}

	// The item page's box carries on the same chat.
	stub.tool = ""
	chatPost(b, momo, "/chat", url.Values{"item": {"1"}, "body": {"thanks"}}, b.chatSend)
	if len(stub.history) != 3 || !strings.Contains(stub.history[1].Text, "not posted yet") {
		t.Fatalf("history %+v", stub.history)
	}

	// Someone else can't see or use it.
	other := db.Member{Login: "alice", Role: "member"}
	use := url.Values{"title": {"Bigger thumbnails"}, "body": {"Twice as big, please."}}
	if w := chatPost(b, other, "/chat/1/use/2", use, b.chatUse, "id", "1", "msg", "2"); w.Code != http.StatusNotFound {
		t.Fatalf("other member used the chat: %d", w.Code)
	}

	w = chatPost(b, momo, "/chat/1/use/2", use, b.chatUse, "id", "1", "msg", "2")
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, "/items/2") {
		t.Fatalf("use redirect %q (%d %s)", loc, w.Code, w.Body)
	}
	it, err := s.Item(ctx, 2)
	if err != nil || it.Title != "Bigger thumbnails" || it.Author != "momo" || it.Body != "Twice as big, please." {
		t.Fatalf("filed %+v %v", it, err)
	}
	if g.activity != 1 {
		t.Fatalf("filing didn't wake the gate (%d)", g.activity)
	}
	w = chatPost(b, momo, "/chat/1/use/2", use, b.chatUse, "id", "1", "msg", "2")
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "Already") {
		t.Fatalf("second use %q", loc)
	}
	_ = item
}

func TestChatSuggestReplyPosts(t *testing.T) {
	ctx := context.Background()
	b, _ := dbBoard(t)
	s := b.Store
	momo := db.Member{Login: "momo", Role: "member"}
	s.UpsertMember(ctx, momo.Login, momo.Role, "test")
	s.CreateItem(ctx, "Gallery page", "", "momo")
	b.Chat = &stubChat{tool: "suggest_reply", input: `{"id": 1, "body": "Use the blue from my logo."}`, text: "Draft below."}

	chatPost(b, momo, "/chat", url.Values{"body": {"the gallery should be blue"}}, b.chatSend)
	w := chatPost(b, momo, "/chat/1/use/2", url.Values{"body": {"Use the blue from my logo."}}, b.chatUse, "id", "1", "msg", "2")
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, "/items/1") {
		t.Fatalf("use redirect %q (%d %s)", loc, w.Code, w.Body)
	}
	rs, _ := s.Responses(ctx, 1)
	if len(rs) != 1 || rs[0].Author != "momo" || rs[0].Body != "Use the blue from my logo." {
		t.Fatalf("responses %+v", rs)
	}
}

func TestChatHeldAtSpendLimit(t *testing.T) {
	ctx := context.Background()
	b, _ := dbBoard(t)
	s := b.Store
	momo := db.Member{Login: "momo", Role: "member"}
	s.UpsertMember(ctx, momo.Login, momo.Role, "test")
	s.SetSpendLimit(ctx, 0.01)
	stub := &stubChat{text: "hi", cost: 0.02}
	b.Chat = stub

	chatPost(b, momo, "/chat", url.Values{"body": {"hello"}}, b.chatSend)
	w := chatPost(b, momo, "/chat", url.Values{"chat": {"1"}, "body": {"again"}}, b.chatSend)
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "budget") {
		t.Fatalf("over the limit: redirect %q", loc)
	}
	if stub.calls != 1 {
		t.Fatalf("Claude called %d times past the limit", stub.calls)
	}
}

func TestChatPageRenders(t *testing.T) {
	ctx := context.Background()
	b, _ := dbBoard(t)
	if err := b.parse(); err != nil {
		t.Fatal(err)
	}
	s := b.Store
	momo := db.Member{Login: "momo", Role: "member"}
	s.UpsertMember(ctx, momo.Login, momo.Role, "test")
	s.CreateItem(ctx, "Gallery page", "", "momo")
	b.Chat = &stubChat{tool: "suggest_ask", input: `{"title": "Bigger <thumbnails>", "body": "Twice as big."}`, text: "Here's a **draft**."}
	s.SetChatOn(ctx, true)
	chatPost(b, momo, "/chat", url.Values{"item": {"1"}, "body": {"bigger pictures?"}}, b.chatSend)

	get := func(path string, h http.HandlerFunc, id string) string {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if id != "" {
			r.SetPathValue("id", id)
		}
		r = r.WithContext(auth.WithMember(r.Context(), momo))
		w := httptest.NewRecorder()
		h(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	page := get("/chat/1", b.chatPage, "1")
	for _, want := range []string{`<strong>draft</strong>`, `value="Bigger &lt;thumbnails&gt;"`, `action="/chat/1/use/2"`, `href="/items/1"`, `name="chat" value="1"`} {
		if !strings.Contains(page, want) {
			t.Errorf("chat page lacks %s", want)
		}
	}
	if blank := get("/chat?new=1", b.chatStart, ""); !strings.Contains(blank, "Where are my asks at?") || !strings.Contains(blank, `name="new" value="1"`) {
		t.Error("blank chat lacks starters")
	}
	if item := get("/items/1", b.item, "1"); !strings.Contains(item, "Ask Claude about this item") {
		t.Error("item page lacks the Ask Claude box")
	}
	b.Chat = nil
	if item := get("/items/1", b.item, "1"); strings.Contains(item, "Ask Claude") || strings.Contains(item, `/chat"`) {
		t.Error("chat shown while off")
	}
}

func TestChatOffByDefault(t *testing.T) {
	ctx := context.Background()
	b, _ := dbBoard(t)
	if err := b.parse(); err != nil {
		t.Fatal(err)
	}
	s := b.Store
	momo := db.Member{Login: "momo", Role: "member"}
	s.UpsertMember(ctx, momo.Login, momo.Role, "test")
	s.CreateItem(ctx, "Gallery page", "", "momo")
	stub := &stubChat{text: "hi"}
	b.Chat = stub

	w := chatPost(b, momo, "/chat", url.Values{"body": {"hello"}}, b.chatGate(b.chatSend))
	if w.Code != http.StatusNotFound || stub.calls != 0 {
		t.Fatalf("chat answered while off: %d, %d calls", w.Code, stub.calls)
	}
	get := func() string {
		r := httptest.NewRequest(http.MethodGet, "/items/1", nil)
		r.SetPathValue("id", "1")
		r = r.WithContext(auth.WithMember(r.Context(), momo))
		w := httptest.NewRecorder()
		b.item(w, r)
		return w.Body.String()
	}
	if strings.Contains(get(), "Ask Claude") {
		t.Fatal("item page offers chat while off")
	}

	admin := db.Member{Login: "nkirsch", Role: "admin"}
	chatPost(b, admin, "/admin/chat", url.Values{"on": {"true"}}, b.setChat)
	if !strings.Contains(get(), "Ask Claude") {
		t.Fatal("item page lacks chat once on")
	}
	chatPost(b, momo, "/chat", url.Values{"body": {"hello"}}, b.chatGate(b.chatSend))
	if stub.model != "claude-sonnet-5-5" {
		t.Fatalf("chat used %q, want the agent's model", stub.model)
	}
	s.SetAgentModel(ctx, "claude-opus-5-5")
	chatPost(b, admin, "/admin/chat-model", url.Values{"model": {"claude-sonnet-5-5"}}, b.setChatModel)
	chatPost(b, momo, "/chat", url.Values{"chat": {"1"}, "body": {"again"}}, b.chatGate(b.chatSend))
	if stub.model != "claude-sonnet-5-5" {
		t.Fatalf("chat used %q, want its own Sonnet over the agent's Opus", stub.model)
	}
	if w := chatPost(b, admin, "/admin/chat-model", url.Values{"model": {"gpt"}}, b.setChatModel); !strings.Contains(w.Header().Get("Location"), "Pick") {
		t.Fatal("unknown model accepted")
	}
}

func TestChatSwitchOnHub(t *testing.T) {
	ctx := context.Background()
	b, _ := dbBoard(t)
	b.Chat = &stubChat{}
	b.HubLimits = true
	platform := false
	b.HubAdmin = func(*http.Request) bool { return platform }
	admin := db.Member{Login: "momo", Role: "admin"}

	chatPost(b, admin, "/admin/chat", url.Values{"on": {"true"}}, b.setChat)
	if on, _, _ := b.Store.ChatSettings(ctx); on {
		t.Fatal("a board admin turned chat on for a hub's app")
	}
	platform = true
	chatPost(b, admin, "/admin/chat", url.Values{"on": {"true"}}, b.setChat)
	if on, _, _ := b.Store.ChatSettings(ctx); !on {
		t.Fatal("a platform admin couldn't turn chat on")
	}
}

func TestAdminChatSection(t *testing.T) {
	b, _ := dbBoard(t)
	if err := b.parse(); err != nil {
		t.Fatal(err)
	}
	admin := db.Member{Login: "nkirsch", Role: "admin"}
	page := func() string {
		r := httptest.NewRequest(http.MethodGet, "/admin", nil)
		r = r.WithContext(auth.WithMember(r.Context(), admin))
		w := httptest.NewRecorder()
		b.admin(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("admin: %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	if !strings.Contains(page(), "needs a Claude credential") {
		t.Error("admin page doesn't say chat needs a credential")
	}
	b.Chat = &stubChat{}
	p := page()
	if !strings.Contains(p, "Chat with Claude is off.") || !strings.Contains(p, `<option value="" selected>Same as the agent</option>`) {
		t.Error("admin page lacks the chat switch and model picker")
	}
}
