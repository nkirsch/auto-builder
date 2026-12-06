// Package tenant is multi-tenant mode's registry (TENANCY.md): the control
// schema and one lazily opened pool per tenant schema t_<slug>.
package tenant

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nkirsch/auto-builder/internal/db"
)

//go:embed migrations/*.sql
var migrations embed.FS

// ControlSchema holds the tables shared by all tenants.
const ControlSchema = "control"

var (
	slugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}[a-z0-9]$`)
	repoRE = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
	// reserved are hub paths a slug would shadow, and hub, the hub's own
	// host. www is free: the hub is the apex, so www.<domain> can be an app.
	reserved = []string{"api", "auth", "oauth", "admin", "mcp", "static", "health", "x", "new", "hub", "iterate", "visitors",
		// names an app could pass off as the platform's own: infrastructure,
		// environments, branches, mail and DNS hosts, and account pages
		"prod", "production", "staging", "stage", "dev", "test", "master", "main",
		"ns", "ns1", "ns2", "ns3", "ns4", "dns", "mail", "email", "smtp", "imap", "pop", "mx", "ftp",
		"cdn", "assets", "status", "root", "system", "internal",
		"login", "signin", "signup", "account", "accounts", "billing", "security", "support", "help", "docs"}
)

// ValidSlug reports why slug can't name a tenant, or nil.
func ValidSlug(slug string) error {
	if !slugRE.MatchString(slug) {
		return fmt.Errorf("slug %q: 2–21 of a-z, 0-9 and -, starting with a letter and not ending with -", slug)
	}
	if slices.Contains(reserved, slug) {
		return fmt.Errorf("slug %q is reserved", slug)
	}
	return nil
}

// WellFormed reports whether slug could name an existing tenant: the slug
// syntax only, since a tenant may hold a slug reserved after it was created.
func WellFormed(slug string) bool { return slugRE.MatchString(slug) }

// Schema is the Postgres schema holding a tenant's board.
func Schema(slug string) string { return "t_" + strings.ReplaceAll(slug, "-", "_") }

// Tenant is one app: a repo, its board and its deployment.
type Tenant struct {
	Slug, Name, Repo, Status, CreatedBy string
	CreatedAt                           time.Time
	ProvisionedAt                       *time.Time
	Error                               string
	// Existing is a repo that deploys itself: never provisioned, ready from the start.
	Existing bool
	// RepoCreated means the provisioner made the repo, or took it empty.
	RepoCreated bool
	// Steps is the last provisioning's progress, in ProvisionSteps order.
	Steps []Step
	// BillingAccount pays for it; 0 for not billed.
	BillingAccount int
}

// Step is one provisioning step's state: pending, running, done or failed.
type Step struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// ProvisionSteps are the steps of creating an app, in order; the provision
// job reports each one, and the hub's tick the last.
var ProvisionSteps = []string{
	"Job queued", "Job started", "Repo", "Accounts", "Image repo and service",
	"Domain mapping", "Request log view", "DNS record", "Deploy access", "App code",
	"DNS and certificate",
}

// Live reports whether t's repo and service exist, so its board runs:
// ready, or securing (provisioned, waiting on its domain and certificate).
func (t Tenant) Live() bool { return t.Status == "ready" || t.Status == "securing" }

// Settings are the limits across all tenants.
type Settings struct {
	SpendLimit float64
	MaxRuns    int
}

// Registry holds one pool shared by the control schema and every tenant
// schema, each queried through a db.Schema.
type Registry struct {
	pool    *pgxpool.Pool
	Control *db.Schema

	mu     sync.Mutex
	stores map[string]*storeSlot
}

// storeSlot opens one tenant's store once; its lock keeps other tenants' opens concurrent.
type storeSlot struct {
	mu    sync.Mutex
	store *db.Store
}

// poolConns caps the shared pool: the control schema and every tenant together.
const poolConns = 6

// Open connects and applies the control migrations.
func Open(ctx context.Context, url string) (*Registry, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = poolConns
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	r := &Registry{pool: pool, stores: map[string]*storeSlot{}}
	if r.Control, err = r.schema(ctx, ControlSchema); err != nil {
		pool.Close()
		return nil, err
	}
	if err := db.MigrateFS(ctx, r.Control, migrations, "migrations"); err != nil {
		pool.Close()
		return nil, fmt.Errorf("control: %w", err)
	}
	return r, nil
}

// Close closes the pool.
func (r *Registry) Close() { r.pool.Close() }

// schema creates schema if needed and returns it on the shared pool.
func (r *Registry) schema(ctx context.Context, schema string) (*db.Schema, error) {
	if _, err := r.pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{schema}.Sanitize()); err != nil {
		return nil, fmt.Errorf("schema %s: %w", schema, err)
	}
	return db.NewSchema(r.pool, schema), nil
}

// Store returns the board store for a registered tenant, migrating its
// schema on first use.
func (r *Registry) Store(ctx context.Context, slug string) (*db.Store, error) {
	r.mu.Lock()
	slot, ok := r.stores[slug]
	if !ok {
		slot = &storeSlot{}
		r.stores[slug] = slot
	}
	r.mu.Unlock()
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.store != nil {
		return slot.store, nil
	}
	if _, err := r.Tenant(ctx, slug); err != nil {
		return nil, err
	}
	sc, err := r.schema(ctx, Schema(slug))
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(ctx, sc); err != nil {
		return nil, fmt.Errorf("tenant %s: %w", slug, err)
	}
	slot.store = &db.Store{Pool: sc}
	return slot.store, nil
}

// Create registers a tenant as provisioning (pending when t.Status says so),
// or an existing one as ready, and migrates its schema.
func (r *Registry) Create(ctx context.Context, t Tenant) error {
	if err := ValidSlug(t.Slug); err != nil {
		return err
	}
	if !repoRE.MatchString(t.Repo) {
		return fmt.Errorf("repo %q: want owner/name", t.Repo)
	}
	if strings.TrimSpace(t.Name) == "" {
		t.Name = t.Slug
	}
	if _, err := r.Control.Exec(ctx,
		`INSERT INTO tenants (slug, name, repo, created_by, existing, status, provisioned_at)
		VALUES ($1, $2, $3, $4, $5, CASE WHEN $5 THEN 'ready' WHEN $6 THEN 'pending' ELSE 'provisioning' END, CASE WHEN $5 THEN now() END)`,
		t.Slug, strings.TrimSpace(t.Name), t.Repo, t.CreatedBy, t.Existing, t.Status == "pending"); err != nil {
		return err
	}
	_, err := r.Store(ctx, t.Slug)
	return err
}

const tenantCols = `slug, name, repo, status, created_by, created_at, provisioned_at, error, existing, steps, coalesce(billing_account, 0), repo_created`

func scanTenant(row pgx.Row) (Tenant, error) {
	var t Tenant
	err := row.Scan(&t.Slug, &t.Name, &t.Repo, &t.Status, &t.CreatedBy, &t.CreatedAt, &t.ProvisionedAt, &t.Error, &t.Existing, &t.Steps, &t.BillingAccount, &t.RepoCreated)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, db.ErrNotFound
	}
	return t, err
}

// Tenant returns one tenant, or db.ErrNotFound.
func (r *Registry) Tenant(ctx context.Context, slug string) (Tenant, error) {
	return scanTenant(r.Control.QueryRow(ctx, `SELECT `+tenantCols+` FROM tenants WHERE slug = $1`, slug))
}

// Tenants lists every tenant by slug.
func (r *Registry) Tenants(ctx context.Context) ([]Tenant, error) {
	rows, err := r.Control.Query(ctx, `SELECT `+tenantCols+` FROM tenants ORDER BY slug`)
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

// SetRepoCreated records that the provisioner made slug's repo.
func (r *Registry) SetRepoCreated(ctx context.Context, slug string) error {
	_, err := r.Control.Exec(ctx, `UPDATE tenants SET repo_created = true WHERE slug = $1`, slug)
	return err
}

// provisionStale is how long a queued request waits for a job before it's
// dropped: one whose job never started mustn't run on a later start.
const provisionStale = time.Hour

// RequestProvision queues action (create, sync, delete; upstream with no slug)
// for the provision job, which the caller then starts.
func (r *Registry) RequestProvision(ctx context.Context, slug, action string) error {
	_, err := r.Control.Exec(ctx, `INSERT INTO provision_requests (tenant, action) VALUES ($1, $2)`, slug, action)
	return err
}

// ClaimProvision takes the oldest queued request, or db.ErrNotFound.
func (r *Registry) ClaimProvision(ctx context.Context) (slug, action string, err error) {
	err = r.Control.QueryRow(ctx, `UPDATE provision_requests SET claimed_at = now() WHERE id = (
			SELECT id FROM provision_requests WHERE claimed_at IS NULL AND requested_at > $1
			ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING tenant, action`, time.Now().Add(-provisionStale)).Scan(&slug, &action)
	if errors.Is(err, pgx.ErrNoRows) {
		err = db.ErrNotFound
	}
	return slug, action, err
}

// SetStatus records the provisioner's result; ready stamps provisioned_at.
func (r *Registry) SetStatus(ctx context.Context, slug, status, errText string) error {
	tag, err := r.Control.Exec(ctx, `UPDATE tenants SET status = $2, error = $3,
		provisioned_at = CASE WHEN $2 = 'ready' THEN now() ELSE provisioned_at END
		WHERE slug = $1`, slug, status, errText)
	if err == nil && tag.RowsAffected() == 0 {
		return db.ErrNotFound
	}
	return err
}

// Approve moves a pending tenant to provisioning; false when it wasn't pending,
// so two approvals don't start two jobs.
func (r *Registry) Approve(ctx context.Context, slug string) (bool, error) {
	tag, err := r.Control.Exec(ctx, `UPDATE tenants SET status = 'provisioning', error = '' WHERE slug = $1 AND status = 'pending'`, slug)
	return err == nil && tag.RowsAffected() == 1, err
}

// StartSteps resets slug's progress to ProvisionSteps, all pending but the
// first, done: the provision job is queued.
func (r *Registry) StartSteps(ctx context.Context, slug string) error {
	steps := make([]Step, len(ProvisionSteps))
	for i, name := range ProvisionSteps {
		steps[i] = Step{Name: name, State: "pending"}
	}
	steps[0].State = "done"
	tag, err := r.Control.Exec(ctx, `UPDATE tenants SET steps = $2 WHERE slug = $1`, slug, steps)
	if err == nil && tag.RowsAffected() == 0 {
		return db.ErrNotFound
	}
	return err
}

// SetStep records one step's state; a step not in slug's progress is ignored.
func (r *Registry) SetStep(ctx context.Context, slug, name, state, errText string) error {
	_, err := r.Control.Exec(ctx, `UPDATE tenants SET steps = coalesce((
		SELECT jsonb_agg(CASE WHEN e->>'name' = $2 THEN jsonb_strip_nulls(jsonb_build_object(
			'name', $2::text, 'state', $3::text, 'error', nullif($4::text, ''))) ELSE e END ORDER BY i)
		FROM jsonb_array_elements(steps) WITH ORDINALITY AS s(e, i)), '[]')
		WHERE slug = $1`, slug, name, state, errText)
	return err
}

// Admin is a platform admin: they may create tenants and see them all.
type Admin struct{ Login, Email string }

// PlatformAdmin finds the admin whose login or email is identity, or db.ErrNotFound.
func (r *Registry) PlatformAdmin(ctx context.Context, identity string) (Admin, error) {
	var a Admin
	err := r.Control.QueryRow(ctx, `SELECT login, coalesce(email, '') FROM platform_admins
		WHERE login = $1 OR lower(email) = lower($1)`, identity).Scan(&a.Login, &a.Email)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, db.ErrNotFound
	}
	return a, err
}

// PlatformAdmins lists every platform admin by login.
func (r *Registry) PlatformAdmins(ctx context.Context) ([]Admin, error) {
	rows, err := r.Control.Query(ctx, `SELECT login, coalesce(email, '') FROM platform_admins ORDER BY login`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Admin
	for rows.Next() {
		var a Admin
		if err := rows.Scan(&a.Login, &a.Email); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AddPlatformAdmin makes login a platform admin, setting email when given.
func (r *Registry) AddPlatformAdmin(ctx context.Context, login, email string) error {
	_, err := r.Control.Exec(ctx, `INSERT INTO platform_admins (login, email) VALUES ($1, nullif(lower($2), ''))
		ON CONFLICT (login) DO UPDATE SET email = coalesce(EXCLUDED.email, platform_admins.email)`,
		strings.TrimSpace(login), strings.TrimSpace(email))
	return err
}

// RemovePlatformAdmin drops login from the platform admins.
func (r *Registry) RemovePlatformAdmin(ctx context.Context, login string) error {
	tag, err := r.Control.Exec(ctx, `DELETE FROM platform_admins WHERE login = $1`, login)
	if err == nil && tag.RowsAffected() == 0 {
		return db.ErrNotFound
	}
	return err
}

// normIdentity lower-cases an address; GitHub logins keep their case.
func normIdentity(identity string) string {
	identity = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(identity), "@"))
	if strings.Contains(identity, "@") {
		return strings.ToLower(identity)
	}
	return identity
}

// Creators lists who may create an app of their own.
func (r *Registry) Creators(ctx context.Context) ([]string, error) {
	rows, err := r.Control.Query(ctx, `SELECT identity FROM creators ORDER BY identity`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// AddCreator lets identity (a GitHub login or Google address) create one app.
func (r *Registry) AddCreator(ctx context.Context, identity, by string) error {
	if identity = normIdentity(identity); identity == "" {
		return errors.New("enter a GitHub login or an email")
	}
	_, err := r.Control.Exec(ctx, `INSERT INTO creators (identity, added_by) VALUES ($1, $2)
		ON CONFLICT (identity) DO NOTHING`, identity, by)
	return err
}

// RemoveCreator drops identity from the creators; their app stays.
func (r *Registry) RemoveCreator(ctx context.Context, identity string) error {
	tag, err := r.Control.Exec(ctx, `DELETE FROM creators WHERE identity = $1`, normIdentity(identity))
	if err == nil && tag.RowsAffected() == 0 {
		return db.ErrNotFound
	}
	return err
}

// Creator reports whether identity is on the creators list.
func (r *Registry) Creator(ctx context.Context, identity string) (bool, error) {
	var ok bool
	err := r.Control.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM creators WHERE identity = $1)`,
		normIdentity(identity)).Scan(&ok)
	return ok, err
}

