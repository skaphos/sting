// SPDX-License-Identifier: MIT
package ghclient

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/model"
)

// TestPRInboxCostIgnoresRepositorySize proves the inbox never lists a hit's
// repository: the fixture would fail any listing, and the request count depends
// only on the searches plus one read per broad review hit.
func TestPRInboxCostIgnoresRepositorySize(t *testing.T) {
	for _, hits := range []int{1, 3} {
		review := []any{}
		for n := 1; n <= hits; n++ {
			review = append(review, inboxHit(n, "other"))
		}
		t.Run("authenticated", func(t *testing.T) {
			f := inboxFixture(t, map[string][]any{"review": review}, nil)
			got := inboxCollect(t, f, config.PRInboxRequest{})
			if got.Count != hits || got.Cost.Consumed != 4 || got.Truncated {
				t.Fatalf("direct review hits: %+v", got)
			}
		})
		t.Run("explicit", func(t *testing.T) {
			f := inboxFixture(t, map[string][]any{"review": review}, func(w http.ResponseWriter, n int) {
				p := prPayload(n)
				p["user"] = map[string]any{"login": "other"}
				p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
				prJSON(t, w, p)
			})
			got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
			if got.Count != hits || got.Cost.Consumed != 3+hits || got.Truncated {
				t.Fatalf("confirmed review hits: %+v", got)
			}
		})
	}
}

// TestPRInboxBudgetKeepsDiscoveredPRs stops the budget part-way through review
// confirmation and part-way through search; neither drops a discovered PR.
func TestPRInboxBudgetKeepsDiscoveredPRs(t *testing.T) {
	read := func(w http.ResponseWriter, n int) {
		p := prPayload(n)
		p["user"] = map[string]any{"login": "other"}
		p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
		prJSON(t, w, p)
	}
	f := inboxFixture(t, map[string][]any{"review": {inboxHit(1, "other"), inboxHit(2, "other")}}, read)
	limit := 4
	got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat", MaxRequests: &limit})
	if got.Count != 2 || !got.Truncated || got.Cost.Consumed != 4 {
		t.Fatalf("budget dropped a review request: %+v", got)
	}
	one, _ := inboxEntry(got, 1)
	two, _ := inboxEntry(got, 2)
	if !one.ReasonsComplete || two.ReasonsComplete || !slices.Equal(two.Reasons, []model.PRRelationship{model.PRReviewRequested}) {
		t.Fatalf("unconfirmed review request: %+v %+v", one, two)
	}
	if !slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool {
		return d.Kind == "reasons-incomplete" && d.Number == 2 && strings.Contains(d.Reason, "not confirmed")
	}) || !slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool { return d.Kind == "request-budget" }) {
		t.Fatalf("budget stop not disclosed: %+v", got.Disclosures)
	}

	f = inboxFixture(t, map[string][]any{"author": {inboxHit(5, "octocat")}, "review": {inboxHit(6, "other")}}, nil)
	limit = 2
	got = inboxCollect(t, f, config.PRInboxRequest{MaxRequests: &limit})
	if got.Count != 1 || !got.Truncated || got.PRs[0].PR.Number != 5 || got.PRs[0].ReasonsComplete {
		t.Fatalf("search budget stop: %+v", got)
	}
}

func TestPRInboxReviewConfirmation(t *testing.T) {
	for _, mode := range []string{"team", "closed", "private", "unknown-assignment", "missing"} {
		t.Run(mode, func(t *testing.T) {
			hit := inboxHit(1, "other", "octocat")
			f := inboxFixture(t, map[string][]any{"assignee": {hit}, "review": {hit}}, func(w http.ResponseWriter, n int) {
				p := prPayload(n)
				p["user"] = map[string]any{"login": "other"}
				p["assignees"] = []any{map[string]any{"login": "octocat"}}
				switch mode {
				case "team":
					p["requested_teams"] = []any{map[string]any{"slug": "reviewers"}}
					p["assignees"] = []any{}
				case "closed":
					p["state"] = "closed"
				case "private":
					p["base"] = map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/api", "private": true}}
				case "unknown-assignment":
					delete(p, "assignees")
				case "missing":
					w.WriteHeader(404)
					prJSON(t, w, map[string]any{"message": "Not Found"})
					return
				}
				prJSON(t, w, p)
			})
			got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
			if got.Cost.Consumed != 4 {
				t.Fatalf("confirmation cost: %+v", got.Cost)
			}
			changed := slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool { return d.Kind == "provider-changed" })
			switch mode {
			case "team", "closed", "private":
				// A withdrawn assignment, closure, or private base contradicts search.
				if got.Count != 0 || !got.Truncated || !changed {
					t.Fatalf("contradicted candidate survived: %+v", got)
				}
			case "unknown-assignment":
				if got.Count != 1 || got.PRs[0].ReasonsComplete || !slices.Equal(got.PRs[0].Reasons, []model.PRRelationship{model.PRAssigned}) {
					t.Fatalf("unknown assignment lost its search proof: %+v", got)
				}
			case "missing":
				if got.Count != 1 || got.PRs[0].ReasonsComplete || !got.Truncated || !slices.Contains(got.PRs[0].Reasons, model.PRReviewRequested) {
					t.Fatalf("unreadable PR dropped: %+v", got)
				}
			}
		})
	}
}

