package billing

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"time"
)

// Checkout is a Stripe Checkout page to send a payer to.
type Checkout struct {
	// Subscription bills Cents every month; otherwise it's one payment.
	Subscription    bool
	Customer        string
	Name            string // the product line the payer sees
	Cents           int64
	Success, Cancel string // return URLs
	Metadata        map[string]string
}

// CheckoutURL makes a Checkout session and returns its page. Prices are
// inline (price_data), so the Stripe account needs no products set up.
func (s *Stripe) CheckoutURL(ctx context.Context, idem string, c Checkout) (string, error) {
	f := url.Values{
		"customer":                                      {c.Customer},
		"success_url":                                   {c.Success},
		"cancel_url":                                    {c.Cancel},
		"line_items[0][quantity]":                       {"1"},
		"line_items[0][price_data][currency]":           {"usd"},
		"line_items[0][price_data][unit_amount]":        {strconv.FormatInt(c.Cents, 10)},
		"line_items[0][price_data][product_data][name]": {c.Name},
	}
	if c.Subscription {
		f.Set("mode", "subscription")
		f.Set("line_items[0][price_data][recurring][interval]", "month")
		for k, v := range c.Metadata {
			f.Set("subscription_data[metadata]["+k+"]", v)
		}
	} else {
		f.Set("mode", "payment")
		f.Set("invoice_creation[enabled]", "true") // a receipt for the top-up
	}
	for k, v := range c.Metadata {
		f.Set("metadata["+k+"]", v)
	}
	var out struct{ URL string }
	err := s.call(ctx, "/v1/checkout/sessions", idem, f, &out)
	return out.URL, err
}

// PortalURL opens Stripe's customer portal (card, invoices, cancel) for a
// customer; the portal must be configured once in the Stripe dashboard.
func (s *Stripe) PortalURL(ctx context.Context, customer, returnURL string) (string, error) {
	var out struct{ URL string }
	err := s.call(ctx, "/v1/billing_portal/sessions", "", url.Values{"customer": {customer}, "return_url": {returnURL}}, &out)
	return out.URL, err
}

// Session is what the plan reads from a completed Checkout session.
type Session struct {
	ID            string            `json:"id"`
	Mode          string            `json:"mode"` // subscription or payment
	Customer      string            `json:"customer"`
	Subscription  string            `json:"subscription"`
	PaymentStatus string            `json:"payment_status"`
	AmountTotal   int64             `json:"amount_total"`
	Metadata      map[string]string `json:"metadata"`
}

// PlanInvoice is what the plan reads from a subscription invoice.
type PlanInvoice struct {
	ID           string
	Customer     string
	Subscription string // "" for an invoice that isn't a subscription's
	PeriodEnd    *time.Time
}

// ParseInvoice reads a plan invoice from an event object, under both the
// older (subscription at the top) and newer (parent.subscription_details)
// API shapes.
func ParseInvoice(obj json.RawMessage) (PlanInvoice, error) {
	var v struct {
		ID           string `json:"id"`
		Customer     string `json:"customer"`
		Subscription string `json:"subscription"`
		Parent       struct {
			SubscriptionDetails struct {
				Subscription string `json:"subscription"`
			} `json:"subscription_details"`
		} `json:"parent"`
		Lines struct {
			Data []struct {
				Period struct {
					End int64 `json:"end"`
				} `json:"period"`
			} `json:"data"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(obj, &v); err != nil {
		return PlanInvoice{}, err
	}
	inv := PlanInvoice{ID: v.ID, Customer: v.Customer, Subscription: cmpOr(v.Subscription, v.Parent.SubscriptionDetails.Subscription)}
	for _, l := range v.Lines.Data {
		if l.Period.End > 0 {
			t := time.Unix(l.Period.End, 0).UTC()
			if inv.PeriodEnd == nil || t.After(*inv.PeriodEnd) {
				inv.PeriodEnd = &t
			}
		}
	}
	return inv, nil
}

// Subscription is what the plan reads from a subscription event.
type Subscription struct {
	ID       string `json:"id"`
	Customer string `json:"customer"`
	Status   string `json:"status"`
}

// PlanStatus maps a Stripe subscription status to the account's plan status.
func PlanStatus(stripeStatus string) string {
	switch stripeStatus {
	case "active", "trialing":
		return "active"
	case "past_due", "unpaid", "incomplete":
		return "past_due"
	case "canceled", "incomplete_expired", "paused":
		return "canceled"
	}
	return ""
}
