// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/model"
)

// orgSearchItem is a search candidate in an arbitrary org repository.
func orgSearchItem(repo string, n int) map[string]any {
	p := prPayload(n)
	p["html_url"] = fmt.Sprintf("https://github.com/%s/pull/%d", repo, n)
	p["repository_url"] = "https://api.github.com/repos/" + repo
	p["pull_request"] = map[string]any{}
	return p
}

// Org activity is discovered through one org-qualified search stream rather
// than by enumerating repositories, and private repositories stay visible.
func TestPROrgActivitySearchesOrg(t *testing.T) {
	var query string
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/issues" {
			t.Errorf("org activity left the search stream: %s", r.URL.Path)
			http.Error(w, "unexpected", 500)
			return
		}
		query = r.URL.Query().Get("q")
		private := orgSearchItem("acme/c", 2)
		private["repository"] = map[string]any{"full_name": "acme/c", "private": true}
		other := orgSearchItem("elsewhere/x", 3)
		prJSON(t, w, map[string]any{"total_count": 3, "items": []any{orgSearchItem("acme/a", 1), private, other}})
	})
	c, e := New("", f.server.URL+"/", 100)
	if e != nil {
		t.Fatal(e)
	}
	q, e := config.Default().ResolvePRs(config.PRRequest{Scope: "org", Org: "acme", TimeBasis: "created"}, prClock)
	if e != nil {
		t.Fatal(e)
	}
	got, e := c.CollectPRs(context.Background(), q)
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{"is:pr", "org:acme", "created:2026-08-17..2026-08-26"} {
		if !strings.Contains(query, want) {
			t.Errorf("query %q lacks %q", query, want)
		}
	}
	if strings.Contains(query, "author:") || strings.Contains(query, "is:public") {
		t.Errorf("org query over-restricted: %q", query)
	}
	if got.Count != 2 || got.Truncated || got.Cost.Consumed != 1 || got.PRs[1].PR.Repo != "acme/c" {
		t.Fatalf("org evidence: %+v", got)
	}
	for _, d := range got.Disclosures {
		if d.Kind == "visibility" && !strings.Contains(d.Reason, "search index") {
			t.Errorf("visibility note does not name search discovery: %q", d.Reason)
		}
	}
}

// A search-only PR query observes only the search resource, so its cost report
// must carry the search quota (including an observed zero) and no core quota.
func TestPRSearchOnlyCostReportsSearchQuota(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Resource", "search")
		w.Header().Set("X-RateLimit-Limit", "30")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "1787000000")
		prJSON(t, w, map[string]any{"total_count": 0, "items": []any{}})
	})
	c, e := New("", f.server.URL+"/", 100)
	if e != nil {
		t.Fatal(e)
	}
	q, e := config.Default().ResolvePRs(config.PRRequest{Scope: "org", Org: "acme", TimeBasis: "created"}, prClock)
	if e != nil {
		t.Fatal(e)
	}
	got, e := c.CollectPRs(context.Background(), q)
	if e != nil {
		t.Fatal(e)
	}
	if got.Cost.Quota != nil {
		t.Errorf("core quota = %+v, want nil for a search-only query", got.Cost.Quota)
	}
	sq := got.Cost.SearchQuota
	if sq == nil || sq.Limit != 30 || sq.Remaining != 0 {
		t.Fatalf("search quota = %+v, want observed 0/30", sq)
	}
	b, err := json.Marshal(got.Cost)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["search_quota"]; !ok {
		t.Errorf("cost JSON lacks search_quota: %s", b)
	}
	if _, ok := m["quota"]; ok {
		t.Errorf("cost JSON has core quota for a search-only query: %s", b)
	}
}

