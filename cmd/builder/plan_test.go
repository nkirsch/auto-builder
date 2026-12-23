package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nkirsch/auto-builder/internal/billing"
	"github.com/nkirsch/auto-builder/internal/tenant"
)

// fakeCheckout answers Stripe's customer, Checkout and portal calls.
type fakeCheckout struct {
	mu    sync.Mutex
	forms []url.Values
}

func (f *fakeCheckout) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forms = append(f.forms, r.PostForm)
	switch r.URL.Path {
	case "/v1/customers":
		fmt.Fprint(w, `{"id": "cus_z"}`)
	case "/v1/checkout/sessions":
		fmt.Fprintf(w, `{"url": "https://checkout.example/%s"}`, r.PostForm.Get("mode"))
	case "/v1/billing_portal/sessions":
		fmt.Fprint(w, `{"url": "https://portal.example/s"}`)
	default:
		http.NotFound(w, r)
	}
}

// webhook posts a signed Stripe event to the hub.
func webhook(t *testing.T, srv http.Handler, typ, object string) {
	t.Helper()
	body := fmt.Sprintf(`{"id": "evt_%d", "type": %q, "data": {"object": %s}}`, time.Now().UnixNano(), typ, object)
	ts := fmt.Sprint(time.Now().Unix())
	mac := hmac.New(sha256.New, []byte("whsec"))
	mac.Write([]byte(ts + "." + body))
	r := httptest.NewRequest("POST", "/api/stripe/webhook", strings.NewReader(body))
	r.Header.Set("Stripe-Signature", "t="+ts+",v1="+hex.EncodeToString(mac.Sum(nil)))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("webhook %s: %d %s", typ, w.Code, w.Body)
	}
}