func TestPRInboxTeamOnlyRequestIsNotPersonal(t *testing.T) {
	f := inboxFixture(t, map[string][]any{"review": {inboxHit(1, "other")}}, func(w http.ResponseWriter, n int) {
		p := prPayload(n)
		p["user"] = map[string]any{"login": "other"}
		p["requested_teams"] = []any{map[string]any{"slug": "reviewers"}}
		prJSON(t, w, p)
	})
	got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
	if got.Count != 0 || got.Truncated {
		t.Fatalf("team-only request became personal: %+v", got)
	}
}

func TestPRInboxIncompleteStreamLeavesReasonsIncomplete(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			prJSON(t, w, map[string]any{"login": "octocat"})
			return
		}
		q := r.URL.Query().Get("q")
		items := []any{}
		if inboxRole(q) == "author" {
			items = append(items, inboxHit(1, "octocat"))
		}
		prJSON(t, w, map[string]any{"total_count": len(items), "incomplete_results": inboxRole(q) == "review", "items": items})
	})
	got := inboxCollect(t, f, config.PRInboxRequest{})
	if got.Count != 1 || got.PRs[0].ReasonsComplete || !got.Truncated {
		t.Fatalf("lossy review stream treated as proof of absence: %+v", got)
	}
}

func TestPRInboxDraftSelection(t *testing.T) {
	draft := inboxHit(2, "octocat")
	draft["draft"] = true
	unknown := inboxHit(3, "octocat")
	delete(unknown, "draft")
	f := inboxFixture(t, map[string][]any{"author": {inboxHit(1, "octocat"), draft, unknown}, "assignee": {draft}}, nil)
	no := false
	got := inboxCollect(t, f, config.PRInboxRequest{Draft: &no})
	if got.Count != 1 || got.PRs[0].PR.Number != 1 || !got.Truncated {
		t.Fatalf("draft selection: %+v", got)
	}
}

func TestPRInboxResultLimit(t *testing.T) {
	f := inboxFixture(t, map[string][]any{"author": {inboxHit(1, "octocat"), inboxHit(2, "octocat")}, "review": {inboxHit(3, "other")}}, nil)
	one := 1
	got := inboxCollect(t, f, config.PRInboxRequest{MaxPRs: &one})
	if got.Count != 1 || !got.Truncated || got.Coverage.DiscoveryComplete {
		t.Fatalf("result limit: %+v", got)
	}
}

// TestPRInboxPrivateRepositoryExcludesEarlierHits admits a public-only authored
// hit, then learns its repository is private from a later read: the whole
// repository is excluded, not just the hit that revealed it.
func TestPRInboxPrivateRepositoryExcludesEarlierHits(t *testing.T) {
	excluded := func(t *testing.T, got model.PRInboxResult) {
		t.Helper()
		if got.Count != 0 || !got.Truncated || got.Coverage.DiscoveryComplete {
			t.Fatalf("hit from a private repository survived: %+v", got)
		}
		if !slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool { return d.Kind == "provider-changed" && d.Repo == "acme/api" }) {
			t.Fatalf("private exclusion not disclosed: %+v", got.Disclosures)
		}
	}
	t.Run("confirmation", func(t *testing.T) {
		f := inboxFixture(t, map[string][]any{"author": {inboxHit(1, "octocat")}, "review": {inboxHit(2, "other"), inboxHit(3, "other")}}, func(w http.ResponseWriter, n int) {
			p := prPayload(n)
			p["user"] = map[string]any{"login": "other"}
			p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
			p["base"] = map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/api", "private": true}}
			prJSON(t, w, p)
		})
		got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
		excluded(t, got)
		// Three searches plus one read: the second review candidate shares the
		// excluded repository and is not read.
		if got.Cost.Consumed != 4 {
			t.Fatalf("excluded repository still confirmed: %+v", got.Cost)
		}
	})
	t.Run("search", func(t *testing.T) {
		private := inboxHit(2, "other", "octocat")
		private["repository"] = map[string]any{"full_name": "acme/api", "private": true}
		f := inboxFixture(t, map[string][]any{"author": {inboxHit(1, "octocat")}, "assignee": {private}}, nil)
		excluded(t, inboxCollect(t, f, config.PRInboxRequest{User: "octocat"}))
	})
}