// Every qualifier the query resolves to narrows the search stream; the window
// bound for the any basis rests on updated_at, not on repository push time.
func TestPROrgActivityQualifiers(t *testing.T) {
	no := false
	yes := true
	cases := []struct {
		req  config.PRRequest
		want []string
	}{
		{config.PRRequest{Author: "octocat"}, []string{"author:octocat", "created:<=2026-08-26", "updated:>=2026-08-17"}},
		{config.PRRequest{TimeBasis: "closed", State: "closed"}, []string{"updated:>=2026-08-17", "is:closed is:unmerged"}},
		{config.PRRequest{TimeBasis: "merged", State: "merged", Draft: &no}, []string{"merged:2026-08-17..2026-08-26", "is:merged", "draft:false"}},
		{config.PRRequest{TimeBasis: "updated", State: "open", Draft: &yes}, []string{"updated:2026-08-17..2026-08-26", "is:open", "draft:true"}},
	}
	for _, tc := range cases {
		tc.req.Scope, tc.req.Org = "org", "acme"
		q, e := config.Default().ResolvePRs(tc.req, prClock)
		if e != nil {
			t.Fatal(e)
		}
		got, e := windowSearchQueries(q)
		if e != nil || len(got) != 1 {
			t.Fatalf("%+v: %v %v", tc.req, got, e)
		}
		for _, want := range append(tc.want, "org:acme") {
			if !strings.Contains(got[0], want) {
				t.Errorf("%+v: query %q lacks %q", tc.req, got[0], want)
			}
		}
	}
}

// The motivating defect: with one request per repository, a large org spent
// the budget on alphabetically early repositories. Search cost now follows the
// matching PRs: the same results cost the same whether the org holds ten
// repositories or thousands, and the repository list is never read.
func TestPROrgActivityCostIndependentOfRepoCount(t *testing.T) {
	for _, repos := range []int{10, 3000} {
		t.Run(strconv.Itoa(repos), func(t *testing.T) {
			f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/search/issues" {
					t.Errorf("org activity enumerated repositories: %s", r.URL.Path)
					http.Error(w, "unexpected", 500)
					return
				}
				// Two matches in the alphabetically last repositories.
				items := []any{orgSearchItem(fmt.Sprintf("acme/r%05d", repos-1), 1), orgSearchItem(fmt.Sprintf("acme/r%05d", repos-2), 2)}
				prJSON(t, w, map[string]any{"total_count": len(items), "items": items})
			})
			c, e := New("", f.server.URL+"/", 100)
			if e != nil {
				t.Fatal(e)
			}
			q, e := config.Default().ResolvePRs(config.PRRequest{Scope: "org", Org: "acme", TimeBasis: "created"}, prClock)
			if e != nil {
				t.Fatal(e)
			}
			got, e := c.CollectPRs(context.Background(), q)
			if e != nil {
				t.Fatal(e)
			}
			if got.Count != 2 || got.Truncated || got.Cost.Consumed != 1 || f.count() != 1 {
				t.Fatalf("org cost scaled with repositories: count=%d requests=%d cost=%+v", got.Count, f.count(), got.Cost)
			}
		})
	}
}

// Results past one page cost one request per page, not per repository.
func TestPROrgActivityPagesFollowResults(t *testing.T) {
	const total = 250
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		items := []any{}
		for i := (page - 1) * 100; i < min(page*100, total); i++ {
			items = append(items, orgSearchItem(fmt.Sprintf("acme/r%05d", i), i+1))
		}
		if page*100 < total {
			w.Header().Set("Link", fmt.Sprintf("<http://%s/search/issues?page=%d>; rel=\"next\"", r.Host, page+1))
		}
		prJSON(t, w, map[string]any{"total_count": total, "items": items})
	})
	c, e := New("", f.server.URL+"/", 100)
	if e != nil {
		t.Fatal(e)
	}
	zero := 0
	q, e := config.Default().ResolvePRs(config.PRRequest{Scope: "org", Org: "acme", TimeBasis: "created", MaxPRs: &zero}, prClock)
	if e != nil {
		t.Fatal(e)
	}
	got, e := c.CollectPRs(context.Background(), q)
	if e != nil {
		t.Fatal(e)
	}
	if got.Count != total || got.Truncated || got.Cost.Consumed != 3 {
		t.Fatalf("org search paging: count=%d cost=%+v", got.Count, got.Cost)
	}
}

