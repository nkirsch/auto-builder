package main

import (
	"context"
	"strings"
	"testing"
)

func TestLimitPush(t *testing.T) {
	h := &hub{}
	h.cfg.BaseURL = "https://hub.example"
	var sent []string
	h.sendOnce = func(_ context.Context, id, title, message, link string) {
		sent = append(sent, strings.Join([]string{id, title, message, link}, " | "))
	}
	ctx := context.Background()
	h.tenantLimited(ctx, "momo", "Momo", 53.45, 50)
	h.tenantLimited(ctx, "momo", "Momo", 54, 50) // every tick: no repeat
	h.platformLimited(ctx, "momo", 76, 75)
	h.tenantLimited(ctx, "momo", "Momo", 76, 75) // raised limit reached: push again
	if len(sent) != 3 {
		t.Fatalf("sent %q", sent)
	}
	if !strings.HasPrefix(sent[0], "spend-limit-app-momo-50.00-") ||
		!strings.HasSuffix(sent[0], " | Spend limit: Momo | Momo spent $53.45 in 30 days, past its $50.00 limit; approved items are waiting. | https://hub.example/momo/") {
		t.Errorf("app push %q", sent[0])
	}
	if !strings.HasPrefix(sent[1], "spend-limit-platform-75.00-") || !strings.HasSuffix(sent[1], "| https://hub.example/admin") {
		t.Errorf("platform push %q", sent[1])
	}
	if !strings.HasPrefix(sent[2], "spend-limit-app-momo-75.00-") {
		t.Errorf("raised push %q", sent[2])
	}
}
