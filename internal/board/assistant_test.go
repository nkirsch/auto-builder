package board

import (
	"context"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/nkirsch/auto-builder/internal/auth"
	"github.com/nkirsch/auto-builder/internal/chat"
	"github.com/nkirsch/auto-builder/internal/db"
	"github.com/nkirsch/auto-builder/web"
)

var vendorNames = regexp.MustCompile(`(?i)claude|anthropic`)

// assistantPages renders what a board shows: the sign-in page, the chat
// (blank and with a reply), an item with the ask box, and /admin with chat
// configured and not. It also returns the chat's system prompt and flashes.
func assistantPages(t *testing.T, name Assistant) (pages map[string]string, system string) {
	t.Helper()
	ctx := context.Background()
	b, _ := dbBoard(t)
	a, err := auth.New(auth.Config{BaseURL: b.BaseURL, SessionKey: []byte("0123456789abcdef"), GoogleClientID: "g"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.Auth, b.Assistant = a, name
	if err := b.parse(); err != nil {
		t.Fatal(err)
	}
	// A fork's brand.html is its own: render with a stand-in.
	for name := range b.tmpl {
		tmpl, err := template.New("").Funcs(funcs).Funcs(b.Assistant.Funcs()).Funcs(template.FuncMap{"base": b.prefix, "invite": b.invite}).
			ParseFS(web.FS, "templates/layout.html", "templates/"+name+".html")
		if err == nil {
			_, err = tmpl.Parse(testBrand)
		}
		if err != nil {
			t.Fatal(err)
		}
		b.tmpl[name] = tmpl
	}
	s := b.Store
	admin := db.Member{Login: "avery", Role: "admin"}
	s.UpsertMember(ctx, admin.Login, admin.Role, "test")
	s.CreateItem(ctx, "Gallery page", "", admin.Login)
	stub := &stubChat{tool: "suggest_ask", input: `{"title": "Bigger thumbnails", "body": "Twice as big."}`, text: "Here's a draft."}
	b.Chat = stub
	pages = map[string]string{}
	get := func(key, path string, h http.HandlerFunc, id string) {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if id != "" {
			r.SetPathValue("id", id)
		}
		r = r.WithContext(auth.WithMember(r.Context(), admin))
		w := httptest.NewRecorder()
		h(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		pages[key] = w.Body.String()
	}
	flash := func(key string, w *httptest.ResponseRecorder) {
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil || w.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d %q", key, w.Code, w.Header().Get("Location"))
		}
		pages[key] = u.Query().Get("m")
	}
	flash("flash chat on", chatPost(b, admin, "/admin/chat", url.Values{"on": {"true"}}, b.setChat))
	chatPost(b, admin, "/chat", url.Values{"item": {"1"}, "body": {"bigger pictures?"}}, b.chatSend)
	system = stub.system
	get("chat", "/chat/1", b.chatPage, "1")
	get("chat blank", "/chat?new=1", b.chatStart, "")
	get("item", "/items/1", b.item, "1")
	get("admin", "/admin", b.admin, "")
	flash("flash chat off", chatPost(b, admin, "/admin/chat", url.Values{"on": {"false"}}, b.setChat))
	b.Chat = failChat{}
	s.SetChatOn(ctx, true)
	flash("flash failed", chatPost(b, admin, "/chat", url.Values{"body": {"hello"}}, b.chatSend))
	b.Chat = nil
	get("admin without chat", "/admin", b.admin, "")
	w := httptest.NewRecorder()
	b.login(w, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	pages["login"] = w.Body.String()
	return pages, system
}

const testBrand = `{{define "brand-site"}}s{{end}}{{define "brand-og-title"}}s{{end}}{{define "brand-description"}}Built by an unattended {{agent}} agent.{{end}}{{define "brand-head"}}{{end}}{{define "brand-name"}}s{{end}}{{define "brand-nav"}}{{end}}{{define "brand-footer"}}{{end}}{{define "brand-signed-out"}}{{end}}{{define "brand-login"}}<h1>s</h1>{{end}}`

// failChat can't answer.
type failChat struct{}

func (failChat) Reply(context.Context, string, string, []chat.Turn, []chat.Tool) (chat.Result, error) {
	return chat.Result{}, context.DeadlineExceeded
}

func TestAssistantRenamed(t *testing.T) {
	pages, system := assistantPages(t, "AI")
	for name, page := range pages {
		if page == "" {
			t.Errorf("%s is empty", name)
		}
		if m := vendorNames.FindStringIndex(page); m != nil {
			t.Errorf("%s names the vendor: …%s…", name, page[max(0, m[0]-80):min(len(page), m[1]+80)])
		}
	}
	for page, wants := range map[string][]string{
		"chat":               {"<h1>Chat with AI</h1>", `placeholder="Message AI…"`, "AI is thinking…", "AI can read the site's code"},
		"item":               {`placeholder="Ask AI about this item…"`, ">Ask AI</button>", `class="ask-chat row"`},
		"admin":              {"Members can chat with AI about", `<option value="sonnet-5-6" selected>`},
		"admin without chat": {"Chat needs a credential for AI on the server"},
		"login":              {"Built by an unattended AI agent.", "Sign in with Google", `<p class="hint">Authorized users only.</p>`},
		"flash chat on":      {"Chat with AI is on for every member"},
		"flash chat off":     {"Chat with AI is off"},
		"flash failed":       {"AI couldn't answer just now."},
	} {
		for _, want := range wants {
			if !strings.Contains(pages[page], want) {
				t.Errorf("%s lacks %q", page, want)
			}
		}
	}
	if vendorNames.MatchString(system) {
		t.Errorf("system prompt names the vendor:\n%s", system)
	}
	for _, want := range []string{"You are this board's AI assistant, chatting with", `Refer to yourself as "AI" or "the assistant"`,
		"Never claim to be human or deny being an AI", "an automated AI agent builds"} {
		if !strings.Contains(system, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
}

func TestAssistantDefault(t *testing.T) {
	pages, system := assistantPages(t, "")
	for page, wants := range map[string][]string{
		"chat":               {"<h1>Chat with Claude</h1>", `placeholder="Message Claude…"`, "Claude is thinking… this can take a little while.", "Claude can read the site's code and every item, and draft asks or replies for you to post. Only you see this chat."},
		"item":               {`placeholder="Ask Claude about this item…" aria-label="Ask Claude about this item"`, ">Ask Claude</button>"},
		"admin":              {"Members can chat with Claude about the site and their asks", `<option value="claude-sonnet-5-6" selected>`},
		"admin without chat": {`Chat with Claude needs a Claude credential on the server (<code>CHAT_ANTHROPIC_API_KEY</code>; see DESIGN.md "Chat").`},
		"login":              {"Built by an unattended Claude Code agent.", "Sign in with Google"},
		"flash chat on":      {"Chat with Claude is on for every member"},
		"flash chat off":     {"Chat with Claude is off"},
		"flash failed":       {"Claude couldn't answer just now. Try sending again."},
	} {
		for _, want := range wants {
			if !strings.Contains(pages[page], want) {
				t.Errorf("%s lacks %q", page, want)
			}
		}
	}
	if !strings.HasPrefix(system, "You are Claude, chatting with avery (board login") ||
		!strings.Contains(system, "then an automated Claude Code agent builds each approved ask") || strings.Contains(system, "Refer to yourself") {
		t.Errorf("default system prompt changed:\n%s", system)
	}
}

func TestFullModel(t *testing.T) {
	for in, want := range map[string]string{"": "", "sonnet-5-6": "claude-sonnet-5-6", "claude-opus-5-6": "claude-opus-5-6"} {
		if got := FullModel(in); got != want {
			t.Errorf("FullModel(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Assistant("AI").ModelValue("claude-haiku-5-5"); got != "haiku-5-5" {
		t.Errorf("renamed model value %q", got)
	}
	if got := Assistant("").ModelValue("claude-haiku-5-5"); got != "claude-haiku-5-5" {
		t.Errorf("default model value %q", got)
	}
}
