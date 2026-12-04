// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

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

// A capped bounded listing keeps the most recently updated record even when
// creation order disagrees, and the kept set does not depend on page size.
func TestPRListingCapKeepsMostRecentlyUpdated(t *testing.T) {
	for _, perPage := range []int{1, 2} {
		f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/pulls") {
				prJSON(t, w, []any{})
				return
			}
			recent := prPayload(2) // created earlier, updated later
			recent["created_at"] = "2026-08-19T00:00:00Z"
			recent["updated_at"] = "2026-08-24T00:00:00Z"
			older := prPayload(1) // created later, updated earlier
			older["created_at"] = "2026-08-23T00:00:00Z"
			older["updated_at"] = "2026-08-23T12:00:00Z"
			items := []any{recent, older} // the provider's updated-desc order
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if perPage == 1 {
				items = items[max(page, 1)-1 : max(page, 1)]
				if page < 2 {
					w.Header().Set("Link", fmt.Sprintf("<http://%s/repos/acme/api/pulls?page=2>; rel=\"next\"", r.Host))
				}
			}
			prJSON(t, w, items)
		})
		c, err := New("", f.server.URL+"/", perPage)
		if err != nil {
			t.Fatal(err)
		}
		q, err := config.Default().ResolvePRs(config.PRRequest{Scope: "repos", Repos: []string{"acme/api"}, TimeBasis: "updated", MaxPRs: new(1)}, prClock)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.CollectPRs(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if got.Count != 1 || got.PRs[0].PR.Number != 2 {
			t.Fatalf("per_page=%d kept %+v, want only #2 (most recently updated)", perPage, got.PRs)
		}
		limited := false
		for _, d := range got.Disclosures {
			limited = limited || d.Kind == "result-limit"
		}
		if !got.Truncated || got.Coverage.DiscoveryComplete || !limited {
			t.Fatalf("per_page=%d capped run not disclosed: truncated=%v coverage=%+v", perPage, got.Truncated, got.Coverage)
		}
	}
}

// mixedMatchFixture lists, in updated-desc order, #2 (opened before the window,
// closed inside it, so its match needs history) and #1 (opened inside the
// window, a record match). events serves each PR's lifecycle history.
func mixedMatchFixture(t *testing.T, perPage int, events http.HandlerFunc) *prFixture {
	t.Helper()
	return newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/pulls") {
			events(w, r)
			return
		}
		closed := prPayload(2)
		closed["state"] = "closed"
		closed["created_at"] = "2026-08-01T00:00:00Z"
		closed["closed_at"] = "2026-08-23T00:00:00Z"
		closed["updated_at"] = "2026-08-24T00:00:00Z"
		opened := prPayload(1)
		opened["created_at"] = "2026-08-20T00:00:00Z"
		opened["updated_at"] = "2026-08-21T00:00:00Z"
		items := []any{closed, opened}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if perPage == 1 {
			items = items[max(page, 1)-1 : max(page, 1)]
			if page < 2 {
				w.Header().Set("Link", fmt.Sprintf("<http://%s/repos/acme/api/pulls?page=2>; rel=\"next\"", r.Host))
			}
		}
		prJSON(t, w, items)
	})
}

// Cap admission follows discovery order across record and history matches: a
// more recently updated PR whose match needs closure history is not displaced
// by a later record match on the same page, so the kept set does not depend on
// page size, and the PR left out costs no history request.
func TestPRCapAdmitsHistoryMatchesInDiscoveryOrder(t *testing.T) {
	for _, perPage := range []int{1, 2} {
		f := mixedMatchFixture(t, perPage, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/issues/2/events") {
				prJSON(t, w, []any{prEvent(7, "closed", "2026-08-23T00:00:00Z")})
				return
			}
			prJSON(t, w, []any{})
		})
		c, err := New("", f.server.URL+"/", perPage)
		if err != nil {
			t.Fatal(err)
		}
		q, err := config.Default().ResolvePRs(config.PRRequest{Scope: "repos", Repos: []string{"acme/api"}, MaxPRs: new(1)}, prClock)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.CollectPRs(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if got.Count != 1 || got.PRs[0].PR.Number != 2 || !got.PRs[0].MatchesComplete {
			t.Fatalf("per_page=%d kept %+v, want only #2 with its closure", perPage, got.PRs)
		}
		if got.Cost.HistoryRequests != 1 || !got.Truncated || got.Coverage.DiscoveryComplete {
			t.Fatalf("per_page=%d cost=%+v truncated=%v coverage=%+v", perPage, got.Cost, got.Truncated, got.Coverage)
		}
	}
}

// When a history read fails, later candidates on the page are not read but
// keep the matches their own record proves, marked incomplete.
func TestPRHistoryFailureKeepsLaterRecordMatches(t *testing.T) {
	f := mixedMatchFixture(t, 2, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/issues/2/events") {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		t.Errorf("unexpected request after a failed history read: %s", r.URL.Path)
		prJSON(t, w, []any{})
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
	if err == nil {
		t.Fatal("want the history failure surfaced")
	}
	if got.Count != 1 || got.PRs[0].PR.Number != 1 || got.PRs[0].MatchesComplete || !got.Truncated {
		t.Fatalf("kept %+v truncated=%v, want #1 with incomplete matches", got.PRs, got.Truncated)
	}
}

// Update-order ties fall back to creation time and then identity, and a record
// without an update time sorts last, so the order is total and deterministic.
func TestSortPRPageByUpdateIsTotal(t *testing.T) {
	at := func(s string) *time.Time { v, _ := time.Parse(time.RFC3339, s); return &v }
	page := []model.PullRequest{
		{Repo: "acme/api", Number: 5},
		{Repo: "acme/api", Number: 4, UpdatedAt: at("2026-08-20T00:00:00Z")},
		{Repo: "acme/api", Number: 3, UpdatedAt: at("2026-08-24T00:00:00Z")},
		{Repo: "acme/api", Number: 2, UpdatedAt: at("2026-08-24T00:00:00Z"), CreatedAt: at("2026-08-21T00:00:00Z")},
		{Repo: "acme/api", Number: 1, UpdatedAt: at("2026-08-24T00:00:00Z"), CreatedAt: at("2026-08-21T00:00:00Z")},
		{Repo: "acme/api", Number: 6},
	}
	sortPRPageByUpdate(page)
	got := []int{}
	for _, p := range page {
		got = append(got, p.Number)
	}
	if fmt.Sprint(got) != "[1 2 3 4 5 6]" {
		t.Fatalf("order = %v, want [1 2 3 4 5 6]", got)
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