// CreatedApp reports whether identity created an app that isn't deleted.
func (r *Registry) CreatedApp(ctx context.Context, identity string) (bool, error) {
	var ok bool
	err := r.Control.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tenants WHERE created_by = $1 AND status <> 'deleted')`,
		normIdentity(identity)).Scan(&ok)
	return ok, err
}

// SetUser records a signed-in identity's profile (auth.Users).
func (r *Registry) SetUser(ctx context.Context, identity, name, avatar string) error {
	_, err := r.Control.Exec(ctx, `INSERT INTO users (identity, name, avatar_url) VALUES ($1, $2, $3)
		ON CONFLICT (identity) DO UPDATE SET name = EXCLUDED.name, avatar_url = EXCLUDED.avatar_url, last_seen = now()`,
		identity, name, avatar)
	return err
}

// User returns identity's profile; unknown identities have none.
func (r *Registry) User(ctx context.Context, identity string) (name, avatar string, err error) {
	err = r.Control.QueryRow(ctx, `SELECT name, avatar_url FROM users WHERE identity = $1`, identity).Scan(&name, &avatar)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return name, avatar, err
}

// Names maps every signed-in identity with a name to it; a platform admin's
// login gets the name they signed in with under their address too.
func (r *Registry) Names(ctx context.Context) (map[string]string, error) {
	rows, err := r.Control.Query(ctx, `SELECT identity, name FROM users WHERE name <> ''
		UNION ALL SELECT a.login, u.name FROM platform_admins a JOIN users u ON u.identity = lower(a.email)
		WHERE u.name <> '' AND NOT EXISTS (SELECT 1 FROM users v WHERE v.identity = a.login AND v.name <> '')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var identity, name string
		if err := rows.Scan(&identity, &name); err != nil {
			return nil, err
		}
		names[identity] = name
	}
	return names, rows.Err()
}

