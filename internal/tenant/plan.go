package tenant

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nkirsch/auto-builder/internal/db"
)

// Micros per dollar: credit is kept in millionths of a dollar, so a chat
// message's fraction of a cent still counts.
const Micros = 1_000_000

// PlanSettings are the paid plan's terms (TENANCY.md "Plan").
type PlanSettings struct {
	PriceUSD    float64 // 0: no plan
	IncludedUSD float64 // agent credit each paid month
	AutoApprove bool    // a paid app provisions without a platform admin
}

// On reports whether the hub sells the plan.
func (p PlanSettings) On() bool { return p.PriceUSD > 0 }

func (r *Registry) PlanSettings(ctx context.Context) (PlanSettings, error) {
	var p PlanSettings
	err := r.Control.QueryRow(ctx, `SELECT plan_usd::float8, included_usd::float8, auto_approve FROM settings`).
		Scan(&p.PriceUSD, &p.IncludedUSD, &p.AutoApprove)
	return p, err
}

func (r *Registry) SetPlanSettings(ctx context.Context, p PlanSettings) error {
	if p.PriceUSD < 0 || p.IncludedUSD < 0 {
		return errors.New("amounts must be 0 or more")
	}
	_, err := r.Control.Exec(ctx, `UPDATE settings SET plan_usd = $1, included_usd = $2, auto_approve = $3`,
		p.PriceUSD, p.IncludedUSD, p.AutoApprove)
	return err
}

// AccountFor returns identity's personal account, or db.ErrNotFound.
func (r *Registry) AccountFor(ctx context.Context, identity string) (Account, error) {
	return scanAccount(r.Control.QueryRow(ctx, `SELECT `+accountCols+` FROM billing_accounts a WHERE a.identity = $1`,
		normIdentity(identity)))
}

// AccountByCustomer returns the account with a Stripe customer, or db.ErrNotFound.
func (r *Registry) AccountByCustomer(ctx context.Context, customer string) (Account, error) {
	if customer == "" {
		return Account{}, db.ErrNotFound
	}
	return scanAccount(r.Control.QueryRow(ctx, `SELECT `+accountCols+` FROM billing_accounts a WHERE a.stripe_customer = $1`, customer))
}

// SetPlan records an account's subscription state; a blank subscription or
// nil renewal keeps the stored one.
func (r *Registry) SetPlan(ctx context.Context, id int, status, subscription string, renews *time.Time) error {
	tag, err := r.Control.Exec(ctx, `UPDATE billing_accounts SET plan_status = $2,
			stripe_subscription = coalesce(nullif($3, ''), stripe_subscription),
			plan_renews_at = coalesce($4, plan_renews_at)
		WHERE id = $1`, id, status, subscription, renews)
	if err == nil && tag.RowsAffected() == 0 {
		err = db.ErrNotFound
	}
	return err
}

// Grant starts a paid period: the included credit becomes micros (what was
// left of the last period's lapses) and the plan is active. ref (the paid
// invoice) makes a retry a no-op; it reports whether this call applied it.
func (r *Registry) Grant(ctx context.Context, id int, ref string, micros int64, renews *time.Time) (bool, error) {
	return r.inTx(ctx, func(tx pgx.Tx) (bool, error) {
		var applied bool
		err := tx.QueryRow(ctx, `WITH ins AS (
				INSERT INTO credits (account, kind, ref, included_micros, note) VALUES ($1, 'grant', $2, $3, 'included credit')
				ON CONFLICT (ref) DO NOTHING RETURNING 1)
			SELECT EXISTS (SELECT 1 FROM ins)`, id, ref, micros).Scan(&applied)
		if err != nil || !applied {
			return false, err
		}
		_, err = tx.Exec(ctx, `UPDATE billing_accounts SET included_micros = $2, plan_status = 'active',
			plan_renews_at = coalesce($3, plan_renews_at) WHERE id = $1`, id, micros, renews)
		return err == nil, err
	})
}

// TopUp adds prepaid credit once per ref (the Checkout session).
func (r *Registry) TopUp(ctx context.Context, id int, ref string, micros int64, note string) (bool, error) {
	tag, err := r.Control.Exec(ctx, `INSERT INTO credits (account, kind, ref, balance_micros, note)
		VALUES ($1, 'topup', $2, $3, $4) ON CONFLICT (ref) DO NOTHING`, id, ref, micros, note)
	return err == nil && tag.RowsAffected() == 1, err
}

