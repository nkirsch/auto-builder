package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nkirsch/auto-builder/internal/billing"
	"github.com/nkirsch/auto-builder/internal/db"
	"github.com/nkirsch/auto-builder/internal/tenant"
)

// The paid plan (TENANCY.md "Plan"): a monthly subscription per account that
// includes agent credit, prepaid top-ups at cost, and the app directory.

// topUps are the top-up amounts offered, in dollars.
var topUps = []int{10, 25, 50}

// chargeLookback bounds how far back the tick looks for costs to charge;
// each is charged once, by ref.
const chargeLookback = 3 * 24 * time.Hour

// planRoutes adds the payer's pages and the directory. The payer's pages
// need Stripe and its webhook, which is how payments arrive.
func (h *hub) planRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /apps", h.directory)
	mux.HandleFunc("POST /admin/apps/{slug}/delist", h.platformAdmin(h.delist))
	if !h.sellsPlan() {
		return
	}
	mux.HandleFunc("GET /billing", h.signedIn(h.payerPage))
	mux.HandleFunc("POST /billing/subscribe", h.payer(h.subscribe))
	mux.HandleFunc("POST /billing/topup", h.payer(h.topUp))
	mux.HandleFunc("POST /billing/portal", h.payer(h.portal))
	mux.HandleFunc("POST /billing/apps/{slug}/listing", h.payer(h.setListing))
	mux.HandleFunc("POST /admin/billing/plan", h.platformAdmin(h.setPlanTerms))
	mux.HandleFunc("POST /admin/billing/accounts/{id}/adjust", h.platformAdmin(h.adjustCredit))
}

// sellsPlan reports whether the hub can take payments at all.
func (h *hub) sellsPlan() bool {
	return h.billing != nil && h.billing.stripe != nil && h.billing.webhook != ""
}

// planOn reports whether New app is open to anyone who'll pay.
func (h *hub) planOn(ctx context.Context) (tenant.PlanSettings, bool) {
	if !h.sellsPlan() {
		return tenant.PlanSettings{}, false
	}
	p, err := h.reg.PlanSettings(ctx)
	if err != nil {
		slog.Error("plan settings", "err", err)
		return p, false
	}
	return p, p.On()
}

// payer admits a signed-in POST from this site.
func (h *hub) payer(next http.HandlerFunc) http.HandlerFunc {
	return h.signedIn(func(w http.ResponseWriter, r *http.Request) {
		if !h.auth.SameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		next(w, r)
	})
}

