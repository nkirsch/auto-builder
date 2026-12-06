// Command provision is the extreme-provision Cloud Run Job: it creates or
// syncs one tenant's resources (TENANCY.md) and records the outcome in
// control.tenants. Deterministic; no agent. Its work comes from the control
// database's queue (tenant.ClaimProvision), which the hub fills before
// starting the job; a job with no database only merges upstream. TENANT and
// ACTION in the job's own environment are for running it by hand.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/nkirsch/auto-builder/internal/db"
	"github.com/nkirsch/auto-builder/internal/github"
	"github.com/nkirsch/auto-builder/internal/tenant"
	"github.com/nkirsch/auto-builder/internal/upstream"
)

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" && v != "unset" {
		return v
	}
	return def
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(); err != nil {
		slog.Error("provision", "err", err)
		os.Exit(1)
	}
}

func run() error {
	slug, action := env("TENANT", ""), env("ACTION", "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	queued := slug == "" && action == ""
	if queued && env("DATABASE_URL", "") == "" {
		action = "upstream" // a job kept only for upstream merges
	}
	if action == "upstream" {
		return mergePlatform(ctx)
	}
	reg, err := tenant.Open(ctx, env("DATABASE_URL", ""))
	if err != nil {
		return err
	}
	defer reg.Close()
	if queued {
		if slug, action, err = reg.ClaimProvision(ctx); errors.Is(err, db.ErrNotFound) {
			slog.Info("nothing queued")
			return nil
		} else if err != nil {
			return err
		}
		if action == "upstream" {
			return mergePlatform(ctx)
		}
	} else if action == "" {
		action = "create"
	}
	if !tenant.WellFormed(slug) || (action == "create" && tenant.ValidSlug(slug) != nil) || (action != "create" && action != "sync" && action != "delete") {
		return fmt.Errorf("%w: TENANT=<slug> ACTION=create|sync|delete, or ACTION=upstream", errUsage)
	}
	t, err := reg.Tenant(ctx, slug)
	if err != nil {
		return fmt.Errorf("tenant %s: %w", slug, err)
	}
	if t.Existing {
		return fmt.Errorf("%w: %s is an existing repo, never provisioned", errUsage, slug)
	}
	app, err := github.NewApp(env("GH_APP_ID", ""), env("GH_APP_INSTALLATION_ID", ""), env("GH_APP_PRIVATE_KEY", ""))
	if err != nil || app == nil {
		return fmt.Errorf("GitHub App: %v", err)
	}
	org := env("TENANT_ORG", "")
	p := &Provisioner{
		Project: env("GCP_PROJECT", ""), Region: env("GCP_REGION", "us-central1"),
		Domain: env("APP_DOMAIN", "extreme.org"), Zone: env("DNS_ZONE", "extreme-org"),
		Pool: env("WIF_POOL", "extreme"), Provider: env("WIF_PROVIDER", "github"),
		Template: env("TEMPLATE_REPO", org+"/extreme-template"),
		GitHub:   github.ForApp(app),
		Token: func(ctx context.Context) (string, error) {
			tok, _, err := app.Mint(ctx)
			return tok, err
		},
		Shell: execShell{}, Label: env("BILLING_LABEL", ""),
		RepoCreated: func(ctx context.Context) error { return reg.SetRepoCreated(ctx, slug) },
		Report: func(ctx context.Context, step, state, errText string) {
			if err := reg.SetStep(ctx, slug, step, state, errText); err != nil {
				slog.Error("record step", "step", step, "err", err)
			}
		},
	}
	if action == "delete" {
		slog.Info("deleting", "tenant", slug, "repo", t.Repo)
		if err := p.Delete(ctx, t); err != nil {
			if serr := reg.SetStatus(context.WithoutCancel(ctx), slug, "deleting", err.Error()); serr != nil {
				slog.Error("record failure", "err", serr)
			}
			return err
		}
		return reg.SetStatus(ctx, slug, "deleted", "")
	}
	if err := reg.SetStatus(ctx, slug, "provisioning", ""); err != nil {
		return err
	}
	p.Report(ctx, "Job started", "done", "")
	slog.Info("provisioning", "tenant", slug, "action", action, "repo", t.Repo)
	if err := p.Create(ctx, t); err != nil {
		if serr := reg.SetStatus(context.WithoutCancel(ctx), slug, "failed", err.Error()); serr != nil {
			slog.Error("record failure", "err", serr)
		}
		return err
	}
	// The hub's tick makes it ready once the app answers on its domain,
	// which waits on DNS and the certificate (up to an hour).
	slog.Info("provisioned", "tenant", slug)
	p.Report(ctx, "DNS and certificate", "running", "")
	return reg.SetStatus(ctx, slug, "securing", "")
}

// mergePlatform merges UPSTREAM into an upstream-<sha> branch of
// PLATFORM_REPO; the hub opens the PR and lands it on green CI.
func mergePlatform(ctx context.Context) error {
	repo, up := env("PLATFORM_REPO", ""), env("UPSTREAM", "")
	if repo == "" || up == "" {
		return fmt.Errorf("%w: ACTION=upstream needs PLATFORM_REPO and UPSTREAM", errUsage)
	}
	app, err := github.NewApp(env("GH_APP_ID", ""), env("GH_APP_INSTALLATION_ID", ""), env("GH_APP_PRIVATE_KEY", ""))
	if err != nil || app == nil {
		return fmt.Errorf("GitHub App: %v", err)
	}
	token, _, err := app.MintFor(ctx, repo, github.UpstreamPermissions)
	if err != nil {
		return err
	}
	name, email, err := app.BotIdentity(ctx)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "platform")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// The token goes in an env-only header, never argv or .git/config.
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader", "GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+auth,
		"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email, "GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email)
	branch, err := upstream.Merge(ctx, execShell{}, env, dir+"/repo", repo, up, "master")
	if err != nil {
		return err
	}
	slog.Info("upstream merged", "repo", repo, "upstream", up, "branch", branch)
	return nil
}

// execShell runs commands for real, logging each one.
type execShell struct{}

func (execShell) Run(ctx context.Context, env []string, args ...string) (string, error) {
	slog.Info("run", "cmd", strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}