// SetMailbox records identity's connected Gmail (auth.Mailboxes).
func (r *Registry) SetMailbox(ctx context.Context, identity, address, token string) error {
	_, err := r.Control.Exec(ctx, `INSERT INTO users (identity, gmail_address, gmail_token) VALUES ($1, $2, $3)
		ON CONFLICT (identity) DO UPDATE SET gmail_address = EXCLUDED.gmail_address, gmail_token = EXCLUDED.gmail_token`,
		identity, address, token)
	return err
}

// Mailbox returns identity's connected Gmail; "" when none.
func (r *Registry) Mailbox(ctx context.Context, identity string) (address, token string, err error) {
	err = r.Control.QueryRow(ctx, `SELECT gmail_address, gmail_token FROM users WHERE identity = $1`,
		identity).Scan(&address, &token)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return address, token, err
}

// Settings returns the limits across all tenants.
func (r *Registry) Settings(ctx context.Context) (Settings, error) {
	var s Settings
	err := r.Control.QueryRow(ctx, `SELECT spend_limit_usd::float8, max_runs FROM settings`).Scan(&s.SpendLimit, &s.MaxRuns)
	return s, err
}

// SetSettings changes the limits across all tenants.
func (r *Registry) SetSettings(ctx context.Context, s Settings) error {
	_, err := r.Control.Exec(ctx, `UPDATE settings SET spend_limit_usd = $1, max_runs = $2`, s.SpendLimit, s.MaxRuns)
	return err
}