// TestPRInboxUnconfirmedReviewDoesNotFillCeiling fills max_prs=1 with a broad
// review hit that turns out to be team-only. Confirmation must free the slot so
// the direct request that follows, on the same page or the next, is collected.
func TestPRInboxUnconfirmedReviewDoesNotFillCeiling(t *testing.T) {
	read := func(w http.ResponseWriter, n int) {
		p := prPayload(n)
		p["user"] = map[string]any{"login": "other"}
		if n == 1 {
			p["requested_teams"] = []any{map[string]any{"slug": "reviewers"}}
		} else {
			p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
		}
		prJSON(t, w, p)
	}
	one := 1
	check := func(t *testing.T, got model.PRInboxResult, cost int) {
		t.Helper()
		if got.Count != 1 || got.PRs[0].PR.Number != 2 || !got.PRs[0].ReasonsComplete || got.Truncated || got.Cost.Consumed != cost {
			t.Fatalf("team-only candidate displaced a direct request: %+v", got)
		}
	}
	t.Run("same-page", func(t *testing.T) {
		f := inboxFixture(t, map[string][]any{"review": {inboxHit(1, "other"), inboxHit(2, "other")}}, read)
		check(t, inboxCollect(t, f, config.PRInboxRequest{User: "octocat", MaxPRs: &one}), 5)
	})
	t.Run("next-page", func(t *testing.T) {
		var f *prFixture
		f = newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/repos/acme/api/pulls/") {
				n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/repos/acme/api/pulls/"))
				read(w, n)
				return
			}
			items := []any{}
			if inboxRole(r.URL.Query().Get("q")) == "review" {
				if r.URL.Query().Get("page") == "2" {
					items = append(items, inboxHit(2, "other"))
				} else {
					next := *r.URL
					query := next.Query()
					query.Set("page", "2")
					next.RawQuery = query.Encode()
					w.Header().Set("Link", fmt.Sprintf("<%s%s>; rel=\"next\"", f.server.URL, next.RequestURI()))
					items = append(items, inboxHit(1, "other"))
				}
			}
			prJSON(t, w, map[string]any{"total_count": 2, "items": items})
		})
		check(t, inboxCollect(t, f, config.PRInboxRequest{User: "octocat", MaxPRs: &one}), 6)
	})
}

// TestPRInboxRecordOutranksLaterSearchHits confirms review candidates early
// (the ceiling is reached on the first review page), then serves stale search
// hits on the next pages of the other streams. The PR records already read win:
// a closed PR is not re-admitted and a rejected authorship is not restored.
func TestPRInboxRecordOutranksLaterSearchHits(t *testing.T) {
	var f *prFixture
	f = newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/acme/api/pulls/") {
			n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/repos/acme/api/pulls/"))
			p := prPayload(n)
			p["user"] = map[string]any{"login": "other"}
			switch n {
			case 1:
				p["requested_teams"] = []any{map[string]any{"slug": "reviewers"}}
			case 3:
				p["state"] = "closed"
				p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
			default:
				p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
			}
			prJSON(t, w, p)
			return
		}
		role, second := inboxRole(r.URL.Query().Get("q")), r.URL.Query().Get("page") == "2"
		items := []any{}
		switch {
		case role == "review":
			items = append(items, inboxHit(1, "other"), inboxHit(2, "other"), inboxHit(3, "other"))
		case second && role == "author":
			items = append(items, inboxHit(2, "octocat"))
		case second && role == "assignee":
			items = append(items, inboxHit(3, "other", "octocat"))
		default:
			next := *r.URL
			query := next.Query()
			query.Set("page", "2")
			next.RawQuery = query.Encode()
			w.Header().Set("Link", fmt.Sprintf("<%s%s>; rel=\"next\"", f.server.URL, next.RequestURI()))
		}
		prJSON(t, w, map[string]any{"total_count": len(items), "items": items})
	})
	two := 2
	got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat", MaxPRs: &two})
	if got.Count != 1 || got.Cost.Consumed != 8 {
		t.Fatalf("stale search hit outranked a PR record: %+v", got)
	}
	if e := got.PRs[0]; e.PR.Number != 2 || !slices.Equal(e.Reasons, []model.PRRelationship{model.PRReviewRequested}) || !e.ReasonsComplete {
		t.Fatalf("rejected authorship restored: %+v", e)
	}
}

