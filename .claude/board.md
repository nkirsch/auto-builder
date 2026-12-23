# The board (shared by upstream and forks)

Upstream `nkirsch/auto-builder` owns this file; forks import it from their own
`CLAUDE.md` with `@.claude/board.md` and never edit it.

Self-building board: members file asks, the admin approves, a Claude Code
agent (Cloud Run Job) builds approved items into PRs and merges them on green
CI; the server marks items shipped once its own `GIT_SHA` contains the merge.
`DESIGN.md` is the spec — read it before changing behaviour.

## Layout

- `cmd/builder` — server: board UI, `/mcp`, runner API, `/api/gate/tick`, `/health` under `BASE_URL`'s path; the static site from `SITE_DIR` at every other path (`site.go`); with `TENANCY=on`, the multi-tenant hub (`tenancy.go`, pages in `web/hub/`) mounting each tenant's board at `/<slug>/`
- `cmd/builder/visitor.go` — the server's outermost handler, for `VISITOR_COOKIE` (`app.defaults.env`: `off`, the default, does nothing): a browser's page request (GET accepting `text/html`, not `/health`, no `notrack=1` cookie) gets a visitor ID if it has none (12 hex, HttpOnly, Secure, SameSite=Lax, 400 days) and a JSON `visitor` line on stdout (`v`, `new`, `ip`, `ua`, `host`, `path`). The cookie is named for the request host's site domain, its last two labels: `iterate.example.org` → `example_v`; IP addresses and one-label hosts get none. `domain` sets it with `Domain=<site domain>`, shared with that domain's other sites; `host` sets it host-only. Two labels are wrong under a suffix like `co.uk`: such a hub uses `host`
- `cmd/provision` — multi-tenant mode's provision job: one app's repo, accounts, service, domain (`gcloud` + the App)
- `cmd/hub` — CLI over hubs' tenant API (bearer `ADMIN_TOKEN`): `hub` (`/admin/hubs` in a terminal), `hub add [-run] BOARD TITLE [BODY]`, `hub run BOARD`; hubs from `~/.config/hub/hubs` (`go install ./cmd/hub`)
- `cmd/runner` — job entrypoint: claim → App token → clone → `claude -p /build-board` → finish (installs `commands.go`'s embedded `/build-board` when the repo has none)
- `internal/db` — pgx pool, embedded migrations (`migrations/NNN_*.sql`, append-only), all queries
- `internal/tenant` — multi-tenant mode: control schema (own migrations), tenant registry, one pool shared by every tenant schema `t_<slug>` (`db.Schema` sets `search_path` per connection)
- `internal/auth` — GitHub, Google or Apple sign-in (Google and Apple match `members.email`; Apple in `apple.go`), HMAC session cookie, `Require`/`RequireAdmin`, `Bearer`; `/auth/app` hands a session to the Iterate iOS app (`app.go`: Safari sheet → PKCE-bound code at `iterate://auth` → `/auth/app/redeem` sets the cookie in its web views); `ShareToken` signs an item's Share link (`?s=`), whose signed-out login page previews the item's title and opening message (plain item URLs stay generic); admins' connected Gmail for emailing invites (`gmail.go`)
- `internal/board` — page handlers, markdown (goldmark, raw HTML escaped), mentions; templates link via `{{base}}`
- `internal/gate` — `Decide` policy, Cloud Run Job launcher, ship-checker
- `cmd/builder/oauth.go`, `hub_mcp.go` — multi-tenant mode's `/mcp` for people: OAuth 2.1 (the hub's own sign-in decides who you are; see `TENANCY.md`) and one person's tools; `/mcp` picks by token, so a run token only ever gets the agent tools
- `internal/chat` — Claude for the board's Chat (`/chat`, the item page's Ask Claude box): a Messages API tool loop and per-model cost; the pages and tools are `internal/board/chat.go` (`DESIGN.md` "Chat")
- `internal/board/assistant.go` — `ASSISTANT_NAME` (`app.defaults.env`, default `Claude`): what pages, flash messages, pushes and the chat call the assistant. Templates name it with `{{assistant}}` and `{{agent}}` ("Claude Code", or the name), never literally; with another name the chat's system prompt and the runner's agent (`--append-system-prompt`, no attribution lines on commits and PRs) keep the model and its maker to themselves, and the admin page's model values drop the vendor prefix
- `internal/mcp` — agent tools (`list_items`, `get_item`, `reply`, `set_pr`, `set_tags`, `close_item`, `file_item`, `deploy_status`)
- `hubauth` — public client for apps signing in through their hub (`TENANCY.md` "App sign-in"); the hub's side is `cmd/builder/sso.go` at `auth.<APP_DOMAIN>`
- `internal/billing` — multi-tenant billing (`TENANCY.md` "Billing"): pricing, the Cloud Billing export in BigQuery, Stripe invoices, Checkout and webhook; the hub's side is `cmd/builder/billing.go`, `/admin/billing`, and the self-serve plan's `cmd/builder/plan.go` (`/billing`, `/apps`)
- `internal/github` — App JWT/installation tokens, PR, compare; `internal/store` — GCS (JSON API) or local dir; `internal/notify` — admin push via signal.nick.org (`SIGNAL_URL`)
- `web/` — embedded templates + CSS (no JS build); branding only in `templates/brand.html` + `static/brand.css`
- `.claude/commands/build-board.md` — the agent's instructions; `.claude/site.md` — the per-site part
- `config.toml`, `layouts/`, … — the Hugo site served at `/` when `BASE_URL` has a path
- `app.defaults.env` — every per-site setting with upstream's value (name, URL, Hugo version, `SERVE_SITE`, `DEPLOY_ON` push/release/none, `ISSUE_SYNC`, `VISITOR_COOKIE`, `ASSISTANT_NAME`, local Postgres); `app.env` — this site's overrides. Read by `board.mk` and the workflows
- `board.mk` — board make targets; a site's `Makefile` includes it
- `infra/bootstrap.sh` — idempotent GCP + GitHub setup; `infra/tenancy.sh` — the same for multi-tenant mode's platform; `infra/secrets.sh` — combined secrets (one JSON secret per service, expanded by `internal/secretenv`; DESIGN.md "Secrets"): set or list a secret's keys
- `TENANCY.md` — multi-tenant mode (off unless `TENANCY=on`), deployed by `extreme-dot-org/extreme`
- `docs/hub.dot` (rendered `docs/hub.png`) — a multi-tenant hub and the services it talks to