// UpstreamSync reports whether the platform repo keeps up with its upstream
// and the upstream PR in flight (0 for none).
func (r *Registry) UpstreamSync(ctx context.Context) (on bool, pr int, err error) {
	err = r.Control.QueryRow(ctx, `SELECT upstream_sync, coalesce(upstream_pr, 0) FROM settings`).Scan(&on, &pr)
	return on, pr, err
}

// SetUpstreamSync turns keeping up with upstream on or off.
func (r *Registry) SetUpstreamSync(ctx context.Context, on bool) error {
	_, err := r.Control.Exec(ctx, `UPDATE settings SET upstream_sync = $1`, on)
	return err
}

// SetUpstreamPR records the upstream PR in flight; 0 clears it.
func (r *Registry) SetUpstreamPR(ctx context.Context, pr int) error {
	_, err := r.Control.Exec(ctx, `UPDATE settings SET upstream_pr = nullif($1, 0)`, pr)
	return err
}

// RecordSignIn, SignIns and PruneSignIns keep every board's sign-in attempts
// in control (db.SignInLog): sessions are hub-wide, membership per board.
func (r *Registry) RecordSignIn(ctx context.Context, s db.SignIn, within time.Duration) error {
	return db.RecordSignIn(ctx, r.Control, s, within)
}