// TestPRInboxAuthenticatedQueryReresolvesIdentity reuses an authenticated query
// whose User came from another credential: the current identity must win.
func TestPRInboxAuthenticatedQueryReresolvesIdentity(t *testing.T) {
	f := inboxFixture(t, map[string][]any{"author": {inboxHit(1, "octocat")}}, nil)
	c, err := New("", f.server.URL+"/", 100)
	if err != nil {
		t.Fatal(err)
	}
	q, err := config.Default().ResolvePRInbox(config.PRInboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	q.User = "previous"
	got, err := c.CollectPRInbox(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got.Query.User != "octocat" || got.Cost.IdentityRequests != 1 || got.Count != 1 {
		t.Fatalf("stale authenticated user reused: %+v", got)
	}
	for _, req := range f.requests {
		if strings.Contains(req, "previous") {
			t.Fatalf("searched for the previous credential's user: %s", req)
		}
	}
}

// pagedInboxFixture serves each relationship stream as the given pages (with a
// next link while pages remain) and PR records through read.
func pagedInboxFixture(t *testing.T, pages map[string][][]any, read func(w http.ResponseWriter, n int)) *prFixture {
	t.Helper()
	var f *prFixture
	f = newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/acme/api/pulls/") {
			n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/repos/acme/api/pulls/"))
			read(w, n)
			return
		}
		page := 1
		if v := r.URL.Query().Get("page"); v != "" {
			page, _ = strconv.Atoi(v)
		}
		stream := pages[inboxRole(r.URL.Query().Get("q"))]
		items := []any{}
		if page <= len(stream) {
			items = stream[page-1]
		}
		if page < len(stream) {
			next := *r.URL
			query := next.Query()
			query.Set("page", strconv.Itoa(page+1))
			next.RawQuery = query.Encode()
			w.Header().Set("Link", fmt.Sprintf("<%s%s>; rel=\"next\"", f.server.URL, next.RequestURI()))
		}
		prJSON(t, w, map[string]any{"total_count": len(items), "items": items})
	})
	return f
}

// TestPRInboxOutcomeIsOrderIndependent feeds the same hits and PR records in
// different page and confirmation orders. A small ceiling forces review
// candidates to be confirmed before the author and assignee pages arrive; the
// result must match collecting everything first and confirming last.
//
//	#1 team-only review request, record omits assignees; assignee search proves assigned
//	#2 direct review request
//	#3 record shows it closed; a stale author hit must not re-admit it
//	#4 team-only, record names another author; a stale author hit is a contradiction
func TestPRInboxOutcomeIsOrderIndependent(t *testing.T) {
	read := func(w http.ResponseWriter, n int) {
		p := prPayload(n)
		p["user"] = map[string]any{"login": "other"}
		p["requested_reviewers"] = []any{}
		switch n {
		case 1:
			p["requested_teams"] = []any{map[string]any{"slug": "reviewers"}}
			delete(p, "assignees")
		case 2:
			p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
		case 3:
			p["state"] = "closed"
			p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
		case 4:
			p["requested_teams"] = []any{map[string]any{"slug": "reviewers"}}
			p["assignees"] = []any{}
		}
		prJSON(t, w, p)
	}
	review := func(order ...int) []any {
		out := []any{}
		for _, n := range order {
			out = append(out, inboxHit(n, "other"))
		}
		return out
	}
	authored := []any{inboxHit(3, "octocat"), inboxHit(4, "octocat")}
	assigned := []any{inboxHit(1, "other", "octocat")}
	two := 2
	for _, tc := range []struct {
		name   string
		pages  map[string][][]any
		maxPRs *int
		cost   int
	}{
		{"confirm-last", map[string][][]any{"author": {authored}, "assignee": {assigned}, "review": {review(1, 2, 3, 4)}}, nil, 7},
		{"confirm-early", map[string][][]any{"author": {{}, authored}, "assignee": {{}, assigned}, "review": {review(1, 2, 3, 4)}}, &two, 9},
		{"confirm-early-reversed", map[string][][]any{"author": {{}, authored}, "assignee": {{}, assigned}, "review": {review(4, 3, 2, 1)}}, &two, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pagedInboxFixture(t, tc.pages, read)
			got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat", MaxPRs: tc.maxPRs})
			one, ok1 := inboxEntry(got, 1)
			two, ok2 := inboxEntry(got, 2)
			if got.Count != 2 || !ok1 || !ok2 || got.Cost.Consumed != tc.cost {
				t.Fatalf("order changed the inbox: %+v", got)
			}
			if !slices.Equal(one.Reasons, []model.PRRelationship{model.PRAssigned}) || one.ReasonsComplete {
				t.Fatalf("assignment omitted by the record was lost: %+v", one)
			}
			if !slices.Equal(two.Reasons, []model.PRRelationship{model.PRReviewRequested}) || !two.ReasonsComplete {
				t.Fatalf("direct review request: %+v", two)
			}
			for _, n := range []int{3, 4} {
				if !slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool { return d.Kind == "provider-changed" && d.Number == n }) {
					t.Fatalf("contradiction for #%d not disclosed: %+v", n, got.Disclosures)
				}
			}
		})
	}
}

