package board

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nkirsch/auto-builder/internal/db"
	"github.com/nkirsch/auto-builder/internal/gate"
	"github.com/nkirsch/auto-builder/internal/github"
)

// An admin reply on a merged item reopens it now, keeping the merge so the
// ship-checker still reports it shipping; on a building item, once it ships.
func TestAdminReplyOnMergedReopensNow(t *testing.T) {
	ctx := context.Background()
	b, _ := dbBoard(t)
	s := b.Store
	admin := db.Member{Login: "nkirsch", Role: "admin"}
	merged := func(title string) string {
		id, _ := s.CreateItem(ctx, title, "x", "alice")
		s.SetApproved(ctx, id, true, "nkirsch")
		s.SetPR(ctx, id, 7)
		s.MarkMerged(ctx, id, "abc123")
		return strconv.Itoa(id)
	}
	followUp, member := merged("Dark mode"), merged("Light mode")

	w := postReply(b, admin, followUp, "also the footer, please")
	if loc, _ := url.Parse(w.Header().Get("Location")); loc.Query().Get("m") != "Reopened" {
		t.Errorf("flash %q", loc.Query().Get("m"))
	}
	if it, _ := s.Item(ctx, 1); it.Status != "open" || it.PRNumber != nil || it.MergeSHA != "abc123" || !it.Approved {
		t.Fatalf("after the reply: %s pr %v merge %q approved %v", it.Status, it.PRNumber, it.MergeSHA, it.Approved)
	}
	if g, _ := s.GateState(ctx); !g.NewActivity || !g.ApprovedOpen {
		t.Errorf("gate doesn't see the follow-up: %+v", g)
	}
	postReply(b, db.Member{Login: "alice", Role: "member"}, member, "thanks!")
	// A reply while it builds reopens it once shipped too: the run won't see it.
	building, _ := s.CreateItem(ctx, "Sound", "x", "alice")
	s.SetPR(ctx, building, 9)
	w = postReply(b, admin, strconv.Itoa(building), "the sound clunks")
	if loc, _ := url.Parse(w.Header().Get("Location")); loc.Query().Get("m") != "Reopens once shipped" {
		t.Errorf("building flash %q", loc.Query().Get("m"))
	}
	s.MarkMerged(ctx, building, "abc123")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/compare/"):
			w.Write([]byte(`{"status":"behind"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	var notes []string
	ship := &gate.Shipper{Store: s, GitHub: github.New(srv.URL, ""), Repo: "o/r", GitSHA: "live",
		Reply: func(_ context.Context, it db.Item, body string) error {
			notes = append(notes, strconv.Itoa(it.ID)+": "+body)
			return nil
		}}
	if err := ship.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.Item(ctx, 1); it.Status != "open" || it.MergeSHA != "" || !it.Approved {
		t.Errorf("follow-up item: %s merge %q approved %v", it.Status, it.MergeSHA, it.Approved)
	}
	if it, _ := s.Item(ctx, 2); it.Status != "shipped" {
		t.Errorf("member-replied item: %s", it.Status)
	}
	if it, _ := s.Item(ctx, building); it.Status != "open" {
		t.Errorf("building-replied item: %s", it.Status)
	}
	slices.Sort(notes)
	want := []string{"1: Shipped in abc123.", "2: Shipped in abc123.", "3: Shipped in abc123. Reopened for the follow-up above."}
	if strings.Join(notes, "\n") != strings.Join(want, "\n") {
		t.Errorf("notes:\n%s", strings.Join(notes, "\n"))
	}
	// The next tick says nothing more; the follow-up's own PR ships it once, without reopening.
	notes = nil
	ship.Check(ctx)
	s.SetPR(ctx, 1, 8)
	s.MarkMerged(ctx, 1, "def456")
	ship.Check(ctx)
	if it, _ := s.Item(ctx, 1); it.Status != "shipped" {
		t.Errorf("second ship: %s", it.Status)
	}
	if strings.Join(notes, "\n") != "1: Shipped in def456." {
		t.Errorf("later notes:\n%s", strings.Join(notes, "\n"))
	}
}

// A follow-up's PR can open before the earlier merge ships; that merge is
// still reported, and the new PR's merge replaces it.
func TestEarlierMergeShipsWhileBuilding(t *testing.T) {
	ctx := context.Background()
	b, _ := dbBoard(t)
	s := b.Store
	id, _ := s.CreateItem(ctx, "Dark mode", "x", "alice")
	s.SetApproved(ctx, id, true, "nkirsch")
	s.SetPR(ctx, id, 7)
	s.MarkMerged(ctx, id, "abc123")
	if reopened, _, err := s.FollowUp(ctx, id); err != nil || !reopened {
		t.Fatalf("follow-up on merged: %v %v", reopened, err)
	}
	s.SetPR(ctx, id, 8)
	contains := "diverged"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/compare/"):
			w.Write([]byte(`{"status":"` + contains + `"}`))
		case r.URL.Path == "/repos/o/r/pulls/8":
			w.Write([]byte(`{"number":8,"state":"open","head":{"sha":""}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	var notes []string
	ship := &gate.Shipper{Store: s, GitHub: github.New(srv.URL, ""), Repo: "o/r", GitSHA: "live",
		Reply: func(_ context.Context, it db.Item, body string) error {
			notes = append(notes, body)
			return nil
		}}
	if err := ship.Check(ctx); err != nil || len(notes) != 0 {
		t.Fatalf("not live yet: %v %v", notes, err)
	}
	contains = "behind"
	if err := ship.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.Item(ctx, id); it.Status != "building" || it.MergeSHA != "" || strings.Join(notes, "|") != "Shipped in abc123." {
		t.Errorf("after the earlier merge shipped: %s %q %v", it.Status, it.MergeSHA, notes)
	}
}
