// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/model"
)

// inboxHit is a search-shaped PR: issue search carries author and assignees but
// no requested reviewers, refs, or teams.
func inboxHit(n int, author string, assignees ...string) map[string]any {
	p := prPayload(n)
	p["html_url"] = fmt.Sprintf("https://github.com/acme/api/pull/%d", n)
	p["user"] = map[string]any{"login": author}
	list := []any{}
	for _, a := range assignees {
		list = append(list, map[string]any{"login": a})
	}
	p["assignees"] = list
	p["repository_url"] = "https://api.github.com/repos/acme/api"
	p["pull_request"] = map[string]any{}
	for _, k := range []string{"requested_reviewers", "requested_teams", "base", "head"} {
		delete(p, k)
	}
	return p
}

// inboxRole names the relationship stream a search query belongs to.
func inboxRole(q string) string {
	switch {
	case strings.Contains(q, "review-requested:"):
		return "review"
	case strings.Contains(q, "assignee:"):
		return "assignee"
	case strings.Contains(q, "author:"):
		return "author"
	}
	return ""
}

// inboxFixture serves search streams and per-PR reads; repository listing is
// an error because the inbox must not enumerate repositories or their PRs.
func inboxFixture(t *testing.T, streams map[string][]any, read func(w http.ResponseWriter, n int)) *prFixture {
	t.Helper()
	return newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			prJSON(t, w, map[string]any{"login": "octocat"})
		case r.URL.Path == "/search/issues":
			items := streams[inboxRole(r.URL.Query().Get("q"))]
			if items == nil {
				items = []any{}
			}
			prJSON(t, w, map[string]any{"total_count": len(items), "items": items})
		case strings.HasPrefix(r.URL.Path, "/repos/acme/api/pulls/") && read != nil:
			n, e := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/repos/acme/api/pulls/"))
			if e != nil {
				t.Error(e)
			}
			read(w, n)
		default:
			t.Errorf("inbox listed or read beyond search: %s", r.URL.RequestURI())
			http.Error(w, "unexpected", 500)
		}
	})
}
func inboxCollect(t *testing.T, f *prFixture, req config.PRInboxRequest) model.PRInboxResult {
	t.Helper()
	c, e := New("", f.server.URL+"/", 100)
	if e != nil {
		t.Fatal(e)
	}
	q, e := config.Default().ResolvePRInbox(req)
	if e != nil {
		t.Fatal(e)
	}
	got, e := c.CollectPRInbox(context.Background(), q)
	if e != nil {
		t.Fatal(e)
	}
	return got
}
func inboxEntry(got model.PRInboxResult, n int) (model.PRInboxEntry, bool) {
	i := slices.IndexFunc(got.PRs, func(e model.PRInboxEntry) bool { return e.PR.Number == n })
	if i < 0 {
		return model.PRInboxEntry{}, false
	}
	return got.PRs[i], true
}

func TestPRInboxIdentityAndUnion(t *testing.T) {
	mine := inboxHit(1, "octocat", "octocat")
	f := inboxFixture(t, map[string][]any{"author": {mine}, "assignee": {mine}, "review": {mine, inboxHit(3, "other")}}, nil)
	got := inboxCollect(t, f, config.PRInboxRequest{Scope: "repos", Repos: []string{"acme/api"}})
	if got.Count != 2 || got.Query.User != "octocat" || got.Cost.IdentityRequests != 1 || got.Cost.Consumed != 4 || got.Cost.HistoryRequests != 0 || got.Truncated {
		t.Fatalf("inbox union: %+v", got)
	}
	one, _ := inboxEntry(got, 1)
	if !slices.Equal(one.Reasons, []model.PRRelationship{model.PRAuthored, model.PRAssigned, model.PRReviewRequested}) || !one.ReasonsComplete {
		t.Fatalf("reason union/order: %+v", one)
	}
	three, _ := inboxEntry(got, 3)
	if !slices.Equal(three.Reasons, []model.PRRelationship{model.PRReviewRequested}) || !three.ReasonsComplete {
		t.Fatalf("review-only hit: %+v", three)
	}
	for _, req := range f.requests {
		if strings.Contains(req, "/search/issues") && !strings.Contains(req, "repo%3Aacme%2Fapi") {
			t.Fatalf("repos scope lost its repo qualifier: %s", req)
		}
		if strings.Contains(req, "review-requested") && !strings.Contains(req, "user-review-requested%3A%40me") {
			t.Fatalf("authenticated inbox did not search direct requests: %s", req)
		}
	}
}

func TestPRInboxOrgScopeSearchesInsteadOfEnumerating(t *testing.T) {
	f := inboxFixture(t, map[string][]any{"review": {inboxHit(7, "other")}}, func(w http.ResponseWriter, n int) {
		p := prPayload(n)
		p["user"] = map[string]any{"login": "other"}
		p["requested_reviewers"] = []any{map[string]any{"login": "octocat"}}
		prJSON(t, w, p)
	})
	got := inboxCollect(t, f, config.PRInboxRequest{Scope: "org", Org: "acme", User: "octocat"})
	if got.Count != 1 || got.Cost.Consumed != 4 || got.Truncated {
		t.Fatalf("org inbox: %+v", got)
	}
	for _, req := range f.requests {
		if strings.Contains(req, "/orgs/") {
			t.Fatalf("org scope enumerated repositories: %s", req)
		}
		if strings.Contains(req, "/search/issues") && !strings.Contains(req, "org%3Aacme") {
			t.Fatalf("org scope lost its org qualifier: %s", req)
		}
	}
	if entry := got.PRs[0]; !entry.ReasonsComplete || entry.PR.HeadRef == nil || !slices.Equal(entry.Reasons, []model.PRRelationship{model.PRReviewRequested}) {
		t.Fatalf("confirmed review request lacks the PR record: %+v", entry)
	}
}

func TestPRInboxIdentityFailure(t *testing.T) {
	f := newPRFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		prJSON(t, w, map[string]any{"message": "unauthenticated"})
	})
	c, e := New("", f.server.URL+"/", 100)
	if e != nil {
		t.Fatal(e)
	}
	q, e := config.Default().ResolvePRInbox(config.PRInboxRequest{})
	if e != nil {
		t.Fatal(e)
	}
	got, e := c.CollectPRInbox(context.Background(), q)
	if e == nil || got.SchemaVersion == "" || got.Count != 0 || got.Query.User != "" || got.Cost.IdentityRequests != 1 || !got.Truncated {
		t.Fatalf("identity failure: %+v %v", got, e)
	}
}
