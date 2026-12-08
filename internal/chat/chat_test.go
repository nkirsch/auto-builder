package chat

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

func TestReplyRunsToolsUntilAnswer(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(b, &body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		usage := `"usage": {"input_tokens": 1000, "output_tokens": 100, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}`
		if len(bodies) == 1 {
			io.WriteString(w, `{"id": "m1", "type": "message", "role": "assistant", "model": "claude-sonnet-5-5",
				"content": [{"type": "text", "text": "Let me look."}, {"type": "tool_use", "id": "t1", "name": "get_item", "input": {"id": 7}}],
				"stop_reason": "tool_use", `+usage+`}`)
			return
		}
		io.WriteString(w, `{"id": "m2", "type": "message", "role": "assistant", "model": "claude-sonnet-5-5",
			"content": [{"type": "text", "text": "It's shipped."}], "stop_reason": "end_turn", `+usage+`}`)
	}))
	defer srv.Close()

	c := New(option.WithoutEnvironmentDefaults(), option.WithAPIKey("k"), option.WithBaseURL(srv.URL), option.WithMaxRetries(0))
	var got int
	tools := []Tool{{Name: "get_item", Description: "d", Properties: map[string]any{"id": map[string]any{"type": "integer"}},
		Run: func(ctx context.Context, in json.RawMessage) (string, error) {
			var a struct{ ID int }
			json.Unmarshal(in, &a)
			got = a.ID
			return "#7 shipped", nil
		}}}
	res, err := c.Reply(context.Background(), "claude-sonnet-5-5", "sys",
		[]Turn{{"user", "hi"}, {"assistant", "hello"}, {"user", "how's #7?"}, {"user", "and?"}}, tools)
	if err != nil {
		t.Fatal(err)
	}
	if got != 7 {
		t.Fatalf("tool got id %d", got)
	}
	if res.Text != "It's shipped." {
		t.Fatalf("text %q", res.Text)
	}
	// Two calls of 1000 in + 100 out at Sonnet's $2/$10 per million.
	if want := 2 * (1000*2 + 100*10) / 1e6; math.Abs(res.CostUSD-want) > 1e-9 {
		t.Fatalf("cost %v, want %v", res.CostUSD, want)
	}
	if n := len(bodies[0]["messages"].([]any)); n != 3 {
		t.Fatalf("first request has %d messages; consecutive user turns should merge to 3", n)
	}
	if n := len(bodies[1]["messages"].([]any)); n != 5 {
		t.Fatalf("second request has %d messages, want the tool call and result appended", n)
	}
	if bodies[0]["fallbacks"] != "default" {
		t.Fatalf("fallbacks %v", bodies[0]["fallbacks"])
	}
}

func TestFromEnvOff(t *testing.T) {
	t.Setenv("CHAT_ANTHROPIC_API_KEY", "unset")
	t.Setenv("CHAT_FEDERATION_RULE_ID", "")
	if FromEnv() != nil {
		t.Fatal("chat on without credentials")
	}
	t.Setenv("CHAT_ANTHROPIC_API_KEY", "sk-test")
	if FromEnv() == nil {
		t.Fatal("chat off with a key")
	}
}