func (r *Registry) SignIns(ctx context.Context, board string, identities []string, only bool, since time.Time) ([]db.SignIn, error) {
	return db.SignIns(ctx, r.Control, board, identities, only, since)
}

// LastSignIn is when someone other than exclude (logins or emails) last
// signed in to board, zero if nobody has.
func (r *Registry) LastSignIn(ctx context.Context, board string, exclude ...string) (time.Time, error) {
	ex := make([]string, len(exclude))
	for i, e := range exclude {
		ex[i] = strings.ToLower(e)
	}
	var at *time.Time
	err := r.Control.QueryRow(ctx, `SELECT max(at) FROM signins WHERE board = $1 AND result = $2
		AND lower(identity) <> ALL($3)`, board, db.SignInOK, ex).Scan(&at)
	if err != nil || at == nil {
		return time.Time{}, err
	}
	return *at, nil
}

func (r *Registry) PruneSignIns(ctx context.Context, before time.Time) error {
	return db.PruneSignIns(ctx, r.Control, before)
}

// BoardAdmins lists the logins and emails of slug's admins, read through the
// control pool so a caller walking every board doesn't open each board's pool.
func (r *Registry) BoardAdmins(ctx context.Context, slug string) ([]string, error) {
	if !WellFormed(slug) {
		return nil, fmt.Errorf("slug %q", slug)
	}
	rows, err := r.Control.Query(ctx, `SELECT login, email FROM `+pgx.Identifier{Schema(slug), "members"}.Sanitize()+` WHERE role = 'admin'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var login, email string
		if err := rows.Scan(&login, &email); err != nil {
			return nil, err
		}
		out = append(out, login)
		if email != "" {
			out = append(out, email)
		}
	}
	return out, rows.Err()
}

// SignInIPs lists the IPs identities signed in from or their sessions used since.
func (r *Registry) SignInIPs(ctx context.Context, identities []string, since time.Time) ([]string, error) {
	ips, err := db.SignInIPs(ctx, r.Control, identities, since)
	if err != nil {
		return nil, err
	}
	seen, err := db.SeenIPs(ctx, r.Control, identities, since)
	return append(ips, seen...), err
}

// RecordSeen, AllSeen and PruneSeen keep the IPs + browsers signed-in
// sessions used; see db.RecordSeen.
func (r *Registry) RecordSeen(ctx context.Context, identity, ip, ua string) error {
	return db.RecordSeen(ctx, r.Control, identity, ip, ua)
}

func (r *Registry) AllSeen(ctx context.Context, since time.Time) ([]db.Seen, error) {
	return db.AllSeen(ctx, r.Control, since)
}

func (r *Registry) PruneSeen(ctx context.Context, before time.Time) error {
	return db.PruneSeen(ctx, r.Control, before)
}

// AllSignIns lists every board's sign-in attempts for platform admins; see db.AllSignIns.
func (r *Registry) AllSignIns(ctx context.Context, board, identity string, since time.Time) ([]db.SignIn, error) {
	return db.AllSignIns(ctx, r.Control, board, identity, since)
}

// SetSpendReport replaces hub's lifetime spend; "" is this hub's own.
func (r *Registry) SetSpendReport(ctx context.Context, hub string, total float64) error {
	_, err := r.Control.Exec(ctx, `INSERT INTO spend_reports (hub, total_usd) VALUES ($1, $2)
		ON CONFLICT (hub) DO UPDATE SET total_usd = EXCLUDED.total_usd, reported_at = now()`, hub, total)
	return err
}

// SpendTotal sums the latest reports; ok is false before the first one.
func (r *Registry) SpendTotal(ctx context.Context) (total float64, ok bool, err error) {
	var n int
	err = r.Control.QueryRow(ctx, `SELECT coalesce(sum(total_usd), 0)::float8, count(*) FROM spend_reports`).Scan(&total, &n)
	return total, n > 0, err
}