func payerBack(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/billing?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

// microUSD formats micros for pages.
func microUSD(micros int64) string {
	sign := ""
	if micros < 0 {
		sign, micros = "−", -micros
	}
	return fmt.Sprintf("%s$%.2f", sign, float64(micros)/tenant.Micros)
}

// creditHold stops a plan app's runs when its account can't pay for them.
// Apps not on the plan (comped, invoiced, a platform admin's) aren't held.
func (h *hub) creditHold(ctx context.Context, t tenant.Tenant) (string, error) {
	if t.BillingAccount == 0 {
		return "", nil
	}
	a, err := h.reg.BillingAccount(ctx, t.BillingAccount)
	if errors.Is(err, db.ErrNotFound) {
		return "", nil
	}
	if err != nil || !a.OnPlan() {
		return "", err
	}
	billingURL := strings.TrimRight(h.cfg.BaseURL, "/") + "/billing"
	switch {
	case a.PlanStatus == "canceled":
		return "the app's plan is canceled; renew it at " + billingURL, nil
	case a.PlanStatus == "past_due" && a.PlanRenewsAt != nil && time.Since(*a.PlanRenewsAt) > 7*24*time.Hour:
		return "the app's plan payment is over a week late; update the card at " + billingURL, nil
	case a.CreditMicros() <= 0:
		return "the app is out of agent credit; top up at " + billingURL, nil
	}
	return "", nil
}

// chargeCredits charges each plan account's apps' new agent costs to its
// credit: runs once they have a cost, and chat messages. Costs from before
// the account's first paid period aren't charged.
func (h *hub) chargeCredits(ctx context.Context, now time.Time) error {
	if h.billing == nil {
		return nil
	}
	accounts, err := h.reg.Accounts(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range accounts {
		if !a.OnPlan() || len(a.Apps) == 0 {
			continue
		}
		start, err := h.reg.PlanStart(ctx, a.ID)
		if err != nil || start == nil {
			errs = append(errs, err)
			continue
		}
		since := now.Add(-chargeLookback)
		if start.After(since) {
			since = *start
		}
		for _, slug := range a.Apps {
			st, err := h.reg.Store(ctx, slug)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", slug, err))
				continue
			}
			costs, err := st.CostsSince(ctx, since)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", slug, err))
				continue
			}
			for _, c := range costs {
				micros := int64(math.Round(c.USD * tenant.Micros))
				kind, _, _ := strings.Cut(c.Ref, ":")
				if _, err := h.reg.Spend(ctx, a.ID, "usage:"+slug+":"+c.Ref, slug, micros, kind); err != nil {
					errs = append(errs, fmt.Errorf("%s %s: %w", slug, c.Ref, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// planEvent applies a verified Stripe event to the plan: subscriptions
// starting and changing, paid periods' credit, and top-ups.
func (h *hub) planEvent(ctx context.Context, ev billing.Event) error {
	switch ev.Type {
	case "checkout.session.completed":
		var s billing.Session
		if err := json.Unmarshal(ev.Object, &s); err != nil {
			return err
		}
		a, err := h.reg.AccountByCustomer(ctx, s.Customer)
		if errors.Is(err, db.ErrNotFound) {
			slog.Warn("checkout for unknown customer", "customer", s.Customer, "session", s.ID)
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case s.Mode == "subscription":
			// The paid invoice grants the credit; this records the subscription.
			status := "past_due"
			if s.PaymentStatus == "paid" {
				status = "active"
			}
			if err := h.reg.SetPlan(ctx, a.ID, status, s.Subscription, nil); err != nil {
				return err
			}
			if s.PaymentStatus == "paid" {
				h.paidApps(ctx, a)
			}
		case s.Mode == "payment" && s.Metadata["kind"] == "topup" && s.PaymentStatus == "paid":
			ok, err := h.reg.TopUp(ctx, a.ID, "topup:"+s.ID, s.AmountTotal*(tenant.Micros/100), "top-up")
			if err != nil {
				return err
			}
			if ok {
				slog.Info("top-up", "account", a.ID, "cents", s.AmountTotal)
				h.releaseHeld(ctx, a)
			}
		}
	case "invoice.paid", "invoice.payment_failed":
		inv, err := billing.ParseInvoice(ev.Object)
		if err != nil || inv.Subscription == "" {
			return err
		}
		a, err := h.reg.AccountByCustomer(ctx, inv.Customer)
		if errors.Is(err, db.ErrNotFound) {
			slog.Warn("plan invoice for unknown customer", "customer", inv.Customer, "invoice", inv.ID)
			return nil
		}
		if err != nil {
			return err
		}
		if ev.Type == "invoice.payment_failed" {
			return h.reg.SetPlan(ctx, a.ID, "past_due", inv.Subscription, nil)
		}
		p, err := h.reg.PlanSettings(ctx)
		if err != nil {
			return err
		}
		ok, err := h.reg.Grant(ctx, a.ID, "grant:"+inv.ID, int64(math.Round(p.IncludedUSD*tenant.Micros)), inv.PeriodEnd)
		if err != nil {
			return err
		}
		if err := h.reg.SetPlan(ctx, a.ID, "active", inv.Subscription, nil); err != nil {
			return err
		}
		if ok {
			slog.Info("plan period paid", "account", a.ID, "invoice", inv.ID)
			h.paidApps(ctx, a)
			h.releaseHeld(ctx, a)
		}
	case "customer.subscription.updated", "customer.subscription.deleted":
		var s billing.Subscription
		if err := json.Unmarshal(ev.Object, &s); err != nil {
			return err
		}
		a, err := h.reg.AccountByCustomer(ctx, s.Customer)
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// Only the account's current subscription moves it.
		if a.StripeSubscription != "" && a.StripeSubscription != s.ID {
			return nil
		}
		status := billing.PlanStatus(s.Status)
		if ev.Type == "customer.subscription.deleted" {
			status = "canceled"
		}
		if status == "" {
			return nil
		}
		return h.reg.SetPlan(ctx, a.ID, status, s.ID, nil)
	}
	return nil
}

// paidApps moves an account's apps waiting for payment along: provisioned
// at once with auto-approve, else a platform admin hears one is paid for.
func (h *hub) paidApps(ctx context.Context, a tenant.Account) {
	p, err := h.reg.PlanSettings(ctx)
	if err != nil {
		slog.Error("plan settings", "err", err)
		return
	}
	for _, slug := range a.Apps {
		t, err := h.reg.Tenant(ctx, slug)
		if err != nil || t.Status != "pending" {
			continue
		}
		name := cmp.Or(t.Name, slug)
		if !p.AutoApprove {
			h.pushOnce(ctx, "app-paid-"+slug, "Paid app to approve: "+name,
				a.Label()+" subscribed for "+slug+"; approve it to provision "+h.appURL(slug)+".",
				strings.TrimRight(h.cfg.BaseURL, "/")+"/admin")
			continue
		}
		if ok, err := h.reg.Approve(ctx, slug); err != nil || !ok {
			continue
		}
		if err := h.provision(ctx, slug, "create"); err != nil {
			h.reg.SetStatus(ctx, slug, "failed", "provisioning didn't start: "+err.Error())
			continue
		}
		h.pushOnce(ctx, "app-paid-"+slug, "New paid app: "+name, a.Label()+" subscribed; provisioning "+h.appURL(slug)+".",
			strings.TrimRight(h.cfg.BaseURL, "/")+"/"+slug+"/")
		h.mailApproved(ctx, t)
	}
}

// releaseHeld nudges an account's apps' gates: new credit may release work.
func (h *hub) releaseHeld(ctx context.Context, a tenant.Account) {
	for _, slug := range a.Apps {
		h.mu.Lock()
		rt := h.tenants[slug]
		h.mu.Unlock()
		if rt != nil {
			rt.gate.Activity()
		}
	}
}

// ensureCustomer makes the account's Stripe customer on first use.
func (h *hub) ensureCustomer(ctx context.Context, a *tenant.Account) error {
	if a.StripeCustomer != "" {
		return nil
	}
	c, err := h.billing.stripe.Customer(ctx, h.billing.label+"-customer-"+strconv.Itoa(a.ID), a.Label(), a.Email)
	if err != nil {
		return err
	}
	a.StripeCustomer = c
	return h.reg.SetStripeCustomer(ctx, a.ID, c)
}

// myAccount is the signed-in payer's personal account.
func (h *hub) myAccount(r *http.Request) (tenant.Account, error) {
	return h.reg.AccountFor(r.Context(), h.auth.SignedIn(r))
}

// payerApp is one of the payer's apps on /billing.
type payerApp struct {
	tenant.Tenant
	AppURL string
}

func (h *hub) payerPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := h.planOn(ctx)
	data := map[string]any{"Plan": p, "TopUps": topUps}
	a, err := h.myAccount(r)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		h.fail(w, "payer account", err)
		return
	}
	if err == nil {
		data["Account"] = a
		var apps []payerApp
		for _, slug := range a.Apps {
			if t, err := h.reg.Tenant(ctx, slug); err == nil {
				apps = append(apps, payerApp{Tenant: t, AppURL: h.appURL(slug)})
			}
		}
		data["Apps"] = apps
		credits, err := h.reg.Credits(ctx, a.ID, 50)
		if err != nil {
			h.fail(w, "credits", err)
			return
		}
		data["Credits"] = credits
	}
	h.render(w, r, "plan", "Billing", data)
}

// returnURL is a /billing URL on this hub for Stripe to send the payer back to.
func (h *hub) returnURL(flash string) string {
	u := strings.TrimRight(h.cfg.BaseURL, "/") + "/billing"
	if flash != "" {
		u += "?flash=" + url.QueryEscape(flash)
	}
	return u
}

func (h *hub) subscribe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, on := h.planOn(ctx)
	if !on {
		payerBack(w, r, "The plan isn't offered right now")
		return
	}
	a, err := h.myAccount(r)
	if err != nil {
		payerBack(w, r, "Make an app first: the plan pays for it")
		return
	}
	if a.PlanStatus == "active" || a.PlanStatus == "past_due" {
		payerBack(w, r, "You're already on the plan")
		return
	}
	if err := h.ensureCustomer(ctx, &a); err != nil {
		slog.Error("stripe customer", "account", a.ID, "err", err)
		payerBack(w, r, "Couldn't start checkout: "+err.Error())
		return
	}
	u, err := h.billing.stripe.CheckoutURL(ctx, "", billing.Checkout{
		Subscription: true, Customer: a.StripeCustomer, Cents: int64(math.Round(p.PriceUSD * 100)),
		Name:    h.host + " app plan (includes $" + strconv.FormatFloat(p.IncludedUSD, 'f', 2, 64) + " agent credit a month)",
		Success: h.returnURL("Thanks: you're subscribed. Your app sets up once the payment clears."),
		Cancel:  h.returnURL(""), Metadata: map[string]string{"account": strconv.Itoa(a.ID), "kind": "plan"},
	})
	if err != nil {
		slog.Error("checkout", "account", a.ID, "err", err)
		payerBack(w, r, "Couldn't start checkout: "+err.Error())
		return
	}
	http.Redirect(w, r, u, http.StatusSeeOther)
}

func (h *hub) topUp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	usd, _ := strconv.Atoi(r.FormValue("usd"))
	if !slices.Contains(topUps, usd) {
		payerBack(w, r, "Pick one of the amounts")
		return
	}
	a, err := h.myAccount(r)
	if err != nil || !a.OnPlan() || a.PlanStatus == "canceled" {
		payerBack(w, r, "Top-ups are for apps on the plan: subscribe first")
		return
	}
	if err := h.ensureCustomer(ctx, &a); err != nil {
		payerBack(w, r, "Couldn't start checkout: "+err.Error())
		return
	}
	u, err := h.billing.stripe.CheckoutURL(ctx, "", billing.Checkout{
		Customer: a.StripeCustomer, Cents: int64(usd) * 100, Name: fmt.Sprintf("$%d agent credit on %s", usd, h.host),
		Success: h.returnURL(fmt.Sprintf("Thanks: $%d of credit is added once the payment clears.", usd)),
		Cancel:  h.returnURL(""), Metadata: map[string]string{"account": strconv.Itoa(a.ID), "kind": "topup"},
	})
	if err != nil {
		slog.Error("checkout", "account", a.ID, "err", err)
		payerBack(w, r, "Couldn't start checkout: "+err.Error())
		return
	}
	http.Redirect(w, r, u, http.StatusSeeOther)
}

func (h *hub) portal(w http.ResponseWriter, r *http.Request) {
	a, err := h.myAccount(r)
	if err != nil || a.StripeCustomer == "" {
		payerBack(w, r, "Nothing to manage yet")
		return
	}
	u, err := h.billing.stripe.PortalURL(r.Context(), a.StripeCustomer, h.returnURL(""))
	if err != nil {
		slog.Error("portal", "account", a.ID, "err", err)
		payerBack(w, r, "Couldn't open card and invoices: "+err.Error())
		return
	}
	http.Redirect(w, r, u, http.StatusSeeOther)
}

// setListing puts one of the payer's apps in the directory, or takes it out.
func (h *hub) setListing(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	a, err := h.myAccount(r)
	if err != nil || !slices.Contains(a.Apps, slug) {
		http.Error(w, "not your app", http.StatusForbidden)
		return
	}
	listed := r.FormValue("listed") == "on"
	if listed && a.PlanStatus != "active" && a.PlanStatus != "past_due" {
		payerBack(w, r, "The directory comes with the plan: subscribe first")
		return
	}
	if err := h.reg.SetListing(r.Context(), slug, listed, r.FormValue("blurb")); err != nil {
		payerBack(w, r, err.Error())
		return
	}
	msg := slug + " is out of the directory"
	if listed {
		msg = slug + " is in the directory once it's live"
	}
	payerBack(w, r, msg)
}

func (h *hub) setPlanTerms(w http.ResponseWriter, r *http.Request) {
	price, err1 := optAmount(r.FormValue("price"))
	included, err2 := optAmount(r.FormValue("included"))
	if err1 != nil || err2 != nil || price == nil || included == nil {
		billingBack(w, r, "Enter the plan's monthly price and included credit ($), 0 or more")
		return
	}
	p := tenant.PlanSettings{PriceUSD: *price, IncludedUSD: *included, AutoApprove: r.FormValue("auto") == "on"}
	if err := h.reg.SetPlanSettings(r.Context(), p); err != nil {
		h.fail(w, "plan terms", err)
		return
	}
	if !p.On() {
		billingBack(w, r, "The plan is off: New app is for creators only")
		return
	}
	billingBack(w, r, fmt.Sprintf("Plan: $%.2f a month with $%.2f credit; anyone signed in may make an app and subscribe", p.PriceUSD, p.IncludedUSD))
}

// adjustCredit adds or removes prepaid credit by hand: a refund, a goodwill
// credit, a correction.
func (h *hub) adjustCredit(w http.ResponseWriter, r *http.Request) {
	a, ok := h.accountOf(w, r)
	if !ok {
		return
	}
	usd, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(r.FormValue("usd")), "$"), 64)
	if err != nil || usd == 0 || math.Abs(usd) > 10000 {
		billingBack(w, r, "Enter a dollar amount, negative to remove credit")
		return
	}
	note := cmp.Or(strings.TrimSpace(r.FormValue("note")), "adjustment")
	ref := fmt.Sprintf("adjust:%d:%d", a.ID, time.Now().UnixNano())
	if _, err := h.reg.Adjust(r.Context(), a.ID, ref, int64(math.Round(usd*tenant.Micros)), note); err != nil {
		h.fail(w, "adjust credit", err)
		return
	}
	h.releaseHeld(r.Context(), a)
	billingBack(w, r, fmt.Sprintf("%s: %+.2f credit (%s)", a.Label(), usd, note))
}

// directoryApp is one app in the directory.
type directoryApp struct {
	tenant.Tenant
	AppURL, AppHost string
}

// directory is the public app directory: no sign-in needed.
func (h *hub) directory(w http.ResponseWriter, r *http.Request) {
	list, err := h.reg.Directory(r.Context())
	if err != nil {
		h.fail(w, "directory", err)
		return
	}
	apps := make([]directoryApp, 0, len(list))
	for _, t := range list {
		u := h.appURL(t.Slug)
		apps = append(apps, directoryApp{Tenant: t, AppURL: u, AppHost: strings.TrimPrefix(u, "https://")})
	}
	p, on := h.planOn(r.Context())
	h.render(w, r, "directory", "Apps built here", map[string]any{"Apps": apps, "Plan": p, "PlanOn": on})
}

func (h *hub) delist(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	t, err := h.reg.Tenant(r.Context(), slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := h.reg.SetListing(r.Context(), slug, false, t.Blurb); err != nil {
		h.fail(w, "delist", err)
		return
	}
	http.Redirect(w, r, "/apps?flash="+url.QueryEscape("Took "+slug+" out of the directory"), http.StatusSeeOther)
}
