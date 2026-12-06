package gate

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nkirsch/auto-builder/internal/github"
)

func TestShippedNote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/commits/abcdef123456":
			w.Write([]byte(`{"commit":{"committer":{"date":"2026-10-25T03:04:05Z"}}}`))
		case "/repos/o/r/git/matching-refs/tags/v":
			w.Write([]byte(`[{"ref":"refs/tags/v26.10.24-2","object":{"sha":"abcdef123456"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := &Shipper{GitHub: github.New(srv.URL, ""), Repo: "o/r"}

	if got := s.shippedNote(context.Background(), "abcdef123456", "abcdef123456"); got != "Shipped in v26.10.24-2 (abcdef1)." {
		t.Fatalf("note = %q", got)
	}
	if got := s.shippedNote(context.Background(), "unknown", "0123456789"); got != "Shipped in 0123456." {
		t.Fatalf("fallback note = %q", got)
	}
}

// TestUrgentRelease: on a repo that deploys on release, merging an #urgent
// item's PR cuts a release; other merges wait for Release now.
func TestUrgentRelease(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/1":
			w.Write([]byte(`{"number":1,"state":"closed","merged":true,"merge_commit_sha":"aaa"}`))
		case "/repos/o/r/pulls/2":
			w.Write([]byte(`{"number":2,"state":"closed","merged":true,"merge_commit_sha":"bbb"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	plain, _ := st.CreateItem(ctx, "Tweak", "", "alice")
	urgent, _ := st.CreateItem(ctx, "Site down", "", "alice")
	st.SetTags(ctx, urgent, []string{"bug", UrgentTag}, false)
	st.SetPR(ctx, plain, 1)
	st.SetPR(ctx, urgent, 2)

	releases := 0
	s := &Shipper{Store: st, GitHub: github.New(srv.URL, ""), Repo: "o/r",
		Release: func(context.Context) error { releases++; return nil }}
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if releases != 1 {
		t.Fatalf("releases = %d, want 1 (the urgent item's)", releases)
	}
	for _, id := range []int{plain, urgent} {
		if it, _ := st.Item(ctx, id); it.Status != "merged" {
			t.Fatalf("item %d status = %q", id, it.Status)
		}
	}
	// Already merged: a later tick doesn't release again.
	if err := s.Check(ctx); err != nil || releases != 1 {
		t.Fatalf("second check: releases = %d, %v", releases, err)
	}
}

// TestAdoptMergedPR: a PR merged outside a run whose body closes an open
// item moves it to merged; one merged before the item last changed (an
// earlier merge a follow-up reopened) doesn't.
func TestAdoptMergedPR(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	earlier := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls":
			fmt.Fprintf(w, `[
				{"number":7,"body":"Closes board item #1.\n\n- stuff","merged_at":%q,"merge_commit_sha":"aaa"},
				{"number":8,"body":"closes board item #2","merged_at":%q,"merge_commit_sha":"bbb"},
				{"number":9,"body":"Closes board item #3.","merged_at":null}]`, later, earlier)
		case "/repos/o/r/pulls/7":
			w.Write([]byte(`{"number":7,"state":"closed","merged":true,"merge_commit_sha":"aaa"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	adopted, _ := st.CreateItem(ctx, "Game", "", "alice")
	reopened, _ := st.CreateItem(ctx, "Follow-up", "", "alice")
	unmerged, _ := st.CreateItem(ctx, "Closed PR", "", "alice")

	s := &Shipper{Store: st, GitHub: github.New(srv.URL, ""), Repo: "o/r"}
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if it, _ := st.Item(ctx, adopted); it.Status != "merged" || it.PRNumber == nil || *it.PRNumber != 7 || it.MergeSHA != "aaa" {
		t.Errorf("adopted item: %s pr %v sha %q", it.Status, it.PRNumber, it.MergeSHA)
	}
	for _, id := range []int{reopened, unmerged} {
		if it, _ := st.Item(ctx, id); it.Status != "open" || it.PRNumber != nil {
			t.Errorf("item %d: %s pr %v, want open", id, it.Status, it.PRNumber)
		}
	}
}