func TestPlan(t *testing.T) {
	ctx := context.Background()
	h := testHub(t)
	fc := &fakeCheckout{}
	stripe := httptest.NewServer(fc)
	defer stripe.Close()
	h.billing = &billingRT{label: "test", webhook: "whsec",
		stripe: &billing.Stripe{API: stripe.URL, Key: "sk", Client: stripe.Client()},
		cost:   func(context.Context, time.Time) (map[string]float64, error) { return map[string]float64{}, nil }}
	var sent []string
	h.sendOnce = func(_ context.Context, id, title, _, _ string) { sent = append(sent, id+" "+title) }
	srv := h.routes()
	const zoe = "zoe@example.org"

	// Off by default: a stranger can't make an app.
	if w := do(h, srv, zoe, "GET", "/new", nil); w.Code != 403 {
		t.Fatalf("plan off /new: %d", w.Code)
	}
	if w := do(h, srv, "nkirsch", "POST", "/admin/billing/plan", url.Values{"price": {"5"}, "included": {"3"}}); w.Code != 303 {
		t.Fatalf("plan terms: %d", w.Code)
	}

	// On: the index pitches it, New app explains it, and Create sends them to subscribe.
	if w := do(h, srv, zoe, "GET", "/", nil); !strings.Contains(w.Body.String(), "Make your own app") {
		t.Fatalf("index: %.300s", w.Body)
	}
	if w := do(h, srv, zoe, "GET", "/new", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "After Create you subscribe") {
		t.Fatalf("/new: %d", w.Code)
	}
	w := do(h, srv, zoe, "POST", "/new", url.Values{"slug": {"zed"}, "name": {"Zed"}})
	if loc := w.Header().Get("Location"); w.Code != 303 || !strings.HasPrefix(loc, "/billing?") {
		t.Fatalf("create: %d %s", w.Code, loc)
	}
	zed, _ := h.reg.Tenant(ctx, "zed")
	if zed.Status != "pending" || zed.BillingAccount == 0 {
		t.Fatalf("zed %+v", zed)
	}
	if w := do(h, srv, zoe, "POST", "/new", url.Values{"slug": {"zed2"}}); w.Code != 403 {
		t.Fatalf("second app: %d", w.Code)
	}
	if w := do(h, srv, zoe, "GET", "/billing", nil); !strings.Contains(w.Body.String(), "Subscribe: $5.00/month") {
		t.Fatalf("/billing: %.500s", w.Body)
	}

	// Subscribe opens Checkout for a $5 monthly subscription.
	w = do(h, srv, zoe, "POST", "/billing/subscribe", url.Values{})
	if loc := w.Header().Get("Location"); loc != "https://checkout.example/subscription" {
		t.Fatalf("subscribe: %d %s", w.Code, loc)
	}
	if f := fc.forms[len(fc.forms)-1]; f.Get("line_items[0][price_data][unit_amount]") != "500" || f.Get("customer") != "cus_z" {
		t.Fatalf("checkout form %v", f)
	}

	// Paid: the subscription is recorded, the admin hears of it, and the invoice grants $3.
	webhook(t, srv, "checkout.session.completed", `{"id": "cs_1", "object": "checkout.session", "mode": "subscription",
		"customer": "cus_z", "subscription": "sub_1", "payment_status": "paid"}`)
	inv := `{"id": "in_p1", "object": "invoice", "customer": "cus_z", "parent": {"subscription_details": {"subscription": "sub_1"}},
		"lines": {"data": [{"period": {"end": 1900000000}}]}}`
	webhook(t, srv, "invoice.paid", inv)
	webhook(t, srv, "invoice.paid", inv) // a retry grants nothing more
	a, _ := h.reg.BillingAccount(ctx, zed.BillingAccount)
	if a.PlanStatus != "active" || a.StripeSubscription != "sub_1" || a.IncludedMicros != 3*tenant.Micros || a.BalanceMicros != 0 {
		t.Fatalf("after paid %+v", a)
	}
	if len(sent) == 0 || !strings.Contains(sent[len(sent)-1], "Paid app to approve: Zed") {
		t.Fatalf("pushes %v", sent)
	}
	if zed, _ = h.reg.Tenant(ctx, "zed"); zed.Status != "pending" {
		t.Fatalf("approved without auto-approve: %s", zed.Status)
	}

	// Live, it spends included credit first, then goes below zero by the last run's overshoot, and is held.
	h.reg.SetStatus(ctx, "zed", "ready", "")
	zed, _ = h.reg.Tenant(ctx, "zed")
	st, _ := h.reg.Store(ctx, "zed")
	for _, usd := range []float64{2, 1.5} {
		id, _ := st.CreateRun(ctx, "manual", "zoe")
		st.Pool.Exec(ctx, `UPDATE runs SET status = 'done', cost_usd = $2 WHERE id = $1`, id, usd)
	}
	for range 2 { // charged once each
		if err := h.chargeCredits(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	a, _ = h.reg.BillingAccount(ctx, a.ID)
	if a.IncludedMicros != 0 || a.BalanceMicros != -tenant.Micros/2 {
		t.Fatalf("after runs %+v", a)
	}
	if msg, _ := h.creditHold(ctx, zed); !strings.Contains(msg, "out of agent credit") {
		t.Fatalf("hold %q", msg)
	}

	// A $10 top-up pays off the overshoot and releases it.
	if w := do(h, srv, zoe, "POST", "/billing/topup", url.Values{"usd": {"7"}}); !strings.Contains(w.Header().Get("Location"), "Pick") {
		t.Fatalf("odd top-up: %s", w.Header().Get("Location"))
	}
	if w := do(h, srv, zoe, "POST", "/billing/topup", url.Values{"usd": {"10"}}); w.Header().Get("Location") != "https://checkout.example/payment" {
		t.Fatalf("top-up: %s", w.Header().Get("Location"))
	}
	top := `{"id": "cs_2", "object": "checkout.session", "mode": "payment", "customer": "cus_z", "payment_status": "paid",
		"amount_total": 1000, "metadata": {"kind": "topup"}}`
	webhook(t, srv, "checkout.session.completed", top)
	webhook(t, srv, "checkout.session.completed", top)
	a, _ = h.reg.BillingAccount(ctx, a.ID)
	if a.BalanceMicros != 9*tenant.Micros+tenant.Micros/2 {
		t.Fatalf("after top-up %+v", a)
	}
	if msg, _ := h.creditHold(ctx, zed); msg != "" {
		t.Fatalf("still held: %q", msg)
	}
	w = do(h, srv, zoe, "GET", "/billing", nil)
	for _, want := range []string{"$9.50", "top-up", "usage · zed"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("/billing lacks %q", want)
		}
	}

	// The plan's apps get no invoiced statement.
	if err := h.computeBilling(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	stmts, _ := h.reg.Statements(ctx, billing.Month(time.Now()))
	for _, s := range stmts {
		if s.Tenant == "zed" && (s.Account != 0 || s.FeeCents != 0) {
			t.Fatalf("plan app statement %+v", s)
		}
	}

	// Listed, it's in the public directory; someone else can't list it.
	if w := do(h, srv, "mallory@example.org", "POST", "/billing/apps/zed/listing", url.Values{"listed": {"on"}}); w.Code != 403 {
		t.Fatalf("other's listing: %d", w.Code)
	}
	do(h, srv, zoe, "POST", "/billing/apps/zed/listing", url.Values{"listed": {"on"}, "blurb": {"  A  zippy app "}})
	if w := do(h, srv, "", "GET", "/apps", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "A zippy app") {
		t.Fatalf("directory: %d %.400s", w.Code, w.Body)
	}

	// Canceled: held, and out of the directory.
	webhook(t, srv, "customer.subscription.deleted", `{"id": "sub_1", "object": "subscription", "customer": "cus_z", "status": "canceled"}`)
	if msg, _ := h.creditHold(ctx, zed); !strings.Contains(msg, "canceled") {
		t.Fatalf("canceled hold %q", msg)
	}
	if w := do(h, srv, "", "GET", "/apps", nil); strings.Contains(w.Body.String(), "zippy") {
		t.Fatal("canceled app still listed")
	}

	// Apps off the plan are never held for credit.
	if msg, err := h.creditHold(ctx, tenant.Tenant{Slug: "beta"}); msg != "" || err != nil {
		t.Fatalf("unbilled hold %q %v", msg, err)
	}
}

func TestPlanAutoApprove(t *testing.T) {
	ctx := context.Background()
	h := testHub(t)
	fc := &fakeCheckout{}
	stripe := httptest.NewServer(fc)
	defer stripe.Close()
	h.billing = &billingRT{label: "test", webhook: "whsec", stripe: &billing.Stripe{API: stripe.URL, Key: "sk", Client: stripe.Client()}}
	h.sendOnce = func(context.Context, string, string, string, string) {}
	srv := h.routes()
	h.reg.SetPlanSettings(ctx, tenant.PlanSettings{PriceUSD: 5, IncludedUSD: 3, AutoApprove: true})
	do(h, srv, "zoe@example.org", "POST", "/new", url.Values{"slug": {"zed"}})
	do(h, srv, "zoe@example.org", "POST", "/billing/subscribe", url.Values{})
	webhook(t, srv, "invoice.paid", `{"id": "in_1", "object": "invoice", "customer": "cus_z", "subscription": "sub_1"}`)
	if zed, _ := h.reg.Tenant(ctx, "zed"); zed.Status != "provisioning" {
		t.Fatalf("auto-approve: %s", zed.Status)
	}
}