// A capped org search is a discovery gap, not a silent subset.
func TestPROrgActivitySearchCapDisclosed(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events") {
			prJSON(t, w, []any{})
			return
		}
		prJSON(t, w, map[string]any{"total_count": 5000, "incomplete_results": false, "items": []any{orgSearchItem("acme/api", 1)}})
	})
	c, e := New("", f.server.URL+"/", 100)
	if e != nil {
		t.Fatal(e)
	}
	q, e := config.Default().ResolvePRs(config.PRRequest{Scope: "org", Org: "acme"}, prClock)
	if e != nil {
		t.Fatal(e)
	}
	got, e := c.CollectPRs(context.Background(), q)
	if e != nil {
		t.Fatal(e)
	}
	capped, bound := false, false
	for _, d := range got.Disclosures {
		capped = capped || d.Kind == "search-capped"
		bound = bound || (d.Kind == "time-basis" && strings.Contains(d.Reason, "updated since"))
	}
	if !capped || !bound || !got.Truncated || got.Coverage.DiscoveryComplete {
		t.Fatalf("capped org search not disclosed: %+v", got)
	}
}

// Author-less search bounded by an org shares the org discovery path.
func TestPRSearchWithoutAuthorUsesBoundedTargets(t *testing.T) {
	var query string
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Get("q")
		prJSON(t, w, map[string]any{"total_count": 1, "items": []any{orgSearchItem("acme/api", 1)}})
	})
	c, e := New("", f.server.URL+"/", 100)
	if e != nil {
		t.Fatal(e)
	}
	q, e := config.Default().ResolvePRs(config.PRRequest{Org: "acme", TimeBasis: "created"}, prClock)
	if e != nil {
		t.Fatal(e)
	}
	if q.Scope != model.ScopeSearch {
		t.Fatalf("scope %s", q.Scope)
	}
	got, e := c.CollectPRs(context.Background(), q)
	if e != nil {
		t.Fatal(e)
	}
	if got.Count != 1 || !strings.Contains(query, "org:acme") || strings.Contains(query, "author:") {
		t.Fatalf("bounded author-less search: %q %+v", query, got)
	}
}

// Repository enumeration remains for the PR inbox; an unreadable repository is
// disclosed and skipped without stopping the walk.
func TestPROrgWalkContinuesPastUnreadableRepo(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/orgs/acme/repos" {
			if r.URL.Query().Get("sort") != "full_name" {
				t.Error("unstable org traversal")
			}
			prJSON(t, w, []any{map[string]any{"full_name": "acme/b"}, map[string]any{"full_name": "acme/a"}, map[string]any{"full_name": "acme/c", "private": true}})
			return
		}
		if strings.Contains(r.URL.Path, "/acme/b/") {
			w.WriteHeader(404)
			prJSON(t, w, map[string]any{"message": "hidden"})
			return
		}
		prJSON(t, w, []any{prPayload(1)})
	})
	c, e := New("", f.server.URL+"/", 100)
	if e != nil {
		t.Fatal(e)
	}
	s, e := c.newPRSession(100)
	if e != nil {
		t.Fatal(e)
	}
	visited := []string{}
	e = s.walkPRRepos(context.Background(), model.ScopeOrg, nil, "acme", func(repo string) error {
		visited = append(visited, repo)
		_, err := s.listPRPages(context.Background(), repo, "open", func([]model.PullRequest) error { return nil }, func() bool { return false })
		return err
	}, func() bool { return false })
	if e != nil {
		t.Fatal(e)
	}
	if strings.Join(visited, ",") != "acme/a,acme/b,acme/c" || s.client.budget.Consumed() != 4 {
		t.Fatalf("org walk: visited=%v consumed=%d", visited, s.client.budget.Consumed())
	}
	found := false
	for _, d := range s.disclosures {
		if d.Kind == "repo-skipped" && d.Repo == "acme/b" {
			found = true
		}
	}
	if !found || s.coverage.DiscoveryComplete {
		t.Fatal("skip not attributable")
	}
}
