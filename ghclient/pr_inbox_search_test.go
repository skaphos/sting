// SPDX-License-Identifier: MIT
package ghclient

import (
	"net/http"
	"slices"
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
