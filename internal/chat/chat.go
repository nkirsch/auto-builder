// Package chat talks to Claude for the board's chat: one reply at a time,
// running the board's tools until Claude answers.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// maxSteps caps the tool calls behind one reply.
const maxSteps = 10

// Turn is one earlier message of the conversation.
type Turn struct {
	Role string // "user" or "assistant"
	Text string
}

// Tool is a function Claude may call; Run's result (or error) goes back to it.
type Tool struct {
	Name, Description string
	Properties        map[string]any
	Required          []string
	Run               func(ctx context.Context, input json.RawMessage) (string, error)
}

// Result is Claude's reply and what it cost.
type Result struct {
	Text    string
	CostUSD float64
}

// Client calls the Messages API.
type Client struct {
	api anthropic.Client
}

// New returns a client with the given credentials; see FromEnv.
func New(opts ...option.RequestOption) *Client {
	return &Client{api: anthropic.NewClient(opts...)}
}

// metadataIdentityURL mints a Google-signed ID token for the service's
// account; format=full adds the email claim a federation rule matches.
var metadataIdentityURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience=https://api.anthropic.com&format=full"

// FromEnv configures a client from CHAT_ANTHROPIC_API_KEY, else Workload
// Identity Federation for the server's Google service account
// (CHAT_FEDERATION_RULE_ID, ANTHROPIC_ORGANIZATION_ID, optional
// ANTHROPIC_SERVICE_ACCOUNT_ID and ANTHROPIC_WORKSPACE_ID); nil when neither
// is set, which turns the chat off. The server's variables are its own so the
// runner's ANTHROPIC_* never switch it on by accident.
func FromEnv() *Client {
	env := func(k string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "unset" {
			return v
		}
		return ""
	}
	if key := env("CHAT_ANTHROPIC_API_KEY"); key != "" {
		return New(option.WithoutEnvironmentDefaults(), option.WithAPIKey(key))
	}
	rule, org := env("CHAT_FEDERATION_RULE_ID"), env("ANTHROPIC_ORGANIZATION_ID")
	if rule == "" || org == "" {
		return nil
	}
	hc := &http.Client{Timeout: 10 * time.Second}
	idToken := func(ctx context.Context) (string, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, metadataIdentityURL, nil)
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		if resp.StatusCode != http.StatusOK || len(b) == 0 {
			return "", fmt.Errorf("metadata identity: HTTP %d", resp.StatusCode)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return New(option.WithoutEnvironmentDefaults(), option.WithFederationTokenProvider(idToken, option.FederationOptions{
		FederationRuleID: rule, OrganizationID: org,
		ServiceAccountID: env("ANTHROPIC_SERVICE_ACCOUNT_ID"), WorkspaceID: env("ANTHROPIC_WORKSPACE_ID"),
	}))
}

// ErrRefused means Claude declined to answer.
var ErrRefused = errors.New("claude declined to answer")

// Reply asks model for the next assistant message after history, which must
// end with the user's message, running tools as Claude calls them.
func (c *Client) Reply(ctx context.Context, model, system string, history []Turn, tools []Tool) (Result, error) {
	var res Result
	params := anthropic.BetaMessageNewParams{
		Model:     model,
		MaxTokens: 16000,
		System: []anthropic.BetaTextBlockParam{{
			Text:         system,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortMedium},
	}
	if !strings.HasPrefix(model, "claude-haiku") {
		// A safety decline is re-served by a fallback model in the same call.
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	byName := map[string]Tool{}
	for _, t := range tools {
		byName[t.Name] = t
		params.Tools = append(params.Tools, anthropic.BetaToolUnionParam{OfTool: &anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: t.Properties, Required: t.Required},
		}})
	}
	for _, t := range merge(history) {
		block := anthropic.NewBetaTextBlock(t.Text)
		if t.Role == "assistant" {
			params.Messages = append(params.Messages, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{
				Content: []anthropic.BetaContentBlockParamUnion{block}}})
		} else {
			params.Messages = append(params.Messages, anthropic.NewBetaUserMessage(block))
		}
	}
	for step := 0; ; step++ {
		msg, err := c.api.Beta.Messages.New(ctx, params)
		if err != nil {
			return res, err
		}
		res.CostUSD += Cost(model, msg.Usage)
		if msg.StopReason == anthropic.BetaStopReasonRefusal {
			return res, ErrRefused
		}
		var text []string
		var results []anthropic.BetaContentBlockParamUnion
		for _, block := range msg.Content {
			switch b := block.AsAny().(type) {
			case anthropic.BetaTextBlock:
				text = append(text, b.Text)
			case anthropic.BetaToolUseBlock:
				input, _ := json.Marshal(b.Input)
				out, isErr := runTool(ctx, byName, b.Name, input, step)
				results = append(results, anthropic.NewBetaToolResultBlock(b.ID, out, isErr))
			}
		}
		if msg.StopReason != anthropic.BetaStopReasonToolUse || len(results) == 0 {
			res.Text = strings.TrimSpace(strings.Join(text, "\n\n"))
			if res.Text == "" {
				res.Text = "(no reply)"
			}
			return res, nil
		}
		params.Messages = append(params.Messages, msg.ToParam(), anthropic.NewBetaUserMessage(results...))
	}
}

// merge joins consecutive turns by one role (a user message whose reply
// failed, then another), since roles must alternate.
func merge(history []Turn) []Turn {
	var out []Turn
	for _, t := range history {
		if n := len(out); n > 0 && out[n-1].Role == t.Role {
			out[n-1].Text += "\n\n" + t.Text
			continue
		}
		out = append(out, t)
	}
	return out
}

func runTool(ctx context.Context, byName map[string]Tool, name string, input json.RawMessage, step int) (string, bool) {
	if step >= maxSteps {
		return "Too many tool calls for one reply: answer with what you have.", true
	}
	t, ok := byName[name]
	if !ok {
		return "No tool named " + name, true
	}
	out, err := t.Run(ctx, input)
	if err != nil {
		slog.Info("chat tool", "tool", name, "err", err)
		return err.Error(), true
	}
	return out, false
}

// price is USD per million tokens.
type price struct{ in, out, cacheRead float64 }

var prices = map[string]price{
	"claude-haiku-5-5":  {0.10, 0.50, 0.01},
	"claude-sonnet-5-5": {2, 10, 0.10},
	"claude-opus-5-5":   {4, 20, 0.20},
	"claude-sonnet-5-6": {2, 10, 0.10},
	"claude-opus-5-6":   {4, 20, 0.20},
}

// Cost is a response's price; an unknown model is priced as Opus.
func Cost(model string, u anthropic.BetaUsage) float64 {
	p, ok := prices[model]
	if !ok {
		p = prices["claude-opus-5-6"]
	}
	return (float64(u.InputTokens)*p.in +
		float64(u.CacheCreationInputTokens)*p.in*1.25 +
		float64(u.CacheReadInputTokens)*p.cacheRead +
		float64(u.OutputTokens)*p.out) / 1e6
}