// TestPRInboxClosedSearchHitExcludesPR shows the same PR open in one stream and
// closed (without merge data, so its exact state is unknown) in another. With no
// PR record read, the closed hit excludes it in either order, and the conflict
// is disclosed.
func TestPRInboxClosedSearchHitExcludesPR(t *testing.T) {
	closed := inboxHit(1, "octocat", "octocat")
	closed["state"] = "closed"
	open := inboxHit(1, "octocat", "octocat")
	for name, streams := range map[string]map[string][]any{
		"open-first":   {"author": {open}, "assignee": {closed}},
		"closed-first": {"author": {closed}, "assignee": {open}},
	} {
		t.Run(name, func(t *testing.T) {
			got := inboxCollect(t, inboxFixture(t, streams, nil), config.PRInboxRequest{User: "octocat"})
			if got.Count != 0 || !got.Truncated || !slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool { return d.Kind == "provider-changed" && d.Number == 1 }) {
				t.Fatalf("closed search hit left the PR open: %+v", got)
			}
		})
	}
}

// TestPRInboxWithdrawnReviewRequestIsDisclosed confirms a broad review hit whose
// record requests neither the user nor any team: nothing explains the hit, so
// the dropped candidate is disclosed rather than silently removed.
func TestPRInboxWithdrawnReviewRequestIsDisclosed(t *testing.T) {
	f := inboxFixture(t, map[string][]any{"review": {inboxHit(1, "other")}}, func(w http.ResponseWriter, n int) {
		p := prPayload(n)
		p["user"] = map[string]any{"login": "other"}
		prJSON(t, w, p)
	})
	got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
	if got.Count != 0 || !got.Truncated || !slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool { return d.Kind == "provider-changed" && d.Number == 1 }) {
		t.Fatalf("withdrawn review request dropped silently: %+v", got)
	}
}

// TestPRInboxNextActionsFitSearchDiscovery checks that inbox recovery guidance
// never points at repository listing or a target change as a way to verify,
// since every inbox scope discovers through search.
func TestPRInboxNextActionsFitSearchDiscovery(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		items := []any{}
		if inboxRole(r.URL.Query().Get("q")) == "author" {
			items = append(items, inboxHit(1, "octocat"))
		}
		prJSON(t, w, map[string]any{"total_count": len(items), "incomplete_results": inboxRole(r.URL.Query().Get("q")) == "review", "items": items})
	})
	got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
	seen := map[string]bool{}
	for _, d := range got.Disclosures {
		if d.Kind != "search-incomplete" && d.Kind != "reasons-incomplete" {
			continue
		}
		seen[d.Kind] = true
		if strings.Contains(d.NextAction, "listing") || strings.Contains(d.NextAction, "explicit repos") {
			t.Fatalf("inbox guidance assumes listing or targets help: %+v", d)
		}
	}
	if !seen["search-incomplete"] || !seen["reasons-incomplete"] {
		t.Fatalf("fixture did not produce both gaps: %+v", got.Disclosures)
	}
	// PR activity keeps listing advice, but org scope now searches too.
	for _, kind := range []string{"search-capped", "search-incomplete"} {
		if next := prNextAction(kind); !strings.Contains(next, "repos scope") || strings.Contains(next, "org") {
			t.Fatalf("activity %s guidance: %q", kind, next)
		}
	}
}