// Adjust adds (or, negative, removes) prepaid credit by hand.
func (r *Registry) Adjust(ctx context.Context, id int, ref string, micros int64, note string) (bool, error) {
	tag, err := r.Control.Exec(ctx, `INSERT INTO credits (account, kind, ref, balance_micros, note)
		VALUES ($1, 'adjust', $2, $3, $4) ON CONFLICT (ref) DO NOTHING`, id, ref, micros, note)
	return err == nil && tag.RowsAffected() == 1, err
}

// Spend charges one cost once per ref: from the period's included credit
// first, the rest from the prepaid balance, which may go below zero by the
// last run's overshoot.
func (r *Registry) Spend(ctx context.Context, id int, ref, slug string, micros int64, note string) (bool, error) {
	if micros <= 0 {
		return false, nil
	}
	return r.inTx(ctx, func(tx pgx.Tx) (bool, error) {
		var included int64
		if err := tx.QueryRow(ctx, `SELECT included_micros FROM billing_accounts WHERE id = $1 FOR UPDATE`, id).
			Scan(&included); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, db.ErrNotFound
			}
			return false, err
		}
		fromIncluded := min(included, micros)
		tag, err := tx.Exec(ctx, `INSERT INTO credits (account, kind, ref, balance_micros, included_micros, tenant, note)
			VALUES ($1, 'usage', $2, $3, $4, $5, $6) ON CONFLICT (ref) DO NOTHING`,
			id, ref, -(micros - fromIncluded), -fromIncluded, slug, note)
		if err != nil || tag.RowsAffected() == 0 {
			return false, err
		}
		_, err = tx.Exec(ctx, `UPDATE billing_accounts SET included_micros = included_micros - $2 WHERE id = $1`, id, fromIncluded)
		return err == nil, err
	})
}

func (r *Registry) inTx(ctx context.Context, f func(pgx.Tx) (bool, error)) (bool, error) {
	tx, err := r.Control.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	ok, err := f(tx)
	if err != nil {
		return false, err
	}
	return ok, tx.Commit(ctx)
}

// Credit is one row of an account's credit history.
type Credit struct {
	Kind, Ref, Tenant, Note       string
	BalanceMicros, IncludedMicros int64
	At                            time.Time
}

// Credits lists an account's newest credit movements.
func (r *Registry) Credits(ctx context.Context, id, limit int) ([]Credit, error) {
	rows, err := r.Control.Query(ctx, `SELECT kind, ref, tenant, note, balance_micros, included_micros, at
		FROM credits WHERE account = $1 ORDER BY at DESC, id DESC LIMIT $2`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Credit
	for rows.Next() {
		var c Credit
		if err := rows.Scan(&c.Kind, &c.Ref, &c.Tenant, &c.Note, &c.BalanceMicros, &c.IncludedMicros, &c.At); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// maxBlurb bounds a directory blurb.
const maxBlurb = 200

// SetListing puts an app in the directory or takes it out.
func (r *Registry) SetListing(ctx context.Context, slug string, listed bool, blurb string) error {
	blurb = strings.Join(strings.Fields(blurb), " ")
	if len([]rune(blurb)) > maxBlurb {
		return errors.New("keep the blurb to 200 characters")
	}
	tag, err := r.Control.Exec(ctx, `UPDATE tenants SET listed = $2, blurb = $3 WHERE slug = $1`, slug, listed, blurb)
	if err == nil && tag.RowsAffected() == 0 {
		err = db.ErrNotFound
	}
	return err
}

// Directory lists the apps in the public directory: listed, ready, and not
// on a canceled plan.
func (r *Registry) Directory(ctx context.Context) ([]Tenant, error) {
	rows, err := r.Control.Query(ctx, `SELECT `+tenantCols+` FROM tenants
		WHERE listed AND status = 'ready' AND NOT EXISTS (
			SELECT 1 FROM billing_accounts a WHERE a.id = tenants.billing_account AND a.plan_status = 'canceled')
		ORDER BY lower(coalesce(nullif(name, ''), slug))`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tenant
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PlanStart is when an account's first paid period began, or nil: costs
// from before it aren't charged to its credit.
func (r *Registry) PlanStart(ctx context.Context, id int) (*time.Time, error) {
	var at *time.Time
	err := r.Control.QueryRow(ctx, `SELECT min(at) FROM credits WHERE account = $1 AND kind = 'grant'`, id).Scan(&at)
	return at, err
}
