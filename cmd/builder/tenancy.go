package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nkirsch/auto-builder/internal/auth"
	"github.com/nkirsch/auto-builder/internal/board"
	"github.com/nkirsch/auto-builder/internal/chat"
	"github.com/nkirsch/auto-builder/internal/db"
	"github.com/nkirsch/auto-builder/internal/gate"
	"github.com/nkirsch/auto-builder/internal/github"
	"github.com/nkirsch/auto-builder/internal/mcp"
	"github.com/nkirsch/auto-builder/internal/notify"
	"github.com/nkirsch/auto-builder/internal/store"
	"github.com/nkirsch/auto-builder/internal/tenant"
	"github.com/nkirsch/auto-builder/web"
)

// runTenancy serves multi-tenant mode (TENANCY.md): the hub at /, each
// tenant's board at /<slug>/.
func runTenancy(ctx context.Context, cfg config) error {
	reg, err := tenant.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer reg.Close()
	var storage store.Storage = store.Dir(cfg.DataDir)
	if cfg.Bucket != "" {
		if storage, err = store.NewGCS(ctx, cfg.Bucket); err != nil {
			return err
		}
	}
	var launcher, provisioner, upstreamer gate.EnvLauncher = gate.LogLauncher{}, gate.LogLauncher{}, gate.LogLauncher{}
	if cfg.Launcher == "cloudrun" {
		if launcher, err = gate.NewCloudRunJob(ctx, cfg.Project, cfg.Region, cfg.Job); err != nil {
			return err
		}
		if cfg.ProvisionJob != "" {
			if provisioner, err = gate.NewCloudRunJob(ctx, cfg.Project, cfg.Region, cfg.ProvisionJob); err != nil {
				return err
			}
		}
		// A hub that doesn't provision apps can still keep up with upstream.
		if cfg.UpstreamJob != "" {
			if upstreamer, err = gate.NewCloudRunJob(ctx, cfg.Project, cfg.Region, cfg.UpstreamJob); err != nil {
				return err
			}
		}
	}
	app, err := github.NewApp(cfg.AppID, cfg.AppInstallation, cfg.AppKey)
	if err != nil {
		return err
	}
	h, err := newHub(ctx, cfg, reg, storage)
	if err != nil {
		return err
	}
	h.launcher, h.provisioner, h.app = launcher, provisioner, app
	if app != nil {
		h.gh = github.ForApp(app)
	}
	if app != nil && cfg.Upstream != "" {
		// The platform repo keeps up with upstream through the provision image (UPSTREAM_JOB).
		h.upstream = &gate.Upstream{State: reg, GitHub: github.ForApp(app), Repo: cfg.Repo, Upstream: cfg.Upstream,
			Branch: "master", Start: func(ctx context.Context) error {
				exec, err := upstreamer.LaunchEnv(ctx, map[string]string{"ACTION": "upstream"})
				if err == nil {
					slog.Info("upstream merge launched", "execution", exec)
				}
				return err
			}}
		if cfg.Releases {
			h.upstream.Release = releaser(github.ForApp(app), cfg.Repo)
		}
	}
	h.notify = notify.New(cfg.SignalURL)
	if cfg.Billing {
		if h.billing, err = newBilling(ctx, cfg); err != nil {
			return fmt.Errorf("billing: %w", err)
		}
	}
	srv := &http.Server{Addr: ":" + cfg.Port, Handler: withVisitor(cfg.VisitorCookie, logRequests(h.routes(), h.auth.SignedIn)), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	slog.Info("listening", "port", cfg.Port, "sha", cfg.GitSHA, "mode", "tenancy")
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// hub serves the tenant list, app creation and platform admin, and mounts
// each tenant's board under its slug.
type hub struct {
	chat    *chat.Client // nil: no chat on the boards
	seen    seenNoter
	cfg     config
	reg     *tenant.Registry
	auth    *auth.Auth
	storage store.Storage
	tmpl    map[string]*template.Template
	host    string // APP_DOMAIN, else BASE_URL's host; apps live on <slug>.<host>

	launcher    gate.EnvLauncher         // the shared runner job
	provisioner gate.EnvLauncher         // the provision job
	upstream    *gate.Upstream           // nil unless the platform repo has an upstream
	appBase     func(slug string) string // tests: where apps are served instead of <slug>.<host>
	app         *github.App              // nil when the GitHub App isn't configured
	notify      *notify.Notifier
	billing     *billingRT         // nil unless BILLING=on
	ssoKey      ed25519.PrivateKey // signs apps' ID tokens (sso.go)

	mu      sync.Mutex
	tenants map[string]*tenantRT

	trafficMu  sync.Mutex
	traffics   map[string]*traffic   // each app's traffic report, shared by its /logs and /admin/traffic
	versioners map[string]*versioner // each app's revision labels, for the visitors pages
	vkey       []byte                // the visitors pages' pseudonym key

	behindMu sync.Mutex
	behindAt time.Time   // when behindOf was last counted
	behindOf upstreamLag // the platform repo's lag behind upstream, for /admin

	gh          *github.Client // the platform repo's, for its unreleased commits; nil without the App
	releasedMu  sync.Mutex
	releasedAt  time.Time   // when releasedLag was last counted
	releasedLag upstreamLag // commits on the platform repo's master that GIT_SHA lacks

	errsMu    sync.Mutex
	errs      map[string]errCount                                                  // each app's 5xx count, by slug
	countErrs func(ctx context.Context, view string, since time.Time) (int, error) // tests: instead of the log view

	alertedAt   time.Time                                                                    // the 5xx window last alerted on
	countErrsIn func(ctx context.Context, view string, since, before time.Time) (int, error) // tests: instead of the log view
	sendOnce    func(ctx context.Context, id, title, message, link string)                   // tests: instead of h.notify.Once
	limitMu     sync.Mutex
	limitSent   map[string]string                                                        // the last spend-limit push id, by limit (limits.go)
	mail        func(r *http.Request, to, subject, body string) (from string, err error) // tests: instead of h.auth.Mail
	mailbox     func(r *http.Request) string                                             // tests: instead of h.auth.Mailbox
	mailAs      func(ctx context.Context, id, to, subject, body string) (string, error)  // tests: instead of h.auth.MailAs
}

// boardOf is the tenant slug a sign-in headed for next is for, or "". A
// reserved slug counts only under /<slug>/ and only if a tenant still holds
// it (exists); /<slug> itself is the hub's page.
func boardOf(next string, exists func(string) bool) string {
	slug, _, sub := strings.Cut(strings.TrimPrefix(next, "/"), "/")
	if !tenant.WellFormed(slug) {
		return ""
	}
	if tenant.ValidSlug(slug) != nil && (!sub || !exists(slug)) {
		return ""
	}
	return slug
}

// tenantRT is one tenant's board, gate and runner endpoints, built on first use.
type tenantRT struct {
	slug  string
	board http.Handler
	gate  *gate.Gate
	srv   *server // runner API, against this tenant's store and repo
	mcp   http.Handler
	b     *board.Board
	tools *mcp.Board
}

func newHub(ctx context.Context, cfg config, reg *tenant.Registry, storage store.Storage) (*hub, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("BASE_URL: %w", err)
	}
	if strings.TrimSuffix(u.Path, "/") != "" {
		return nil, errors.New("TENANCY=on needs a BASE_URL without a path")
	}
	// ADMIN_EMAIL pairs with ADMIN_LOGIN by position.
	emails := strings.Split(cfg.AdminEmail, ",")
	for i, login := range strings.Split(cfg.AdminLogin, ",") {
		if login = strings.TrimSpace(login); login == "" {
			continue
		}
		email := ""
		if i < len(emails) {
			email = emails[i]
		}
		if err := reg.AddPlatformAdmin(ctx, login, email); err != nil {
			return nil, fmt.Errorf("seed platform admin %s: %w", login, err)
		}
	}
	a, err := auth.New(auth.Config{
		BaseURL: cfg.BaseURL, ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret,
		GoogleClientID: cfg.GoogleClientID, GoogleClientSecret: cfg.GoogleClientSecret,
		AppleClientID: cfg.AppleClientID, AppleTeamID: cfg.AppleTeamID, AppleKeyID: cfg.AppleKeyID, AppleKey: cfg.AppleKey,
		SessionKey: []byte(cfg.SessionKey), DevLogin: cfg.DevLogin, Multi: true, Users: reg, Mailboxes: reg,
		SignIns: reg, BoardOf: func(next string) string {
			return boardOf(next, func(slug string) bool {
				t, err := reg.Tenant(ctx, slug)
				return err == nil && t.Status != "deleted"
			})
		},
		GitHubLinkOnly: cfg.GitHubLinkOnly, LinkGitHub: func(ctx context.Context, identity, github string) error {
			return linkGitHub(ctx, reg, identity, github)
		},
	}, nil)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if cfg.AppDomain != "" {
		host = cfg.AppDomain
	}
	h := &hub{chat: chat.FromEnv(), cfg: cfg, reg: reg, auth: a, storage: storage, host: host, launcher: gate.LogLauncher{}, ssoKey: ssoKey(cfg.SessionKey),
		provisioner: gate.LogLauncher{}, tenants: map[string]*tenantRT{}}
	return h, h.parse()
}

func (h *hub) parse() error {
	h.tmpl = map[string]*template.Template{}
	for _, p := range []string{"login", "index", "new", "admin", "urgent", "traffic", "signins", "hubs", "visitors", "oauth", "billing", "plan", "directory"} {
		t, err := template.New("").Funcs(template.FuncMap{
			"short": func(s string) string { return s[:min(7, len(s))] },
			"ago":   func(t time.Time) string { return t.Format("Jan 2, 2006") },
			"when":  func(t time.Time) string { return t.Local().Format("Jan 2 15:04") },
			"who":   board.Who,
			"cents": func(c int64) string { return fmt.Sprintf("$%.2f", float64(c)/100) },
			"month": func(t time.Time) string { return t.Format("January 2006") },
			"usd":   microUSD,
			"opt": func(p *float64) string {
				if p == nil {
					return ""
				}
				return strconv.FormatFloat(*p, 'f', -1, 64)
			},
		}).Funcs(h.cfg.Assistant.Funcs()).ParseFS(web.FS, "hub/layout.html", "hub/"+p+".html")
		if err != nil {
			return fmt.Errorf("hub template %s: %w", p, err)
		}
		h.tmpl[p] = t
	}
	return nil
}

func (h *hub) routes() http.Handler {
	mux := http.NewServeMux()
	h.auth.Routes(mux)
	mux.HandleFunc("GET /auth/login", h.login)
	mux.Handle("GET /static/", http.FileServerFS(web.FS))
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web.FS, "static/favicon.ico")
	})
	mux.HandleFunc("GET /health", h.health)
	mux.HandleFunc("GET /{$}", h.signedIn(h.index))
	mux.HandleFunc("GET /mine", h.signedIn(h.mine))
	mux.HandleFunc("GET /new", h.creator(h.newApp))
	mux.HandleFunc("POST /new", h.creator(h.create))
	mux.HandleFunc("POST /admin/creators", h.platformAdmin(h.addCreator))
	mux.HandleFunc("POST /admin/creators/{identity}/delete", h.platformAdmin(h.removeCreator))
	mux.HandleFunc("POST /admin/creators/{identity}/email", h.platformAdmin(h.emailCreator))
	mux.HandleFunc("GET /admin", h.platformAdmin(h.admin))
	mux.HandleFunc("GET /admin/sites", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusMovedPermanently) // Sites merged into Apps
	})
	mux.HandleFunc("POST /admin/platform-admins", h.platformAdmin(h.addAdmin))
	mux.HandleFunc("POST /admin/platform-admins/{login}/delete", h.platformAdmin(h.removeAdmin))
	mux.HandleFunc("POST /admin/tenants/{slug}/approve", h.platformAdmin(h.approve))
	mux.HandleFunc("POST /admin/tenants/{slug}/provision", h.platformAdmin(h.reprovision))
	mux.HandleFunc("POST /admin/tenants/{slug}/delete", h.platformAdmin(h.deleteApp))
	mux.HandleFunc("POST /admin/upstream", h.platformAdmin(h.setUpstream))
	mux.HandleFunc("POST /admin/limits", h.platformAdmin(h.setLimits))
	mux.HandleFunc("POST /admin/tenants/{slug}/spend-limit", h.platformAdmin(h.setTenantLimit))
	mux.HandleFunc("GET /admin/urgent", h.platformAdmin(h.urgent))
	h.billingRoutes(mux)
	h.planRoutes(mux)
	mux.HandleFunc("GET /sso/authorize", h.signedIn(h.ssoAuthorize)) // app sign-in; the issuer is auth.<APP_DOMAIN>
	mux.HandleFunc("GET /admin/hubs", h.platformAdmin(h.hubs))
	mux.HandleFunc("POST /admin/hubs/release", h.platformAdmin(h.releaseAll))
	mux.Handle("GET /api/overview", auth.Bearer(h.cfg.StatsToken, http.HandlerFunc(h.apiOverview))) // other hubs' /admin/hubs
	mux.Handle("GET /api/signins", auth.Bearer(h.cfg.StatsToken, serveSignIns(func(ctx context.Context, since time.Time) ([]db.SignIn, error) {
		return h.reg.AllSignIns(ctx, "", "", since)
	}, h.reg.AllSeen))) // an outside visitors report names visitors
	mux.HandleFunc("POST /api/spend", h.apiSpend) // hubs in SPEND_REPORTERS report up
	mux.HandleFunc("GET /api/spend", h.apiSpendTotal)
	h.apiRoutes(mux)
	mux.HandleFunc("GET /admin/traffic", h.platformAdmin(h.trafficAll))
	mux.HandleFunc("GET /visitors", h.signedIn(h.visitorsAll))
	mux.HandleFunc("GET /admin/signins", h.platformAdmin(h.signIns))
	mux.HandleFunc("POST /admin/tenants/{slug}/items/{id}/reassign", h.platformAdmin(h.reassign))
	mux.HandleFunc("GET /{slug}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/"+r.PathValue("slug")+"/", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/{slug}/", h.board)

	h.oauthRoutes(mux)
	// /mcp serves a build or a person, by token: see mcpEndpoint.
	for _, m := range []string{"GET", "POST", "DELETE"} {
		mux.HandleFunc(m+" /mcp", h.mcpEndpoint)
	}
	// The runner's endpoints take its run's RUN_TOKEN, which names the tenant.
	run := func(f func(*server, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return h.runner(func(rt *tenantRT, id int, w http.ResponseWriter, r *http.Request) {
			if r.PathValue("id") != fmt.Sprint(id) {
				http.Error(w, "token is for another run", http.StatusForbidden)
				return
			}
			f(rt.srv, w, r)
		})
	}
	mux.HandleFunc("POST /api/runner/runs/{id}/claim", run((*server).claim))
	mux.HandleFunc("POST /api/runner/runs/{id}/token", run((*server).token))
	mux.HandleFunc("POST /api/runner/runs/{id}/stage", run((*server).stage))
	mux.HandleFunc("POST /api/runner/runs/{id}/finish", run(func(s *server, w http.ResponseWriter, r *http.Request) {
		s.finish(w, r)
		if err := h.reg.RevokeRunToken(context.WithoutCancel(r.Context()), s.slug, s.runID(r)); err != nil {
			slog.Error("revoke run token", "tenant", s.slug, "err", err)
		}
	}))
	mux.HandleFunc("GET /api/runner/attachments/{id}", h.runner(func(rt *tenantRT, _ int, w http.ResponseWriter, r *http.Request) {
		rt.srv.attachment(w, r)
	}))
	mux.Handle("POST /api/gate/tick", auth.Bearer(h.cfg.TickToken, http.HandlerFunc(h.tick)))
	// Aliases (e.g. hub.<domain>) 308 to BASE_URL's host, where the session
	// cookie and the OAuth callbacks live.
	return redirectHosts(h.cfg.BaseURL, h.cfg.RedirectHosts, h.authHost(h.visitorsHost(h.seen.wrap(mux, h.auth.SignedIn, h.reg.RecordSeen))))
}

// runner authenticates a RUN_TOKEN and hands its tenant and run to f.
func (h *hub) runner(f func(rt *tenantRT, runID int, w http.ResponseWriter, r *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		slug, runID, err := h.reg.RunToken(r.Context(), token)
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err != nil {
			slog.Error("run token", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		rt, err := h.tenantFor(r.Context(), slug)
		if err != nil {
			slog.Error("tenant", "tenant", slug, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		f(rt, runID, w, r)
	}
}

// tick runs every live tenant's gate duties, first marking securing ones
// ready once their app answers.
func (h *hub) tick(w http.ResponseWriter, r *http.Request) {
	tenants, err := h.reg.Tenants(r.Context())
	if err != nil {
		slog.Error("tick", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var errs []error
	for _, t := range tenants {
		if t.Status == "securing" {
			h.secure(r.Context(), t)
		}
		if !t.Live() {
			continue
		}
		rt, err := h.tenantFor(r.Context(), t.Slug)
		if err == nil {
			err = rt.gate.Tick(r.Context())
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.Slug, err))
		}
	}
	if err := h.reg.PruneSignIns(r.Context(), time.Now().Add(-db.SignInKeep)); err != nil {
		errs = append(errs, fmt.Errorf("prune sign-ins: %w", err))
	}
	if err := h.reg.PruneSeen(r.Context(), time.Now().Add(-db.SignInKeep)); err != nil {
		errs = append(errs, fmt.Errorf("prune seen: %w", err))
	}
	if h.upstream != nil {
		if err := h.upstream.Check(r.Context()); err != nil {
			errs = append(errs, fmt.Errorf("upstream: %w", err))
		}
	}
	if err := h.syncSpend(r.Context()); err != nil {
		errs = append(errs, fmt.Errorf("spend: %w", err))
	}
	if err := h.syncBilling(r.Context(), time.Now()); err != nil {
		errs = append(errs, fmt.Errorf("billing: %w", err))
	}
	if err := h.chargeCredits(r.Context(), time.Now()); err != nil {
		errs = append(errs, fmt.Errorf("credits: %w", err))
	}
	h.alertServerErrors(r.Context(), tenants, time.Now())
	if err := errors.Join(errs...); err != nil {
		slog.Error("tick", "err", err)
		writeJSON(w, http.StatusOK, map[string]string{"status": "partial", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// secure marks a securing tenant ready once its app answers on its own
// domain: the CNAME resolves and the certificate is issued. Any HTTP
// response counts; the app's code may not be deployed yet.
func (h *hub) secure(ctx context.Context, t tenant.Tenant) {
	slug := t.Slug
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", h.appURL(slug)+"/", nil)
	if err != nil {
		return
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Info("app not reachable yet", "tenant", slug, "err", err)
		return
	}
	resp.Body.Close()
	if err := h.reg.SetStatus(ctx, slug, "ready", ""); err != nil {
		slog.Error("mark ready", "tenant", slug, "err", err)
		return
	}
	if err := h.reg.SetStep(ctx, slug, "DNS and certificate", "done", ""); err != nil {
		slog.Error("record step", "tenant", slug, "err", err)
	}
	slog.Info("app reachable; ready", "tenant", slug)
	h.pushOnce(ctx, fmt.Sprintf("app-ready-%s-%d", slug, t.CreatedAt.Unix()), "App live: "+cmp.Or(t.Name, slug),
		h.appURL(slug)+" answers on its domain.", h.appURL(slug))
	h.mailLive(ctx, t)
}

// whenLive serves next once the app is live; before that its request log
// doesn't exist, so it sends the visitor to the board, which shows the setup.
func (h *hub) whenLive(slug string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t, err := h.reg.Tenant(r.Context(), slug)
		if err == nil && !t.Existing && !t.Live() {
			msg := "Logs start once this app is live"
			if t.Status == "pending" {
				msg = "Logs start once this app is approved and live"
			}
			http.Redirect(w, r, "/?m="+url.QueryEscape(msg), http.StatusSeeOther) // the board's mux adds its prefix
			return
		}
		next.ServeHTTP(w, r)
	})
}

// mailLive tells a creator their app is live.
func (h *hub) mailLive(ctx context.Context, t tenant.Tenant) {
	name, base := cmp.Or(t.Name, t.Slug), strings.TrimRight(h.cfg.BaseURL, "/")
	// Each link on its own line, so no mail app takes punctuation into it.
	h.mailAppCreator(ctx, t, "Your app "+name+" is live", "Your app is set up and live:\n\n"+h.appURL(t.Slug)+"\n\n"+
		"What you ask for on its board gets built and deployed now, and Run now works:\n\n"+
		base+"/"+t.Slug+"/\n")
}

// mailApproved tells a creator their app was approved and is being set up.
func (h *hub) mailApproved(ctx context.Context, t tenant.Tenant) {
	name, base := cmp.Or(t.Name, t.Slug), strings.TrimRight(h.cfg.BaseURL, "/")
	h.mailAppCreator(ctx, t, "Your app "+name+" is approved", "Your app was approved and is being set up automatically; "+
		"there's nothing for you to do. You'll get another email when it's live at:\n\n"+h.appURL(t.Slug)+"\n\n"+
		"Its board shows the progress, and you can file asks there in the meantime:\n\n"+base+"/"+t.Slug+"/\n")
}

// mailAppCreator mails an app's creator from the first platform admin with
// Gmail connected. Platform admins get pushes instead; a creator without an
// address (GitHub only) gets nothing.
func (h *hub) mailAppCreator(ctx context.Context, t tenant.Tenant, subject, body string) {
	if t.CreatedBy == "" {
		return
	}
	if _, err := h.reg.PlatformAdmin(ctx, t.CreatedBy); err == nil {
		return
	}
	to := strings.ToLower(t.CreatedBy)
	if !strings.Contains(to, "@") {
		st, err := h.reg.Store(ctx, t.Slug)
		if err != nil {
			slog.Warn("creator mail", "tenant", t.Slug, "err", err)
			return
		}
		m, err := st.Member(ctx, t.CreatedBy)
		if err != nil || m.Email == "" {
			return
		}
		to = m.Email
	}
	admins, err := h.reg.PlatformAdmins(ctx)
	if err != nil {
		slog.Warn("creator mail", "tenant", t.Slug, "err", err)
		return
	}
	send := h.mailAs
	if send == nil {
		send = h.auth.MailAs
	}
	for _, a := range admins {
		for _, id := range []string{a.Email, a.Login} {
			if id == "" {
				continue
			}
			from, err := send(ctx, id, to, subject, body)
			if errors.Is(err, auth.ErrNoMailbox) {
				continue
			}
			if err != nil {
				slog.Warn("creator mail", "tenant", t.Slug, "to", to, "from", from, "err", err)
				return
			}
			slog.Info("creator mail", "tenant", t.Slug, "to", to, "from", from)
			return
		}
	}
	slog.Warn("creator mail: no platform admin has Gmail connected", "tenant", t.Slug, "to", to)
}

// pushOnce sends the platform admins a push with a stable id (h.sendOnce in tests).
func (h *hub) pushOnce(ctx context.Context, id, title, message, link string) {
	send := h.sendOnce
	if send == nil {
		send = h.notify.Once
	}
	send(ctx, id, title, message, link)
}

// provisioning is a tenant board's setup progress while its app isn't
// ready; nil once it is, and for existing repos and deleted apps.
func (h *hub) provisioning(ctx context.Context, slug string) *board.Provisioning {
	t, err := h.reg.Tenant(ctx, slug)
	if err != nil {
		slog.Warn("provisioning", "tenant", slug, "err", err)
		return nil
	}
	if t.Existing || (t.Status != "pending" && t.Status != "provisioning" && t.Status != "securing" && t.Status != "failed") {
		return nil
	}
	p := &board.Provisioning{Status: t.Status, Error: t.Error}
	for _, s := range t.Steps {
		p.Steps = append(p.Steps, board.ProvisionStep{Name: s.Name, State: s.State, Error: s.Error})
	}
	return p
}

// hold stops launches past the platform's run cap or spend limit.
// slug is the app being held, for the push when the spend limit holds it.
func (h *hub) hold(ctx context.Context, slug string) (string, error) {
	set, err := h.reg.Settings(ctx)
	if err != nil {
		return "", err
	}
	active, err := h.reg.ActiveRuns(ctx)
	if err != nil {
		return "", err
	}
	if active >= set.MaxRuns {
		return fmt.Sprintf("%d runs are active across all apps (the cap is %d)", active, set.MaxRuns), nil
	}
	tenants, err := h.reg.Tenants(ctx)
	if err != nil {
		return "", err
	}
	var spent float64
	for _, t := range tenants {
		st, err := h.reg.Store(ctx, t.Slug)
		if err != nil {
			return "", err
		}
		c, err := st.RunCosts(ctx)
		if err != nil {
			return "", err
		}
		spent += c.Last30Days
	}
	if spent >= set.SpendLimit {
		h.platformLimited(ctx, slug, spent, set.SpendLimit)
		return fmt.Sprintf("all apps spent $%.2f in 30 days (the limit is $%.2f)", spent, set.SpendLimit), nil
	}
	return "", nil
}

// Cancel revokes the run's token and stops its execution.
func (l tenantLauncher) Cancel(ctx context.Context, runID int, execution string) error {
	if err := l.h.reg.RevokeRunToken(ctx, l.slug, runID); err != nil {
		return err
	}
	if c, ok := l.h.launcher.(gate.Canceler); ok {
		return c.Cancel(ctx, runID, execution)
	}
	return nil
}

// tenantLauncher mints a run token and starts the shared runner job for one tenant.
type tenantLauncher struct {
	h    *hub
	slug string
}

func (l tenantLauncher) Launch(ctx context.Context, runID int) (string, error) {
	token, err := l.h.reg.IssueRunToken(ctx, l.slug, runID)
	if err != nil {
		return "", err
	}
	exec, err := l.h.launcher.LaunchEnv(ctx, map[string]string{
		"RUN_ID": fmt.Sprint(runID), "TENANT": l.slug, "RUN_TOKEN": token})
	if err != nil {
		l.h.reg.RevokeRunToken(context.WithoutCancel(ctx), l.slug, runID)
	}
	return exec, err
}

// board serves a tenant's board, building it on first use.
func (h *hub) board(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if !tenant.WellFormed(slug) { // existing tenants may hold a since-reserved slug
		http.NotFound(w, r)
		return
	}
	if t, err := h.reg.Tenant(r.Context(), slug); err == nil && t.Status == "deleted" {
		http.NotFound(w, r)
		return
	}
	rt, err := h.tenantFor(r.Context(), slug)
	if errors.Is(err, db.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.Error("board", "tenant", slug, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	rt.board.ServeHTTP(w, r)
}

func (h *hub) tenantFor(ctx context.Context, slug string) (*tenantRT, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if rt, ok := h.tenants[slug]; ok {
		return rt, nil
	}
	t, err := h.reg.Tenant(ctx, slug)
	if err != nil {
		return nil, err
	}
	st, err := h.reg.Store(ctx, slug)
	if err != nil {
		return nil, err
	}
	prefix := "/" + slug
	base := h.cfg.BaseURL + prefix
	storage := store.Prefixed{Storage: h.storage, Prefix: "t/" + slug + "/"}
	gh := github.New("", "")
	if h.app != nil {
		gh = github.ForApp(h.app)
	}
	g := &gate.Gate{Store: st, Launcher: tenantLauncher{h, slug},
		Idle: time.Duration(h.cfg.IdleHours) * time.Hour, Hold: func(ctx context.Context) (string, error) {
			// No runs until the provisioner has made the repo, nor after delete.
			if t, err := h.reg.Tenant(ctx, slug); err != nil {
				return "", err
			} else if t.Status == "pending" {
				return "the app is waiting for approval", nil
			} else if !t.Live() {
				return "the app is " + t.Status + ", not ready", nil
			} else if msg, err := h.creditHold(ctx, t); msg != "" || err != nil {
				return msg, err
			}
			return h.hold(ctx, slug)
		}, Limited: func(ctx context.Context, spent, limit float64) {
			h.tenantLimited(ctx, slug, t.Name, spent, limit)
		}}
	ta := h.auth.ForTenant(st, prefix)
	deployed, err := h.deployed(ctx, t)
	if err != nil {
		return nil, err
	}
	b := &board.Board{
		Store: st, Storage: storage, Auth: ta, Gate: g, BaseURL: base,
		BotLogin: h.cfg.BotLogin, GitSHA: h.cfg.GitSHA, Repo: t.Repo, CodeRepo: h.cfg.Repo, GitHub: gh,
		Name: t.Name, SiteURL: h.appURL(slug), Releases: h.cfg.Releases, Traffic: h.cfg.LogProject != "", Visitors: h.cfg.LogProject != "",
		Platform: hubPlatform{h, slug}, Deployed: deployed, HubLimits: true, SignIns: h.reg, Slug: slug,
		Assistant: h.cfg.Assistant,
		HubAdmin: func(r *http.Request) bool {
			_, err := h.reg.PlatformAdmin(r.Context(), h.auth.SignedIn(r))
			return err == nil
		},
		Billing: h.cfg.Billing,
		Ready: func(ctx context.Context) bool {
			t, err := h.reg.Tenant(ctx, slug)
			return err == nil && t.Live()
		},
		InviteHold: func(ctx context.Context) string {
			// An invitee shouldn't meet an app that's still setting up or a certificate error.
			t, err := h.reg.Tenant(ctx, slug)
			switch {
			case err != nil:
				return "can't tell whether the app is ready"
			case t.Status == "ready":
				return ""
			case t.Status == "securing":
				return "the app at " + h.appURL(slug) + " isn't reachable yet (its domain and certificate are on the way)"
			case t.Status == "pending":
				return "the app is waiting for a platform admin to approve it"
			default:
				return "the app is " + t.Status
			}
		},
		Provisioning: func(ctx context.Context) *board.Provisioning { return h.provisioning(ctx, slug) },
		Reprovision: func(ctx context.Context) error {
			if t, err := h.reg.Tenant(ctx, slug); err != nil {
				return err
			} else if t.Status != "failed" {
				return errors.New("the app is " + t.Status)
			}
			// provisioning at once, so a second click doesn't start another job
			if err := h.reg.SetStatus(ctx, slug, "provisioning", ""); err != nil {
				return err
			}
			return h.provision(ctx, slug, "sync")
		},
	}
	if ta.CanMail() {
		b.Mailer = ta
	}
	if h.chat != nil {
		b.Chat = h.chat
	}
	if h.cfg.Version != "" {
		b.SetVersion(h.cfg.Version)
	}
	// The runner API is the hub's, not the tenant's: it finds the tenant by run token.
	tools := &mcp.Board{Store: st, BotLogin: h.cfg.BotLogin, BaseURL: h.cfg.BaseURL, GitSHA: h.cfg.GitSHA, Deployed: deployed, Reply: b.BotReply}
	if h.app != nil && h.cfg.IssueSync {
		g.Issues = &gate.IssueSync{Store: st, GitHub: gh, Repo: t.Repo, BaseURL: base, BotLogin: h.cfg.BotLogin, Notified: b.Notified}
		if len(h.cfg.SessionKey) >= 16 { // a random one wouldn't survive a restart
			b.LinkKey, g.Issues.AttachmentURL = []byte(h.cfg.SessionKey), b.AttachmentURL
		}
		b.Filer, b.Welcomer, tools.Filer = g.Issues, g.Issues, g.Issues
		if ship := h.shipper(t, st, gh, b.BotReply, deployed); ship != nil {
			g.Ship = ship
		}
	}
	mux := http.NewServeMux()
	ta.TenantRoutes(mux)
	if err := b.Routes(mux); err != nil {
		return nil, err
	}
	mux.Handle("GET /logs", ta.RequireAdmin(h.whenLive(slug, h.traffic(slug))))         // the app's traffic
	mux.Handle("GET /visitors", ta.RequireAdmin(h.whenLive(slug, h.visitorsFor(slug)))) // and its visitors
	scfg := h.cfg
	scfg.Repo, scfg.BaseURL = t.Repo, base
	rt := &tenantRT{
		slug:  slug,
		tools: tools,
		board: http.StripPrefix(prefix, prefixLocation(prefix, mux)),
		gate:  g,
		srv: &server{cfg: scfg, store: st, storage: storage, gate: g, app: h.app, version: b.Version,
			notify: h.notify, slug: slug},
		mcp: tools.Handler(),
		b:   b,
	}
	h.tenants[slug] = rt
	return rt, nil
}

// deployed reads what a tenant's app serves, apart from the hub: an existing
// app's /health, else the x-<slug> service's revision. nil for the platform
// repo (the hub's own SHA) or when there's nothing to read.
func (h *hub) deployed(ctx context.Context, t tenant.Tenant) (func(context.Context) (string, error), error) {
	switch {
	case t.Repo == h.cfg.Repo:
		return nil, nil
	case t.Existing:
		return gate.HealthSHA{URL: h.appURL(t.Slug)}.SHA, nil
	case h.cfg.Project != "":
		live, err := gate.NewServiceSHA(ctx, h.cfg.Project, h.cfg.Region, "x-"+t.Slug)
		if err != nil {
			return nil, err
		}
		return live.SHA, nil
	}
	return nil, nil
}

// shipper marks a tenant's merged items shipped once its app serves them:
// the hub's own SHA for the platform repo, else deployed. nil when there's
// nothing to read.
func (h *hub) shipper(t tenant.Tenant, st *db.Store, gh *github.Client,
	reply func(context.Context, db.Item, string) error, deployed func(context.Context) (string, error)) *gate.Shipper {
	s := &gate.Shipper{Store: st, GitHub: gh, Repo: t.Repo, Reply: reply}
	switch {
	case t.Repo == h.cfg.Repo:
		s.GitSHA = h.cfg.GitSHA
	case deployed != nil:
		s.Deployed = deployed
	default:
		return nil
	}
	if h.cfg.Releases {
		s.Release = releaser(gh, t.Repo)
	}
	return s
}

type hubPage struct {
	Title, Site, Me, Flash, GitSHA string
	CanCreate                      bool   // a creator without an app yet: New app shows
	Billing                        bool   // the viewer has a billing account and the hub sells the plan
	Feedback                       string // FEEDBACK_URL: where to ask for changes to the platform
	Version, Repo                  string // footer: release name and the code's repo
	MeLogin                        string // the viewer's platform admin login, if any
	Admin                          bool
	Plain                          bool              // sign-in for an app: nothing about the hub
	Names                          map[string]string // signed-in identities to names, for who
	Data                           any
}

func (h *hub) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	me := h.auth.SignedIn(r)
	admin, err := h.reg.PlatformAdmin(r.Context(), me)
	// Only the index offers New app to creators: canCreate may ask other sites.
	canCreate := false
	if name == "index" && me != "" && err != nil {
		canCreate, _ = h.canCreate(r.Context(), me)
	}
	var names map[string]string
	if me != "" {
		if names, err = h.reg.Names(r.Context()); err != nil {
			slog.Warn("names", "err", err)
		}
	}
	billingLink := false
	if me != "" && h.sellsPlan() {
		_, err := h.reg.AccountFor(r.Context(), me)
		billingLink = err == nil
	}
	p := hubPage{Billing: billingLink, Title: title, Site: h.host, Me: me, Admin: me != "" && admin.Login != "", MeLogin: admin.Login, CanCreate: canCreate, Names: names,
		Flash: r.URL.Query().Get("flash"), GitSHA: h.cfg.GitSHA, Feedback: h.cfg.FeedbackURL, Version: h.cfg.Version, Repo: h.cfg.Repo, Data: data}
	if m, ok := data.(map[string]any); ok {
		p.Plain, _ = m["Plain"].(bool)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpl[name].ExecuteTemplate(w, "layout", p); err != nil {
		slog.Error("render", "page", name, "err", err)
	}
}

func (h *hub) login(w http.ResponseWriter, r *http.Request) {
	next := auth.SafeNext(r.URL.Query().Get("next"))
	if h.auth.SignedIn(r) != "" {
		http.Redirect(w, r, next, http.StatusFound)
		return
	}
	data := map[string]any{"Next": next, "GitHub": h.auth.GitHub(), "Google": h.auth.Google(), "Apple": h.auth.Apple(), "AppleHelp": auth.AppleShareHint}
	if strings.HasPrefix(next, "/sso/authorize") {
		data["Plain"] = true // signing in for one of the hub's apps: name only that app
		if u, err := url.Parse(next); err == nil {
			if slug := u.Query().Get("client_id"); tenant.WellFormed(slug) {
				if t, err := h.reg.Tenant(r.Context(), slug); err == nil && t.Live() {
					data["App"] = t.Name
				}
			}
		}
	}
	h.render(w, r, "login", "Sign in", data)
}

func (h *hub) signedIn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.auth.SignedIn(r) == "" {
			http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		next(w, r)
	}
}

// platformAdmin admits platform admins; POSTs must come from this site.
func (h *hub) platformAdmin(next http.HandlerFunc) http.HandlerFunc {
	return h.signedIn(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && !h.auth.SameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		if _, err := h.reg.PlatformAdmin(r.Context(), h.auth.SignedIn(r)); err != nil {
			http.Error(w, "platform admins only", http.StatusForbidden)
			return
		}
		next(w, r)
	})
}

// creator admits platform admins and creators who may still create their one
// app; POSTs must come from this site.
func (h *hub) creator(next http.HandlerFunc) http.HandlerFunc {
	return h.signedIn(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && !h.auth.SameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		me := h.auth.SignedIn(r)
		if _, err := h.reg.PlatformAdmin(r.Context(), me); err == nil {
			next(w, r)
			return
		}
		if ok, err := h.canCreate(r.Context(), me); err != nil {
			slog.Error("can create", "identity", me, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		} else if !ok {
			if r.Method == http.MethodGet {
				if mine, _ := h.myApps(r.Context(), me); len(mine) > 0 {
					http.Redirect(w, r, "/mine", http.StatusSeeOther) // they have theirs
					return
				}
			}
			http.Error(w, "you can't create an app here: ask a platform admin to add you as a creator (one app each)", http.StatusForbidden)
			return
		}
		next(w, r)
	})
}

// canCreate reports whether me may create their one app.
func (h *hub) canCreate(ctx context.Context, me string) (bool, error) {
	ok, _, err := h.createRights(ctx, me)
	return ok, err
}

// createRights reports whether me may create their one app, and whether
// it's free: they have no app yet (none created, and not the admin of one
// here or of another SITES board: an existing app is their app), and
// they're on the creators list or a member of a CREATORS_FROM board (free),
// or the hub sells the plan (they pay before it's provisioned).
func (h *hub) createRights(ctx context.Context, me string) (ok, free bool, err error) {
	if me == "" {
		return false, false, nil
	}
	hasApp, free, err := h.creatorListed(ctx, me)
	if err != nil || hasApp || free {
		return free, free, err
	}
	_, paid := h.planOn(ctx)
	return paid, false, nil
}

// creatorListed reports whether me already has an app, and if not whether
// they may create a free one: see createRights.
func (h *hub) creatorListed(ctx context.Context, me string) (hasApp, allowed bool, err error) {
	if made, err := h.reg.CreatedApp(ctx, me); err != nil || made {
		return made, false, err
	}
	allowed, err = h.reg.Creator(ctx, me)
	if err != nil {
		return false, false, err
	}
	tenants, err := h.reg.Tenants(ctx)
	if err != nil {
		return false, false, err
	}
	for _, t := range tenants {
		if t.Status == "deleted" {
			continue
		}
		st, err := h.reg.Store(ctx, t.Slug)
		if err != nil {
			return false, false, err
		}
		if roleOf(ctx, st, me) == "admin" {
			return true, false, nil
		}
	}
	if h.cfg.StatsToken == "" {
		return false, allowed, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 5 * time.Second}
	roles := make([]string, len(h.cfg.Sites))
	var wg sync.WaitGroup
	for i, s := range h.cfg.Sites {
		wg.Add(1)
		go func() {
			defer wg.Done()
			roles[i] = remoteRole(ctx, client, s, h.cfg.StatsToken, me)
		}()
	}
	wg.Wait()
	for i, s := range h.cfg.Sites {
		switch {
		case roles[i] == "":
		case slices.Contains(h.cfg.CreatorsFrom, s.Name):
			allowed = true
		case roles[i] == "admin":
			return true, false, nil // their own site is their app
		}
	}
	return false, allowed, nil
}

// myApps are the slugs of identity's own apps here: the ones they created
// (or a platform admin made for them) if any, else the ones they admin.
func (h *hub) myApps(ctx context.Context, identity string) ([]string, error) {
	tenants, err := h.reg.Tenants(ctx)
	if err != nil {
		return nil, err
	}
	// A platform admin's own apps are created by their login, whichever way they sign in.
	created, _ := ownerOf(identity)
	pa, _ := h.reg.PlatformAdmin(ctx, identity)
	var made, admin []string
	for _, t := range tenants {
		if t.Status == "deleted" {
			continue
		}
		if t.CreatedBy == created || (pa.Login != "" && t.CreatedBy == pa.Login) {
			made = append(made, t.Slug)
			continue
		}
		st, err := h.reg.Store(ctx, t.Slug)
		if err != nil {
			return nil, err
		}
		if roleOf(ctx, st, identity) == "admin" {
			admin = append(admin, t.Slug)
		}
	}
	if len(made) > 0 {
		return made, nil
	}
	return admin, nil
}

// mine is a single board's "Your app": the viewer's own app's board, Apps
// when they have several, New app when they have none and may make one.
func (h *hub) mine(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := h.auth.SignedIn(r)
	apps, err := h.myApps(ctx, me)
	if err != nil {
		slog.Error("my apps", "identity", me, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	switch {
	case len(apps) == 1:
		http.Redirect(w, r, "/"+apps[0]+"/", http.StatusSeeOther)
		return
	case len(apps) > 1:
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	_, admin := h.reg.PlatformAdmin(ctx, me)
	if ok, err := h.canCreate(ctx, me); admin == nil || (ok && err == nil) {
		http.Redirect(w, r, "/new", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/?flash="+url.QueryEscape("You don't have an app here, and can't make one: ask a platform admin to add you as a creator."), http.StatusSeeOther)
}

// app is one row on the hub's index.
type app struct {
	tenant.Tenant
	Role            string // "" when the viewer is a platform admin but not a member
	Open            int
	AppURL, AppHost string
}

// index lists the apps the viewer belongs to. Platform admins see every
// board instead: the hub's apps and SITES, with health, version, last run
// and spend.
func (h *hub) index(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := h.auth.SignedIn(r)
	if _, err := h.reg.PlatformAdmin(ctx, me); err == nil {
		rows, err := h.siteRows(ctx)
		if err != nil {
			slog.Error("site rows", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		total := 0.0
		for i := range rows {
			total += rows[i].Stats.Spend30d
			if rows[i].App {
				if st, err := h.reg.Store(ctx, rows[i].Slug); err == nil {
					rows[i].Role = roleOf(ctx, st, me)
				}
			}
		}
		h.render(w, r, "index", "Apps", map[string]any{"Rows": rows, "Spend30d": total, "Token": h.cfg.StatsToken != "", "TotalSpend": h.publicSpend(ctx)})
		return
	}
	tenants, err := h.reg.Tenants(ctx)
	if err != nil {
		slog.Error("tenants", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var apps []app
	for _, t := range tenants {
		if t.Status == "deleted" {
			continue
		}
		st, err := h.reg.Store(ctx, t.Slug)
		if err != nil {
			slog.Error("tenant store", "tenant", t.Slug, "err", err)
			continue
		}
		role := roleOf(ctx, st, me)
		if role == "" {
			continue
		}
		a := app{Tenant: t, Role: role, AppURL: h.appURL(t.Slug)}
		a.AppHost = strings.TrimPrefix(a.AppURL, "https://")
		if items, err := st.Items(ctx, "open"); err == nil {
			a.Open = len(items)
		}
		apps = append(apps, a)
	}
	plan, planOn := h.planOn(ctx)
	h.render(w, r, "index", "Apps", map[string]any{"Apps": apps, "TotalSpend": h.publicSpend(ctx), "Plan": plan, "PlanOn": planOn})
}

func (h *hub) newApp(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	me := h.auth.SignedIn(r)
	_, err := h.reg.PlatformAdmin(r.Context(), me)
	paid := false
	if err != nil {
		ok, free, _ := h.createRights(r.Context(), me)
		paid = ok && !free
	}
	plan, _ := h.planOn(r.Context())
	h.render(w, r, "new", "New app", map[string]any{
		"Platform": err == nil, "Paid": paid, "Plan": plan,
		"Slug": q.Get("slug"), "Name": q.Get("name"), "Repo": q.Get("repo"), "Owner": q.Get("owner"), "Existing": q.Get("existing") == "on" || h.cfg.ProvisionJob == "",
		"Provisions": h.cfg.ProvisionJob != "",
		"Org":        h.cfg.TenantOrg, "Host": h.host})
}

// create is /new's form: it registers the app as the signed-in user, then
// sends them to its board, or back to the form with what went wrong.
func (h *hub) create(w http.ResponseWriter, r *http.Request) {
	n := newTenant{
		Slug: r.FormValue("slug"), Name: r.FormValue("name"), Repo: r.FormValue("repo"),
		Owner: r.FormValue("owner"), Existing: r.FormValue("existing") == "on",
	}
	me := h.auth.SignedIn(r)
	// Someone who isn't a creator pays before their app is provisioned.
	paid := false
	if _, err := h.reg.PlatformAdmin(r.Context(), me); err != nil {
		ok, free, _ := h.createRights(r.Context(), me)
		paid = ok && !free
	}
	done, err := h.createTenant(r.Context(), me, n)
	if err != nil {
		v := url.Values{"slug": {n.Slug}, "name": {n.Name}, "repo": {n.Repo}, "flash": {err.Error()}}
		if n.Owner != "" {
			v.Set("owner", n.Owner)
		}
		if n.Existing || h.cfg.ProvisionJob == "" {
			v.Set("existing", "on")
		}
		http.Redirect(w, r, "/new?"+v.Encode(), http.StatusSeeOther)
		return
	}
	if paid {
		done = "/billing?flash=" + url.QueryEscape("Your app's name is saved. Subscribe to set it up.")
	}
	http.Redirect(w, r, done, http.StatusSeeOther)
}

// newTenant is one app to create, from /new or POST /api/tenants.
type newTenant struct {
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	Repo     string `json:"repo"`     // existing repos and platform admins only; default <TENANT_ORG>/<slug>
	Owner    string `json:"owner"`    // a GitHub login or an address: the board's admin, whose one app it is
	Existing bool   `json:"existing"` // a repo that deploys itself: ready at once, never provisioned
}

// errPartial wraps a failure after the app was registered.
type errPartial struct{ error }

// createTenant registers the app as identity, makes its creator (and
// owner) the board's admins and starts provisioning; an existing repo is
// ready at once and never provisioned. It returns the board path, with a
// flash for an owner.
func (h *hub) createTenant(ctx context.Context, identity string, n newTenant) (string, error) {
	slug := strings.TrimSpace(n.Slug)
	name := strings.TrimSpace(n.Name)
	repo := strings.TrimSpace(n.Repo)
	// Without a provision job, every app is an existing repo.
	existing := n.Existing || h.cfg.ProvisionJob == ""
	me, err := h.reg.PlatformAdmin(ctx, identity)
	createdBy := me.Login
	// An app made by a creator, or for someone, bills to their personal account.
	billTo := tenant.Admin{}
	if err != nil {
		// A creator gets a new repo in the org, provisioned; only platform
		// admins name a repo or bring an existing one.
		if h.cfg.ProvisionJob == "" || h.cfg.TenantOrg == "" {
			return "", errors.New("this hub doesn't provision apps")
		}
		existing, repo = false, ""
		// created_by is the creator's identity, which CanCreate counts.
		createdBy, me = ownerOf(identity)
		billTo = me
	}
	// A platform admin may make the app for someone else: the owner becomes
	// its board's admin and it counts as their one app; the platform admin
	// stays an admin too.
	var owner tenant.Admin
	if o := strings.TrimPrefix(strings.TrimSpace(n.Owner), "@"); o != "" && err == nil {
		createdBy, owner = ownerOf(o)
		billTo = owner
	}
	if repo == "" && h.cfg.TenantOrg != "" && !existing {
		repo = h.cfg.TenantOrg + "/" + slug
	}
	// A creator's app waits for a platform admin to approve it before anything is provisioned.
	pending := err != nil
	status := ""
	if pending {
		status = "pending"
	}
	if err := h.reg.Create(ctx, tenant.Tenant{Slug: slug, Name: name, Repo: repo, CreatedBy: createdBy, Existing: existing, Status: status}); err != nil {
		return "", err
	}
	made := createdBy + " made " + slug
	if owner.Login != "" {
		made = me.Login + " made " + slug + " for " + createdBy
	}
	if repo != "" {
		made += " (" + repo + ")"
	}
	title, link := "New app: "+cmp.Or(name, slug), strings.TrimRight(h.cfg.BaseURL, "/")+"/"+slug+"/"
	switch {
	case pending:
		made += "; approve it to provision " + h.appURL(slug) + "."
		title, link = "App to approve: "+cmp.Or(name, slug), strings.TrimRight(h.cfg.BaseURL, "/")+"/admin"
	case !existing:
		made += "; it goes live at " + h.appURL(slug) + " once provisioned."
	}
	h.pushOnce(ctx, fmt.Sprintf("app-new-%s-%d", slug, time.Now().Unix()), title, made, link)
	if billTo.Login != "" {
		if err := h.billPersonal(ctx, slug, createdBy, billTo.Email); err != nil {
			slog.Error("personal billing account", "tenant", slug, "err", err)
		}
	}
	st, err := h.reg.Store(ctx, slug)
	for _, a := range []tenant.Admin{me, owner} {
		if err != nil || a.Login == "" {
			continue
		}
		if err = st.UpsertMember(ctx, a.Login, "admin", me.Login); err == nil && a.Email != "" {
			err = st.SetMemberEmail(ctx, a.Login, a.Email)
		}
	}
	if err != nil {
		slog.Error("seed tenant admin", "tenant", slug, "err", err)
		return "", errPartial{errors.New("created, but adding its admins failed: " + err.Error())}
	}
	if !existing {
		// The first run turns the starter template into the app's own site.
		admin := me.Login
		if owner.Login != "" {
			admin = owner.Login
		}
		if err := starterItem(ctx, st, cmp.Or(name, slug), admin); err != nil {
			slog.Error("starter item", "tenant", slug, "err", err)
		}
	}
	done := "/" + slug + "/"
	if owner.Login != "" {
		done += "?flash=" + url.QueryEscape(createdBy+" is its admin: they sign in at "+h.cfg.BaseURL+"/ and find it under Apps")
	}
	if existing || pending {
		return done, nil
	}
	if err := h.provision(ctx, slug, "create"); err != nil {
		return "", errPartial{errors.New("created, but provisioning didn't start: " + err.Error())}
	}
	return done, nil
}

// starterItem files a new app's first item, approved by its admin, so its
// first run (once the app is live) builds a basic site.
func starterItem(ctx context.Context, st *db.Store, name, admin string) error {
	id, err := st.CreateItem(ctx, "Build a basic site",
		"Turn the starter app into a basic site for "+name+": a home page with its name, a short description "+
			"to replace once we know more, and a clean, responsive layout that works in light and dark mode. "+
			"Keep it small; we'll ask for more on this board.", admin)
	if err != nil {
		return err
	}
	return st.SetApproved(ctx, id, true, admin)
}

// ownerOf turns a GitHub login or Google address into an app's created_by
// and its board admin: an address gets a login made from its local part.
func ownerOf(identity string) (string, tenant.Admin) {
	if at := strings.Index(identity, "@"); at > 0 {
		email := strings.ToLower(identity)
		return email, tenant.Admin{Login: memberLogin(identity[:at]), Email: email}
	}
	return identity, tenant.Admin{Login: identity}
}

// provision starts the provision job for one tenant, resetting its
// progress unless it's being deleted.
func (h *hub) provision(ctx context.Context, slug, action string) error {
	if action != "delete" {
		if err := h.reg.StartSteps(ctx, slug); err != nil {
			return err
		}
	}
	exec, err := h.provisioner.LaunchEnv(ctx, map[string]string{"TENANT": slug, "ACTION": action})
	if err != nil {
		slog.Error("provision", "tenant", slug, "err", err)
		return err
	}
	slog.Info("provisioning", "tenant", slug, "action", action, "execution", exec)
	return nil
}

// deleteApp tears an app down once its slug is typed to confirm: the
// provisioner removes its cloud resources and archives its repo. An existing
// repo's app only leaves the hub; its repo and deployment are untouched.
func (h *hub) deleteApp(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	msg := "Deleting " + slug
	t, err := h.reg.Tenant(r.Context(), slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if r.FormValue("confirm") != slug {
		msg = "Type the slug to delete " + slug
	} else if t.Existing || t.Status == "pending" {
		// Nothing was provisioned; a rejected app's slug stays taken.
		msg = "Removed " + slug + " from the hub"
		if t.Status == "pending" {
			msg = "Rejected " + slug
		}
		if err := h.reg.SetStatus(r.Context(), slug, "deleted", ""); err != nil {
			msg = err.Error()
		}
	} else if err := h.reg.SetStatus(r.Context(), slug, "deleting", ""); err != nil {
		msg = err.Error()
	} else if err := h.provision(r.Context(), slug, "delete"); err != nil {
		msg = "Delete didn't start: " + err.Error()
	}
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

// approve starts provisioning a creator's pending app.
func (h *hub) approve(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	ok, err := h.reg.Approve(r.Context(), slug)
	msg := "Approved " + slug + "; provisioning it"
	switch {
	case err != nil:
		slog.Error("approve", "tenant", slug, "err", err)
		msg = "Approving " + slug + " failed: " + err.Error()
	case !ok:
		msg = slug + " isn't waiting for approval"
	default:
		if err := h.provision(r.Context(), slug, "create"); err != nil {
			// failed, so the board's Provision (retry) and /admin's Provision can start it again
			h.reg.SetStatus(context.WithoutCancel(r.Context()), slug, "failed", "provisioning didn't start: "+err.Error())
			msg = "Approved " + slug + ", but provisioning didn't start: " + err.Error()
		} else if t, err := h.reg.Tenant(r.Context(), slug); err == nil {
			h.mailApproved(context.WithoutCancel(r.Context()), t)
		}
	}
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

// reprovision re-runs the provisioner, filling in whatever is missing.
func (h *hub) reprovision(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	t, err := h.reg.Tenant(r.Context(), slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if t.Existing {
		http.Redirect(w, r, "/admin?flash="+url.QueryEscape(slug+" is an existing repo; nothing to provision"), http.StatusSeeOther)
		return
	}
	if t.Status == "pending" {
		http.Redirect(w, r, "/admin?flash="+url.QueryEscape(slug+" is waiting for approval; approve it to provision it"), http.StatusSeeOther)
		return
	}
	msg := "Provisioning " + slug
	if err := h.provision(r.Context(), slug, "sync"); err != nil {
		msg = "Provisioning didn't start: " + err.Error()
	}
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

// appSpend is an app's last 30 days of agent cost against its limit.
type appSpend struct {
	tenant.Tenant
	Spent, Limit float64
	Pct          int    // of Limit, capped at 100
	Level        string // "near" from 80%, "over" at the limit
}

// spends lists every app's spend, nearest its limit first.
func (h *hub) spends(ctx context.Context, tenants []tenant.Tenant) (rows []appSpend, total float64) {
	for _, t := range tenants {
		row := appSpend{Tenant: t}
		if t.Status != "deleted" {
			if st, err := h.reg.Store(ctx, t.Slug); err != nil {
				slog.Warn("spend", "tenant", t.Slug, "err", err)
			} else {
				c, err := st.RunCosts(ctx)
				if err != nil {
					slog.Warn("spend", "tenant", t.Slug, "err", err)
				}
				if row.Limit, err = st.SpendLimit(ctx); err != nil {
					slog.Warn("spend limit", "tenant", t.Slug, "err", err)
				}
				row.Spent = c.Last30Days
			}
		}
		row.Pct, row.Level = spendLevel(row.Spent, row.Limit)
		total += row.Spent
		rows = append(rows, row)
	}
	slices.SortStableFunc(rows, func(a, b appSpend) int { return cmp.Compare(b.Pct, a.Pct) })
	return rows, total
}

func spendLevel(spent, limit float64) (int, string) {
	if limit <= 0 {
		return 0, ""
	}
	p := min(100, int(spent/limit*100))
	switch {
	case spent >= limit:
		return p, "over"
	case p >= 80:
		return p, "near"
	}
	return p, ""
}

func (h *hub) setLimits(w http.ResponseWriter, r *http.Request) {
	limit, err := dollars(r.FormValue("limit"))
	runs, rerr := strconv.Atoi(r.FormValue("max_runs"))
	if err != nil || rerr != nil || runs < 1 || runs > 50 {
		http.Redirect(w, r, "/admin?flash="+url.QueryEscape("Enter a spend limit of at least $0.01 and 1–50 runs"), http.StatusSeeOther)
		return
	}
	if err := h.reg.SetSettings(r.Context(), tenant.Settings{SpendLimit: limit, MaxRuns: runs}); err != nil {
		slog.Error("set settings", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	msg := fmt.Sprintf("All apps: $%.2f over 30 days, %d runs at a time", limit, runs)
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (h *hub) setTenantLimit(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	limit, err := dollars(r.FormValue("limit"))
	if err != nil {
		http.Redirect(w, r, "/admin?flash="+url.QueryEscape("Enter a spend limit of at least $0.01"), http.StatusSeeOther)
		return
	}
	rt, err := h.tenantFor(r.Context(), slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := rt.b.Store.SetSpendLimit(r.Context(), limit); err != nil {
		slog.Error("set spend limit", "tenant", slug, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	rt.gate.Activity() // raising the limit may release held work
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(fmt.Sprintf("%s: $%.2f over 30 days", slug, limit)), http.StatusSeeOther)
}

// dollars parses a spend limit: at least $0.01, under $1M.
func dollars(s string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(s), "$"), 64)
	if err != nil || !(v >= 0.01 && v < 1e6) {
		return 0, errors.New("bad limit")
	}
	return v, nil
}

func (h *hub) admin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenants, err := h.reg.Tenants(ctx)
	if err != nil {
		slog.Error("tenants", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	set, err := h.reg.Settings(ctx)
	if err != nil {
		slog.Error("settings", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	apps, total := h.spends(ctx, tenants)
	totalPct, totalLevel := spendLevel(total, set.SpendLimit)
	admins, err := h.reg.PlatformAdmins(ctx)
	if err != nil {
		slog.Error("platform admins", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var up map[string]any
	if h.upstream != nil {
		on, pr, err := h.reg.UpstreamSync(ctx)
		if err != nil {
			slog.Error("upstream sync", "err", err)
		}
		up = map[string]any{"Repo": h.cfg.Upstream, "Platform": h.cfg.Repo, "On": on, "PR": pr, "Lag": h.lag(ctx)}
	}
	creators, err := h.reg.Creators(ctx)
	if err != nil {
		slog.Error("creators", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.render(w, r, "admin", "Admin", map[string]any{"Apps": apps, "Admins": admins, "Upstream": up, "Creators": creators, "Mail": h.creatorMail(r, creators),
		"Settings": set, "Spent": total, "Pct": totalPct, "Level": totalLevel, "Billing": h.billing != nil})
}

// upstreamLag is how many of upstream's commits the platform repo lacks.
type upstreamLag struct {
	Known bool // false when GitHub couldn't say
	N     int
	More  bool // it lacks all of upstream's newest N
}

// lagTTL spaces out counting the platform repo's lag for /admin.
const lagTTL = 10 * time.Minute

// lag counts the commits on upstream's master the platform repo's master
// lacks, at most once per lagTTL; a failure isn't cached.
func (h *hub) lag(ctx context.Context) upstreamLag {
	h.behindMu.Lock()
	defer h.behindMu.Unlock()
	if h.behindOf.Known && time.Since(h.behindAt) < lagTTL {
		return h.behindOf
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, more, err := h.upstream.GitHub.Behind(ctx, h.cfg.Repo, "master", h.cfg.Upstream)
	if err != nil {
		slog.Error("upstream lag", "err", err)
		return upstreamLag{}
	}
	h.behindOf, h.behindAt = upstreamLag{Known: true, N: n, More: more}, time.Now()
	return h.behindOf
}

// signIns lists the last 30 days' sign-in attempts at every board, or one
// (?board=<slug>, "-" for none) or identity (?who=).
func (h *hub) signIns(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	board, who := r.URL.Query().Get("board"), strings.TrimSpace(r.URL.Query().Get("who"))
	list, err := h.reg.AllSignIns(ctx, board, who, time.Now().Add(-30*24*time.Hour))
	if err != nil {
		slog.Error("sign-ins", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	tenants, err := h.reg.Tenants(ctx)
	if err != nil {
		slog.Error("tenants", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.render(w, r, "signins", "Sign-ins", map[string]any{"SignIns": list, "Board": board, "Who": who, "Tenants": tenants})
}

func (h *hub) addAdmin(w http.ResponseWriter, r *http.Request) {
	login := strings.TrimSpace(r.FormValue("login"))
	if login == "" || strings.Contains(login, "@") {
		http.Redirect(w, r, "/admin?flash="+url.QueryEscape("login is a GitHub login, not an address"), http.StatusSeeOther)
		return
	}
	if err := h.reg.AddPlatformAdmin(r.Context(), login, r.FormValue("email")); err != nil {
		http.Redirect(w, r, "/admin?flash="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// addCreator lets a GitHub login or Google address create one app.
func (h *hub) addCreator(w http.ResponseWriter, r *http.Request) {
	identity := strings.TrimSpace(r.FormValue("identity"))
	msg := "Added " + identity + ": they can create one app from New app"
	if err := h.reg.AddCreator(r.Context(), identity, h.auth.SignedIn(r)); err != nil {
		msg = err.Error()
	} else if r.FormValue("email") == "on" {
		msg += ". " + h.mailCreator(r, identity)
	}
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

// emailCreator emails a creator's invite again.
func (h *hub) emailCreator(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(h.mailCreator(r, r.PathValue("identity"))), http.StatusSeeOther)
}

// creatorInvite tells a creator they may make an app and how to sign in.
func (h *hub) creatorInvite(email string) (subject, body string) {
	base := strings.TrimRight(h.cfg.BaseURL, "/")
	return "You can make an app on " + h.host,
		"I added you as a creator on " + h.host + ": you can make one app of your own. You ask for what you want on its board, and it's built and deployed for you.\n\n" +
			"Sign in at " + base + "/ with Google as " + email + ", then choose New app.\n"
}

// mailCreator emails identity's creator invite from the signed-in platform
// admin's Gmail and says how it went; a GitHub login has no address.
func (h *hub) mailCreator(r *http.Request, identity string) string {
	to := strings.ToLower(strings.TrimSpace(identity))
	if !strings.Contains(to, "@") {
		return identity + " has no email address to send to"
	}
	send := h.mail
	if send == nil {
		send = h.auth.Mail
	}
	subject, body := h.creatorInvite(to)
	from, err := send(r, to, subject, body)
	if err != nil {
		slog.Warn("creator invite mail", "to", to, "err", err)
		return "Couldn't email " + to + ": " + err.Error() + "; connect or reconnect Gmail below"
	}
	return "Emailed an invite to " + to + " from " + from
}

// creatorMail is /admin's Gmail state for creator invites: nil when the hub
// can't send mail, else the address invites go from ("" until connected) and
// a mailto: invite for each creator with an address.
func (h *hub) creatorMail(r *http.Request, creators []string) map[string]any {
	mailbox := h.mailbox
	if mailbox == nil {
		if !h.auth.CanMail() {
			return nil
		}
		mailbox = h.auth.Mailbox
	}
	links := map[string]string{}
	for _, c := range creators {
		if strings.Contains(c, "@") {
			subject, body := h.creatorInvite(c)
			q := url.Values{"subject": {subject}, "body": {body}}
			links[c] = "mailto:" + url.PathEscape(c) + "?" + strings.ReplaceAll(q.Encode(), "+", "%20")
		}
	}
	return map[string]any{"From": mailbox(r), "Links": links}
}

// removeCreator stops identity creating an app; an app they made stays.
func (h *hub) removeCreator(w http.ResponseWriter, r *http.Request) {
	identity := r.PathValue("identity")
	msg := "Removed " + identity + " from creators"
	if err := h.reg.RemoveCreator(r.Context(), identity); err != nil {
		msg = err.Error()
	}
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

// memberLogin turns an address's local part into a board login.
func memberLogin(local string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(local) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return "owner"
	}
	return b.String()
}

// setUpstream turns keeping the platform repo up with upstream on or off.
func (h *hub) setUpstream(w http.ResponseWriter, r *http.Request) {
	on := r.FormValue("on") == "true"
	msg := "No longer keeping up with " + h.cfg.Upstream
	if err := h.reg.SetUpstreamSync(r.Context(), on); err != nil {
		msg = err.Error()
	} else if on {
		msg = "Keeping up with " + h.cfg.Upstream
	}
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

// removeAdmin drops a platform admin; you can't remove yourself.
func (h *hub) removeAdmin(w http.ResponseWriter, r *http.Request) {
	login := r.PathValue("login")
	msg := "Removed " + login
	if me, _ := h.reg.PlatformAdmin(r.Context(), h.auth.SignedIn(r)); me.Login == login {
		msg = "You can't remove yourself"
	} else if err := h.reg.RemovePlatformAdmin(r.Context(), login); err != nil {
		msg = err.Error()
	}
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(msg), http.StatusSeeOther)
}

// health answers without the database: a cold Cloud SQL connection isn't an outage.
func (h *hub) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "sha": h.cfg.GitSHA})
}

// linkGitHub records identity's GitHub account on every live board they're a
// member of: it's the person's account, whichever board they connected it on.
func linkGitHub(ctx context.Context, reg *tenant.Registry, identity, github string) error {
	ts, err := reg.Tenants(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, t := range ts {
		if !t.Live() {
			continue
		}
		st, err := reg.Store(ctx, t.Slug)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if strings.Contains(identity, "@") {
			err = st.LinkGitHubByEmail(ctx, identity, github)
		} else {
			err = st.LinkGitHub(ctx, identity, github)
		}
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			errs = append(errs, fmt.Errorf("%s: %w", t.Slug, err))
		}
	}
	return errors.Join(errs...)
}