// TestPRInboxConfirmationFillsMissingFields reads a record that omits state and
// draft; the search hit supplies both, so neither stays marked missing.
func TestPRInboxConfirmationFillsMissingFields(t *testing.T) {
	f := inboxFixture(t, map[string][]any{"review": {inboxHit(1, "other")}}, func(w http.ResponseWriter, n int) {
		p := prPayload(n)
		p["user"] = map[string]any{"login": "other"}
		p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
		delete(p, "state")
		delete(p, "draft")
		prJSON(t, w, p)
	})
	got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
	if got.Count != 1 || got.PRs[0].PR.State == nil || got.PRs[0].PR.Draft == nil {
		t.Fatalf("fallback did not supply state and draft: %+v", got)
	}
	if slices.Contains(got.PRs[0].PR.MissingFields, "state") || slices.Contains(got.PRs[0].PR.MissingFields, "draft") {
		t.Fatalf("filled fields still marked missing: %v", got.PRs[0].PR.MissingFields)
	}
	for _, d := range got.Disclosures {
		if d.Kind == "metadata-unavailable" && (strings.Contains(d.Reason, "state") || strings.Contains(d.Reason, "draft")) {
			t.Fatalf("filled field disclosed as unavailable: %+v", d)
		}
	}
}

// TestPRInboxConfirmationOmissionsAreNotContradictions covers a PR record that
// omits state or requested_reviewers: neither is evidence against the search
// hit, so the candidate survives without a provider-changed disclosure.
func TestPRInboxConfirmationOmissionsAreNotContradictions(t *testing.T) {
	changed := func(got model.PRInboxResult) bool {
		return slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool { return d.Kind == "provider-changed" })
	}
	t.Run("state", func(t *testing.T) {
		f := inboxFixture(t, map[string][]any{"review": {inboxHit(1, "other")}}, func(w http.ResponseWriter, n int) {
			p := prPayload(n)
			p["user"] = map[string]any{"login": "other"}
			p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
			delete(p, "state")
			prJSON(t, w, p)
		})
		got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
		if got.Count != 1 || changed(got) || !slices.Equal(got.PRs[0].Reasons, []model.PRRelationship{model.PRReviewRequested}) {
			t.Fatalf("record without state discarded a confirmed request: %+v", got)
		}
	})
	t.Run("requested_reviewers", func(t *testing.T) {
		f := inboxFixture(t, map[string][]any{"review": {inboxHit(1, "other")}}, func(w http.ResponseWriter, n int) {
			p := prPayload(n)
			p["user"] = map[string]any{"login": "other"}
			delete(p, "requested_reviewers")
			prJSON(t, w, p)
		})
		got := inboxCollect(t, f, config.PRInboxRequest{User: "octocat"})
		if got.Count != 1 || changed(got) || got.PRs[0].ReasonsComplete || !slices.Equal(got.PRs[0].Reasons, []model.PRRelationship{model.PRReviewRequested}) {
			t.Fatalf("record without requested_reviewers dropped the request: %+v", got)
		}
		if !slices.ContainsFunc(got.Disclosures, func(d model.PRDisclosure) bool {
			return d.Kind == "reasons-incomplete" && strings.Contains(d.Reason, "not confirmed")
		}) {
			t.Fatalf("unconfirmed request not disclosed: %+v", got.Disclosures)
		}
	})
}

// TestPRInboxUnevaluableHitMakesStreamLossy feeds the review stream a hit it
// cannot evaluate (no state) for a PR the author stream already admitted. The
// review stream must not then prove the review relationship absent.
func TestPRInboxUnevaluableHitMakesStreamLossy(t *testing.T) {
	broken := inboxHit(1, "octocat")
	delete(broken, "state")
	f := inboxFixture(t, map[string][]any{"author": {inboxHit(1, "octocat")}, "review": {broken}}, nil)
	got := inboxCollect(t, f, config.PRInboxRequest{})
	if got.Count != 1 || got.PRs[0].ReasonsComplete {
		t.Fatalf("skipped review hit let reasons be marked complete: %+v", got)
	}
}
