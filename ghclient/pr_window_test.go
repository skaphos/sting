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

// Records last updated before the window cannot hold an in-window occurrence,
// so the default any basis must not spend a lifecycle request proving that.
// Regression: the backlog previously exhausted the budget and hid the one PR
// merged inside the window, returning zero matches for the motivating query.
func TestPRActivitySkipsHistoryForRecordsBeforeWindow(t *testing.T) {
	const total = 600
	events := 0
	listed := []int{}
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pulls") {
			if got := r.URL.Query().Get("sort") + " " + r.URL.Query().Get("direction"); got != "updated desc" {
				t.Errorf("listing order = %q, want updated desc", got)
			}
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page == 0 {
				page = 1
			}
			listed = append(listed, page)
			items := []any{}
			for i := 0; i < 100; i++ {
				// Served most recently updated first, as sort=updated
				// returns them: the in-window PR leads the first page.
				n := total - ((page-1)*100 + i)
				p := prPayload(n)
				p["created_at"] = fmt.Sprintf("2024-01-01T00:%02d:00Z", 59-(n%60))
				p["updated_at"] = "2024-02-01T00:00:00Z"
				if n == total { // oldest by creation, merged inside the window
					p["created_at"] = "2023-01-01T00:00:00Z"
					p["state"] = "closed"
					p["merged_at"] = "2026-08-20T12:00:00Z"
					p["closed_at"] = "2026-08-20T12:00:00Z"
					p["updated_at"] = "2026-08-20T12:00:00Z"
				}
				items = append(items, p)
			}
			if page*100 < total {
				w.Header().Set("Link", fmt.Sprintf("<http://%s/repos/acme/api/pulls?page=%d>; rel=\"next\"", r.Host, page+1))
			}
			prJSON(t, w, items)
			return
		}
		events++
		prJSON(t, w, []any{prEvent(1, "merged", "2026-08-20T12:00:00Z"), prEvent(2, "closed", "2026-08-20T12:00:00Z")})
	})
	c, err := New("", f.server.URL+"/", 100)
	if err != nil {
		t.Fatal(err)
	}
	q, err := config.Default().ResolvePRs(config.PRRequest{Scope: "repos", Repos: []string{"acme/api"}}, prClock)
	if err != nil {
		t.Fatal(err)
	}
	if q.TimeBasis != model.PRTimeAny {
		t.Fatalf("default basis: %s", q.TimeBasis)
	}
	got, err := c.CollectPRs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 1 || got.PRs[0].PR.Number != total {
		t.Fatalf("lost the PR merged in the window: count=%d %+v", got.Count, got.PRs)
	}
	if got.Truncated || !got.Coverage.DiscoveryComplete || !got.Coverage.EvidenceComplete {
		t.Fatalf("complete collection reported as partial: %+v", got.Coverage)
	}
	// One listing page plus one lifecycle read for the single live candidate:
	// the first page already reaches records updated before the window, so
	// the five pages behind it are never requested.
	if len(listed) != 1 || listed[0] != 1 {
		t.Fatalf("listing paged past the window start: pages=%v", listed)
	}
	if events != 1 || got.Cost.HistoryRequests != 1 || got.Cost.Consumed != 2 {
		t.Fatalf("stale records cost requests: events=%d cost=%+v", events, got.Cost)
	}
	// The bound rests on an inference about update timestamps, so the report
	// states that it was applied and to how many records (research R2).
	bounded := 0
	for _, d := range got.Disclosures {
		if d.Kind == "history-bounded" {
			bounded++
			if !strings.Contains(d.Reason, "99 record(s)") || !strings.Contains(d.Reason, "Discovery did not read") {
				t.Errorf("history bound not quantified: %q", d.Reason)
			}
		}
	}
	if bounded != 1 {
		t.Fatalf("history bound applied without disclosing it: %+v", got.Disclosures)
	}
}

// A run that skips nothing must not claim a bound it never applied.
func TestPRActivityOmitsHistoryBoundWhenNothingSkipped(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pulls") {
			p := prPayload(1)
			p["created_at"] = "2026-08-24T13:00:00Z"
			p["updated_at"] = "2026-08-24T13:00:00Z"
			prJSON(t, w, []any{p})
			return
		}
		prJSON(t, w, []any{})
	})
	c, err := New("", f.server.URL+"/", 100)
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
	for _, d := range got.Disclosures {
		if d.Kind == "history-bounded" {
			t.Fatalf("disclosed a bound that was never applied: %q", d.Reason)
		}
	}
	if got.Count != 1 || got.Truncated {
		t.Fatalf("in-window record lost: count=%d truncated=%v", got.Count, got.Truncated)
	}
}

