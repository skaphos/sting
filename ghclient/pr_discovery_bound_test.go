// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/model"
)

// The any and closed bases select lifecycle actions, so search discovery is
// bounded below by updated_at (window start less a one-day margin) and never
// above; the explicit bases keep their own ranged qualifier.
func TestPRActivitySearchQualifierPerBasis(t *testing.T) {
	for basis, want := range map[string]string{
		"any":     "created:<=2026-08-26 updated:>=2026-08-17",
		"closed":  "created:<=2026-08-26 updated:>=2026-08-17",
		"created": "created:2026-08-17..2026-08-26",
		"updated": "updated:2026-08-17..2026-08-26",
		"merged":  "merged:2026-08-17..2026-08-26",
	} {
		q, err := config.Default().ResolvePRs(config.PRRequest{Author: "octocat", TimeBasis: basis}, prClock)
		if err != nil {
			t.Fatal(err)
		}
		queries, err := activitySearchQueries(q)
		if err != nil {
			t.Fatal(err)
		}
		if len(queries) != 1 || !strings.Contains(queries[0], " "+want+" ") {
			t.Errorf("basis %s query = %q, want qualifier %q", basis, queries, want)
		}
		if basis != "any" && basis != "closed" && strings.Contains(queries[0], "updated:>=") {
			t.Errorf("basis %s gained a lifecycle bound: %q", basis, queries[0])
		}
	}
}

// A bounded search run says so, even when every returned record is live.
func TestPRActivitySearchDisclosesDiscoveryBound(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		prJSON(t, w, map[string]any{"total_count": 0, "incomplete_results": false, "items": []any{}})
	})
	c, err := New("", f.server.URL+"/", 100)
	if err != nil {
		t.Fatal(err)
	}
	q, err := config.Default().ResolvePRs(config.PRRequest{Author: "octocat"}, prClock)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.CollectPRs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range got.Disclosures {
		if d.Kind == "history-bounded" {
			found = true
			if strings.Contains(d.Reason, "0 record(s)") || !strings.Contains(d.Reason, "Discovery did not read") {
				t.Errorf("discovery bound misreported: %q", d.Reason)
			}
		}
	}
	if !found || got.Truncated || !got.Coverage.DiscoveryComplete {
		t.Fatalf("bounded search: found=%v coverage=%+v", found, got.Coverage)
	}
}

// Repository listing pages by most recent update and keeps paging while every
// record is live, then stops on the first page that reaches the window start:
// pages behind it cannot hold an in-window action, so they are never requested.
func TestPRListingStopsPagingAtWindowStart(t *testing.T) {
	listed := []int{}
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/pulls") {
			prJSON(t, w, []any{})
			return
		}
		if got := r.URL.Query().Get("sort") + " " + r.URL.Query().Get("direction"); got != "updated desc" {
			t.Errorf("listing order = %q, want updated desc", got)
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		listed = append(listed, page)
		items := []any{}
		for i := 1; i <= 2; i++ {
			p := prPayload(page*10 + i)
			p["created_at"] = "2026-08-20T00:00:00Z"
			p["updated_at"] = "2026-08-24T00:00:00Z"
			if page == 2 && i == 2 { // first record last touched before the window
				p["created_at"] = "2025-01-01T00:00:00Z"
				p["updated_at"] = "2025-01-02T00:00:00Z"
			}
			items = append(items, p)
		}
		w.Header().Set("Link", fmt.Sprintf("<http://%s/repos/acme/api/pulls?page=%d>; rel=\"next\"", r.Host, page+1))
		prJSON(t, w, items)
	})
	c, err := New("", f.server.URL+"/", 2)
	if err != nil {
		t.Fatal(err)
	}
	q, err := config.Default().ResolvePRs(config.PRRequest{Scope: "repos", Repos: []string{"acme/api"}}, prClock)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.CollectPRs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(listed) != "[1 2]" {
		t.Fatalf("listing pages requested = %v, want [1 2]", listed)
	}
	if got.Count != 3 || got.Truncated || !got.Coverage.DiscoveryComplete {
		t.Fatalf("bounded listing: count=%d coverage=%+v", got.Count, got.Coverage)
	}
	for i, entry := range got.PRs {
		if i > 0 && comparePR(got.PRs[i-1].PR, entry.PR) >= 0 {
			t.Fatalf("result order not stable: %+v", got.PRs)
		}
	}
}

// The open-PR listing shared with the inbox has no window bound: it keeps
// creation order and reads every page.
func TestPRListingWithoutWindowKeepsCreationOrder(t *testing.T) {
	pages := 0
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("sort") + " " + r.URL.Query().Get("direction"); got != "created desc" {
			t.Errorf("listing order = %q, want created desc", got)
		}
		pages++
		p := prPayload(pages)
		p["updated_at"] = "2020-01-01T00:00:00Z"
		if pages < 3 {
			w.Header().Set("Link", fmt.Sprintf("<http://%s/repos/acme/api/pulls?page=%d>; rel=\"next\"", r.Host, pages+1))
		}
		prJSON(t, w, []any{p})
	})
	c, err := New("", f.server.URL+"/", 1)
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.newPRSession(0)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	complete, err := s.listPRPages(context.Background(), "acme/api", "open", func(page []model.PullRequest) error { seen += len(page); return nil }, func() bool { return false })
	if err != nil || !complete || pages != 3 || seen != 3 || s.discoveryBounded {
		t.Fatalf("unbounded listing: complete=%v pages=%d seen=%d bounded=%v err=%v", complete, pages, seen, s.discoveryBounded, err)
	}
}
