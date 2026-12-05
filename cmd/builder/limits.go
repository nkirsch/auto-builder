package main

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"
)

// limitPush tells the platform admins a spend limit is holding back runs.
// The id names the limit and the day, so it pushes once a day per limit, and
// again when a raised limit is reached.
func (h *hub) limitPush(ctx context.Context, key string, limit float64, title, message, link string) {
	id := fmt.Sprintf("spend-limit-%s-%.2f-%s", key, limit, time.Now().UTC().Format("2006-01-02"))
	h.limitMu.Lock()
	if h.limitSent == nil {
		h.limitSent = map[string]string{}
	}
	sent := h.limitSent[key] == id
	h.limitSent[key] = id
	h.limitMu.Unlock()
	if !sent {
		h.pushOnce(ctx, id, title, message, link)
	}
}

// tenantLimited pushes that an app's own spend limit is holding its runs.
func (h *hub) tenantLimited(ctx context.Context, slug, name string, spent, limit float64) {
	name = cmp.Or(name, slug)
	h.limitPush(ctx, "app-"+slug, limit, "Spend limit: "+name,
		fmt.Sprintf("%s spent $%.2f in 30 days, past its $%.2f limit; approved items are waiting.", name, spent, limit),
		strings.TrimRight(h.cfg.BaseURL, "/")+"/"+slug+"/")
}

// platformLimited pushes that the platform's spend limit is holding slug's runs.
func (h *hub) platformLimited(ctx context.Context, slug string, spent, limit float64) {
	h.limitPush(ctx, "platform", limit, "Spend limit: all apps",
		fmt.Sprintf("All apps spent $%.2f in 30 days, past the $%.2f limit; %s has approved items waiting.", spent, limit, slug),
		strings.TrimRight(h.cfg.BaseURL, "/")+"/admin")
}