// A record updated after the window keeps its history read, because a closure
// inside the window can be replaced by a later reopening (FR-023).
func TestPRActivityKeepsHistoryForRecordsUpdatedAfterWindow(t *testing.T) {
	events := 0
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pulls") {
			p := prPayload(1)
			p["created_at"] = "2026-01-01T00:00:00Z"
			p["updated_at"] = "2026-08-25T12:00:00Z" // after the window closure
			prJSON(t, w, []any{p})
			return
		}
		events++
		prJSON(t, w, []any{
			prEvent(1, "closed", "2026-08-20T12:00:00Z"),
			prEvent(2, "reopened", "2026-08-24T12:00:00Z"),
		})
	})
	c, err := New("", f.server.URL+"/", 100)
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
	if events != 1 || got.Count != 1 {
		t.Fatalf("dropped recoverable closure: events=%d count=%d", events, got.Count)
	}
	if len(got.PRs[0].Matches) != 1 || got.PRs[0].Matches[0].Kind != "closed" {
		t.Fatalf("historical closure not preserved: %+v", got.PRs[0].Matches)
	}
}

// Disclosures carry recovery guidance in next_action, and optional-metadata
// gaps collapse into one entry per field set instead of one entry per PR.
func TestPRDisclosureNextActionAndAggregatedMetadata(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		items := []any{}
		for n := 1; n <= 3; n++ {
			items = append(items, prPayload(n))
		}
		prJSON(t, w, items)
	})
	c, err := New("", f.server.URL+"/", 100)
	if err != nil {
		t.Fatal(err)
	}
	one := 1
	q, err := config.Default().ResolvePRs(config.PRRequest{Scope: "repos", Repos: []string{"acme/api"}, TimeBasis: "created", MaxPRs: &one}, prClock)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.CollectPRs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	metadata, roles, limits := 0, 0, 0
	for _, d := range got.Disclosures {
		switch d.Kind {
		case "metadata-unavailable":
			metadata++
			if !strings.Contains(d.Reason, "3 PR records") {
				t.Errorf("metadata disclosure lost its count: %q", d.Reason)
			}
		case "role":
			roles++
		case "result-limit":
			limits++
			if d.NextAction == "" {
				t.Error("result-limit disclosure has no next action")
			}
		}
		if strings.Contains(d.Reason, "increase max_requests") {
			t.Errorf("guidance left in reason prose: %q", d.Reason)
		}
	}
	if metadata != 1 || roles != 1 || limits == 0 {
		t.Fatalf("disclosure shape: metadata=%d role=%d limit=%d", metadata, roles, limits)
	}
}

// The role disclosure distinguishes an author filter from an unfiltered query.
func TestPRRoleDisclosureDistinguishesAuthorFilter(t *testing.T) {
	for _, author := range []string{"", "octocat"} {
		f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) { prJSON(t, w, []any{}) })
		c, err := New("", f.server.URL+"/", 100)
		if err != nil {
			t.Fatal(err)
		}
		q, err := config.Default().ResolvePRs(config.PRRequest{Scope: "repos", Repos: []string{"acme/api"}, Author: author, TimeBasis: "created"}, prClock)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.CollectPRs(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		want := "No author filter"
		if author != "" {
			want = "role=author"
		}
		found := false
		for _, d := range got.Disclosures {
			if d.Kind == "role" && strings.Contains(d.Reason, want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("author=%q missing role disclosure %q: %+v", author, want, got.Disclosures)
		}
	}
}

// collectWindowFixture lists one page of records for acme/api, answers every
// lifecycle read with events, and returns the result and the lifecycle reads.
func collectWindowFixture(t *testing.T, req config.PRRequest, records []any, events []any) (model.PRResult, int) {
	t.Helper()
	reads := 0
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pulls") {
			prJSON(t, w, records)
			return
		}
		reads++
		prJSON(t, w, events)
	})
	c, err := New("", f.server.URL+"/", 100)
	if err != nil {
		t.Fatal(err)
	}
	req.Scope, req.Repos = "repos", []string{"acme/api"}
	q, err := config.Default().ResolvePRs(req, prClock)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.CollectPRs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	return got, reads
}

// Records closed or merged before the window start, then touched again inside
// or after it, hold no lifecycle occurrence in the window under any basis but
// updated, so they are rejected without a lifecycle request.
func TestPRActivitySkipsHistoryForRecordsClosedBeforeWindow(t *testing.T) {
	closed := prPayload(1)
	closed["state"], closed["created_at"], closed["closed_at"] = "closed", "2026-01-01T00:00:00Z", "2026-02-01T00:00:00Z"
	closed["updated_at"] = "2026-08-24T12:00:00Z" // a later comment
	merged := prPayload(2)
	merged["state"], merged["created_at"], merged["closed_at"], merged["merged_at"] = "closed", "2026-01-01T00:00:00Z", "2026-03-01T00:00:00Z", "2026-03-01T00:00:00Z"
	merged["updated_at"] = "2026-08-30T12:00:00Z" // after the window too
	for _, basis := range []string{"any", "closed", "merged", "created"} {
		for _, state := range []string{"", "closed", "merged"} {
			if basis == "merged" && state == "closed" {
				continue // rejected by query resolution
			}
			got, reads := collectWindowFixture(t, config.PRRequest{TimeBasis: basis, State: state}, []any{closed, merged}, []any{prEvent(9, "closed", "2026-08-20T12:00:00Z")})
			if reads != 0 || got.Cost.HistoryRequests != 0 {
				t.Errorf("basis=%s state=%q: spent %d lifecycle requests on decided records", basis, state, reads)
			}
			if got.Count != 0 || got.Truncated || !got.Coverage.EvidenceComplete {
				t.Errorf("basis=%s state=%q: closed-before-window records selected: %+v", basis, state, got)
			}
		}
	}
	// The updated basis matches updated_at itself, which is inside the window.
	got, _ := collectWindowFixture(t, config.PRRequest{TimeBasis: "updated"}, []any{closed, merged}, []any{})
	if got.Count != 1 || got.PRs[0].PR.Number != 1 {
		t.Fatalf("updated basis lost the in-window update: %+v", got.PRs)
	}
}

