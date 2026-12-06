package gate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"

	"github.com/nkirsch/auto-builder/internal/db"
	"github.com/nkirsch/auto-builder/internal/github"
)

// Shipper moves building → merged → shipped from GitHub state and the
// server's own GIT_SHA. It is deterministic; no agent involved.
type Shipper struct {
	Store  *db.Store
	GitHub *github.Client
	Repo   string
	GitSHA string
	// Deployed, when set, reports the live SHA instead of GitSHA: a tenant's
	// app deploys apart from this server (TENANCY.md).
	Deployed func(ctx context.Context) (string, error)
	// Reply posts a bot reply on an item.
	Reply func(ctx context.Context, it db.Item, body string) error
	// Release, when set (a repo that deploys on release), cuts a release of
	// the default branch's head; an UrgentTag item's merge calls it so the
	// fix deploys without waiting for Release now.
	Release func(ctx context.Context) error
}

// UrgentTag marks an item whose merge cuts a release on a repo that deploys
// on release. The agent can't set it (mcp's set_tags refuses it).
const UrgentTag = "urgent"

func (s *Shipper) Check(ctx context.Context) error {
	if err := s.adopt(ctx); err != nil {
		slog.Warn("adopt merged PRs", "err", err)
	}
	items, err := s.Store.Items(ctx, "building", "merged")
	if err != nil {
		return err
	}
	var errs []error
	for _, it := range items {
		if err := s.checkItem(ctx, it); err != nil {
			errs = append(errs, fmt.Errorf("item %d: %w", it.ID, err))
		}
	}
	// Items an admin's follow-up reopened while merged: report that merge shipping.
	earlier, err := s.Store.EarlierMerges(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, it := range earlier {
		if err := s.shipEarlier(ctx, it); err != nil {
			errs = append(errs, fmt.Errorf("item %d: %w", it.ID, err))
		}
	}
	return errors.Join(errs...)
}

// closesItem finds the "Closes board item #N" a PR's body opens with.
var closesItem = regexp.MustCompile(`(?i)\bclose[sd]? board item #(\d+)`)

// adoptDepth is how many recently closed PRs adopt looks through.
const adoptDepth = 30

// adopt links open items to PRs merged outside a run (by hand, or another
// agent) whose body closes them, so they move to merged and ship like a
// run's. A PR merged before the item last changed is skipped: that's an
// earlier merge a follow-up reopened.
func (s *Shipper) adopt(ctx context.Context) error {
	open, err := s.Store.Items(ctx, "open")
	if err != nil || len(open) == 0 {
		return err
	}
	byID := make(map[int]db.Item, len(open))
	for _, it := range open {
		byID[it.ID] = it
	}
	prs, err := s.GitHub.MergedPRs(ctx, s.Repo, adoptDepth)
	if err != nil {
		return err
	}
	var errs []error
	for _, pr := range prs {
		for _, m := range closesItem.FindAllStringSubmatch(pr.Body, -1) {
			id, _ := strconv.Atoi(m[1])
			it, ok := byID[id]
			if !ok || pr.SHA == it.MergeSHA || pr.MergedAt.Before(it.UpdatedAt) {
				continue
			}
			delete(byID, id)
			if err := s.Store.SetPR(ctx, id, pr.Number); err != nil {
				errs = append(errs, fmt.Errorf("item %d: %w", id, err))
				continue
			}
			slog.Info("item adopted a merged PR", "item", id, "pr", pr.Number)
		}
	}
	return errors.Join(errs...)
}

// shipEarlier posts "Shipped in …" for the merge an open or building item
// carried when a follow-up reopened it, once that merge is live.
func (s *Shipper) shipEarlier(ctx context.Context, it db.Item) error {
	live, ok, err := s.live(ctx, it.MergeSHA)
	if err != nil || !ok {
		return err
	}
	if cleared, err := s.Store.ShippedEarlier(ctx, it.ID, it.MergeSHA); err != nil || !cleared {
		return err
	}
	slog.Info("earlier merge shipped", "item", it.ID, "sha", it.MergeSHA)
	return s.Reply(ctx, it, s.shippedNote(ctx, live, it.MergeSHA))
}

// live reports whether the deployed commit contains sha, and that commit.
func (s *Shipper) live(ctx context.Context, sha string) (string, bool, error) {
	live := s.GitSHA
	if s.Deployed != nil {
		var err error
		if live, err = s.Deployed(ctx); err != nil {
			return "", false, fmt.Errorf("deployed sha: %w", err)
		}
	}
	if sha == "" || live == "" || live == "dev" {
		return live, false, nil
	}
	ok, err := s.GitHub.Contains(ctx, s.Repo, live, sha)
	return live, ok, err
}

func (s *Shipper) checkItem(ctx context.Context, it db.Item) error {
	switch it.Status {
	case "building":
		if it.PRNumber == nil {
			return nil
		}
		pr, err := s.GitHub.PR(ctx, s.Repo, *it.PRNumber)
		if err != nil {
			return err
		}
		switch {
		case pr.Merged:
			if err := s.Store.MarkMerged(ctx, it.ID, pr.MergeCommitSHA); err != nil {
				return err
			}
			slog.Info("item merged", "item", it.ID, "pr", pr.Number, "sha", pr.MergeCommitSHA)
			it.Status, it.MergeSHA = "merged", pr.MergeCommitSHA
			if s.Release != nil && slices.Contains(it.Tags, UrgentTag) {
				if err := s.Release(ctx); err != nil {
					return fmt.Errorf("release urgent PR %d: %w", pr.Number, err)
				}
				slog.Info("urgent item released", "item", it.ID, "pr", pr.Number)
			}
			return s.ship(ctx, it)
		case pr.State == "closed":
			if err := s.Store.PRClosed(ctx, it.ID); err != nil {
				return err
			}
			note := fmt.Sprintf("PR #%d was closed without merging.", pr.Number)
			if err := s.Store.SetBlocked(ctx, it.ID, note, false); err != nil {
				return err
			}
			return s.Reply(ctx, it, fmt.Sprintf("PR #%d was closed without merging; this is open again.", pr.Number))
		case it.Blocked == "" && pr.Head.SHA != "":
			failed, err := s.GitHub.ChecksFailed(ctx, s.Repo, pr.Head.SHA)
			if err != nil || !failed {
				return err
			}
			slog.Info("item blocked: CI failed", "item", it.ID, "pr", pr.Number)
			return s.Store.SetBlocked(ctx, it.ID, fmt.Sprintf("CI failed on PR #%d.", pr.Number), false)
		}
	case "merged":
		return s.ship(ctx, it)
	}
	return nil
}

func (s *Shipper) ship(ctx context.Context, it db.Item) error {
	live, ok, err := s.live(ctx, it.MergeSHA)
	if err != nil || !ok {
		return err
	}
	if err := s.Store.MarkShipped(ctx, it.ID); err != nil {
		return err
	}
	slog.Info("item shipped", "item", it.ID, "sha", it.MergeSHA)
	note := s.shippedNote(ctx, live, it.MergeSHA)
	// An admin replied while it was building: their follow-up reopens it now.
	if reopened, err := s.Store.ReopenShipped(ctx, it.ID); err != nil {
		return err
	} else if reopened {
		slog.Info("item reopened on ship", "item", it.ID)
		note += " Reopened for the follow-up above."
	}
	return s.Reply(ctx, it, note)
}

// shippedNote names the live deploy's version and the item's merge, e.g.
// "Shipped in v26.10.25-3 (abc1234).", or the merge alone when the lookup fails.
func (s *Shipper) shippedNote(ctx context.Context, live, sha string) string {
	v, err := s.GitHub.Version(ctx, s.Repo, live)
	if err != nil {
		slog.Warn("ship version", "live", live, "err", err)
		return "Shipped in " + short(sha) + "."
	}
	return fmt.Sprintf("Shipped in %s (%s).", v, short(sha))
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