## Develop

```bash
make db-up      # Postgres 17 in Docker (on $DOCKER_HOST's host, else localhost; port and name from app*.env)
make test       # go test ./... with TEST_DATABASE_URL
make build      # build the site into public/
DEV_LOGIN=nkirsch make run   # site at localhost:8080/, board at /iterate, signed in as DEV_LOGIN, LAUNCHER=none
```

DB tests skip without `TEST_DATABASE_URL` and truncate tables — never point it at a real database. Packages share it, so run `go test -p 1 ./...`.

## Rules

- `hugo --minify && go vet ./... && go test -p 1 ./...` before every PR. New behaviour gets a test.
- New schema = new migration file; never edit an applied one.
- Human actions bump `items.human_activity_at`; bot actions must not (the gate depends on it).
- Server-rendered HTML forms with POST-redirect-GET; no client JS frameworks.
- Secrets come from env (Secret Manager on Cloud Run); the value `unset` means not configured. Most live in one combined JSON secret per service (DESIGN.md "Secrets"); change a value only with `infra/secrets.sh PROJECT SECRET KEY < value` (it destroys the old version, since every kept version is billed), never `gcloud secrets versions add` on a combined secret, then roll the service (and jobs mounting it) to a new revision. Before deleting any secret, check every service and job in every region.

## Deploy

`deploy.yml`, on push to `master` (`DEPLOY_ON=push`), a published release (`release`), or never (`none`):
CI, amd64-only images (no arm64: Cloud Run runs amd64) to Artifact Registry, a `vYY.M.D-N` tag passed
as `VERSION`, `gcloud run deploy $SERVICE`, `gcloud run jobs update $JOB` (repo variables; WIF auth),
then a push via signal.nick.org if `SIGNAL_URL` is set.

## Forks

The hubs are git-level forks that keep up with upstream on their own: with "Keep up with upstream" on (hub `/admin`), each tick merges upstream's new commits through an `upstream-<sha7>` PR (merge commit) and, on `RELEASES=true`, cuts a release so it deploys, usually within the hour (`DESIGN.md`, "Keeping up with upstream"). `make merge-upstream` does the same by hand. The forks:
`extreme-dot-org/extreme` (extreme.org, the multi-tenant example: settings and docs only)
and a few private hubs. Their apps are plain repos (no board code) on the hubs' boards; `builder.extreme.org`
(this repo's board) is the one single board left.
Each hub's `GET /api/overview` (bearer `STATS_TOKEN`) lists its boards with health,
unreleased commits, failed runs and items needing attention; `/admin/hubs` shows every hub's at once.
A fork owns `app.env`, `CLAUDE.md`, `README.md` (once it writes one), `.claude/site.md`, branding, its site, and appended sections of
`DESIGN.md`; everything else is upstream's, so merges don't conflict. `.gitattributes` marks the
fork-owned files `merge=ours`, so when upstream changes one too the fork keeps its copy. Upstream adds new settings to
`app.defaults.env`, board docs here, and never edits `app.env`.