// A closure at or after the window start leaves the record undecided, so its
// lifecycle is still read and earlier in-window closures are still reported.
func TestPRActivityKeepsHistoryForRecordsClosedAfterWindow(t *testing.T) {
	p := prPayload(1)
	p["state"], p["created_at"], p["closed_at"], p["updated_at"] = "closed", "2026-01-01T00:00:00Z", "2026-08-30T12:00:00Z", "2026-08-30T12:00:00Z"
	events := []any{
		prEvent(1, "closed", "2026-08-20T12:00:00Z"),
		prEvent(2, "reopened", "2026-08-21T12:00:00Z"),
		prEvent(3, "closed", "2026-08-30T12:00:00Z"),
	}
	for _, basis := range []string{"any", "closed"} {
		got, reads := collectWindowFixture(t, config.PRRequest{TimeBasis: basis}, []any{p}, events)
		if reads != 1 || got.Count != 1 || len(got.PRs[0].Matches) != 1 || got.PRs[0].Matches[0].ID != "event:1" || !got.PRs[0].MatchesComplete {
			t.Fatalf("basis=%s: in-window closure lost: reads=%d %+v", basis, reads, got.PRs)
		}
	}
}

// Under the merged basis a record whose state is known to be open or closed
// without merging has no merge to find; one whose state is unknown still needs
// its lifecycle to establish whether and when it merged.
func TestPRActivityMergedBasisSkipsHistoryWhenStateDecides(t *testing.T) {
	open := prPayload(1)
	open["created_at"], open["updated_at"] = "2026-08-20T12:00:00Z", "2026-08-30T12:00:00Z"
	closed := prPayload(2)
	closed["state"], closed["created_at"], closed["closed_at"], closed["updated_at"] = "closed", "2026-08-20T12:00:00Z", "2026-08-21T12:00:00Z", "2026-08-21T12:00:00Z"
	merged := prPayload(3)
	merged["state"], merged["created_at"], merged["closed_at"], merged["merged_at"] = "closed", "2026-08-20T12:00:00Z", "2026-08-22T12:00:00Z", "2026-08-22T12:00:00Z"
	merged["updated_at"] = "2026-08-22T12:00:00Z"
	got, reads := collectWindowFixture(t, config.PRRequest{TimeBasis: "merged"}, []any{open, closed, merged}, []any{prEvent(9, "merged", "2026-08-22T12:00:00Z")})
	if reads != 0 || got.Cost.HistoryRequests != 0 {
		t.Fatalf("merged basis spent %d lifecycle requests on decided records", reads)
	}
	if got.Count != 1 || got.PRs[0].PR.Number != 3 || !got.PRs[0].MatchesComplete || got.PRs[0].Matches[0].Kind != "merged" {
		t.Fatalf("merged basis selection changed: %+v", got.PRs)
	}

	// A search record closed without merged_at has an unknown state.
	reads = 0
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search/issues" {
			p := prPayload(4)
			p["state"], p["created_at"], p["closed_at"], p["updated_at"] = "closed", "2026-08-20T12:00:00Z", "2026-08-22T12:00:00Z", "2026-08-22T12:00:00Z"
			p["repository_url"] = "https://api.github.com/repos/acme/api"
			p["pull_request"] = map[string]any{}
			prJSON(t, w, map[string]any{"total_count": 1, "items": []any{p}})
			return
		}
		reads++
		prJSON(t, w, []any{prEvent(5, "merged", "2026-08-22T12:00:00Z"), prEvent(6, "closed", "2026-08-22T12:00:00Z")})
	})
	c, err := New("", f.server.URL+"/", 100)
	if err != nil {
		t.Fatal(err)
	}
	q, err := config.Default().ResolvePRs(config.PRRequest{Author: "octocat", TimeBasis: "merged"}, prClock)
	if err != nil {
		t.Fatal(err)
	}
	got, err = c.CollectPRs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if reads != 1 || got.Count != 1 || *got.PRs[0].PR.State != model.PRStateMerged || got.PRs[0].Matches[0].ID != "event:5" {
		t.Fatalf("unknown-state record lost its merge: reads=%d %+v", reads, got.PRs)
	}
}
