// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/skaphos/sting/model"
)

// newTestClient builds a Client pointed at the given test server.
func newTestClient(t *testing.T, serverURL string, perPage int) *Client {
	t.Helper()
	c, err := New("test-token", serverURL+"/", perPage)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// ghWithTransport builds a bare go-github client over tr. Construction only
// fails on a nil transport, which no caller passes.
func ghWithTransport(tr http.RoundTripper) *github.Client {
	gh, err := github.NewClient(github.WithTransport(tr))
	if err != nil {
		panic(err)
	}
	return gh
}

// searchResponse is one item's worth of a commit-search response.
const searchBody = `{
  "total_count": 1,
  "incomplete_results": false,
  "items": [
    {
      "sha": "abc123",
      "html_url": "https://example.com/c/abc123",
      "author": {"login": "octocat"},
      "repository": {"full_name": "skaphos/sting"},
      "commit": {
        "message": "search commit message",
        "author": {"name": "Octo Cat", "email": "octo@example.com", "date": "2026-05-20T10:00:00Z"}
      }
    }
  ]
}`

// repoCommitsBody is a list of repository commits for one repo.
const repoCommitsBody = `[
  {
    "sha": "def456",
    "html_url": "https://example.com/c/def456",
    "author": {"login": "octocat"},
    "commit": {
      "message": "repo commit message",
      "author": {"name": "Octo Cat", "email": "octo@example.com", "date": "2026-05-21T11:00:00Z"}
    }
  }
]`

const orgReposBody = `[{"full_name": "skaphos/sting"}]`

const getCommitStatsBody = `{
  "sha": "def456",
  "stats": {"additions": 42, "deletions": 7, "total": 49},
  "files": [
    {
      "filename": "README.md",
      "status": "modified",
      "additions": 4,
      "deletions": 1,
      "changes": 5,
      "patch": "@@ -1 +1 @@\n-old\n+new\n"
    },
    {
      "filename": "new.go",
      "status": "added",
      "additions": 2,
      "deletions": 0,
      "changes": 2,
      "patch": "@@ -0,0 +1,2 @@\n+package main\n+func main() {}\n"
    }
  ]
}`

const getSearchCommitStatsBody = `{
  "sha": "abc123",
  "stats": {"additions": 3, "deletions": 2, "total": 5}
}`

func TestCollectScopeSearch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "search/commits") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(searchBody))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat",
		Scope:  model.ScopeSearch,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 1 || len(res.Commits) != 1 {
		t.Fatalf("Count = %d, len(Commits) = %d, want 1/1", res.Count, len(res.Commits))
	}
	cm := res.Commits[0]
	if cm.SHA != "abc123" {
		t.Errorf("SHA = %q, want abc123", cm.SHA)
	}
	if cm.Repo != "skaphos/sting" {
		t.Errorf("Repo = %q, want skaphos/sting", cm.Repo)
	}
	if cm.Author != "octocat" {
		t.Errorf("Author = %q, want octocat", cm.Author)
	}
	if cm.Message != "search commit message" {
		t.Errorf("Message = %q", cm.Message)
	}
	want := time.Date(2026, 5, 20, 10, 0, 0, 0, time.UTC)
	if !cm.Date.Equal(want) {
		t.Errorf("Date = %v, want %v", cm.Date, want)
	}
	if res.Scope != model.ScopeSearch {
		t.Errorf("Scope = %q", res.Scope)
	}
	if res.Provider != model.ProviderGitHub {
		t.Errorf("Provider = %q, want github", res.Provider)
	}
	if res.Until.IsZero() {
		t.Error("Until should be defaulted to now, got zero")
	}
}

func TestCollectScopeRepos(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(repoCommitsBody))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat",
		Scope:  model.ScopeRepos,
		Repos:  []string{"skaphos/sting"},
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("Count = %d, want 1", res.Count)
	}
	cm := res.Commits[0]
	if cm.SHA != "def456" {
		t.Errorf("SHA = %q, want def456", cm.SHA)
	}
	if cm.Repo != "skaphos/sting" {
		t.Errorf("Repo = %q, want skaphos/sting", cm.Repo)
	}
	if cm.Author != "octocat" {
		t.Errorf("Author = %q, want octocat", cm.Author)
	}
	if cm.Message != "repo commit message" {
		t.Errorf("Message = %q", cm.Message)
	}
	want := time.Date(2026, 5, 21, 11, 0, 0, 0, time.UTC)
	if !cm.Date.Equal(want) {
		t.Errorf("Date = %v, want %v", cm.Date, want)
	}
}

func TestCollectScopeOrg(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/orgs/skaphos/repos"):
			_, _ = w.Write([]byte(orgReposBody))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			_, _ = w.Write([]byte(repoCommitsBody))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat",
		Scope:  model.ScopeOrg,
		Org:    "skaphos",
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("Count = %d, want 1", res.Count)
	}
	if res.Commits[0].SHA != "def456" {
		t.Errorf("SHA = %q, want def456", res.Commits[0].SHA)
	}
}

func TestCollectScopeOrgStopsRepoPaginationAtMaxCommits(t *testing.T) {
	const firstPage = `[{"full_name":"skaphos/sting"}]`
	const twoCommits = `[
		{"sha":"one","commit":{"message":"first","author":{"date":"2026-05-21T11:00:00Z"}}},
		{"sha":"two","commit":{"message":"second","author":{"date":"2026-05-21T12:00:00Z"}}}
	]`
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/orgs/skaphos/repos"):
			if r.URL.Query().Get("page") == "2" {
				t.Errorf("org repo pagination should stop once MaxCommits is reached")
			}
			w.Header().Set("Link", `<https://api.github.test/orgs/skaphos/repos?page=2>; rel="next"`)
			_, _ = w.Write([]byte(firstPage))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			_, _ = w.Write([]byte(twoCommits))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author:     "octocat",
		Scope:      model.ScopeOrg,
		Org:        "skaphos",
		MaxCommits: 1,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("Count = %d, want 1", res.Count)
	}
	if !res.Truncated {
		t.Error("Truncated = false, want true")
	}
}

// TestCollectScopeOrgSkipsBadRepo verifies that an org scan does not abort when
// one repo cannot be listed (here an empty repo returning 409): the bad repo is
// recorded in Result.Skipped and enumeration continues to the healthy repo.
func TestCollectScopeOrgSkipsBadRepo(t *testing.T) {
	const twoRepos = `[{"full_name":"skaphos/empty"},{"full_name":"skaphos/sting"}]`
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/orgs/skaphos/repos"):
			_, _ = w.Write([]byte(twoRepos))
		case strings.Contains(r.URL.Path, "/repos/skaphos/empty/commits"):
			http.Error(w, `{"message":"Git Repository is empty."}`, http.StatusConflict)
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			_, _ = w.Write([]byte(repoCommitsBody))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat",
		Scope:  model.ScopeOrg,
		Org:    "skaphos",
	})
	if err != nil {
		t.Fatalf("Collect: %v (org scan must not abort on one bad repo)", err)
	}
	if res.Count != 1 || len(res.Commits) != 1 {
		t.Fatalf("Count = %d, len = %d, want 1/1 (healthy repo only)", res.Count, len(res.Commits))
	}
	if res.Commits[0].SHA != "def456" {
		t.Errorf("SHA = %q, want def456", res.Commits[0].SHA)
	}
	if len(res.Skipped) != 1 {
		t.Fatalf("Skipped = %+v, want exactly one entry", res.Skipped)
	}
	if res.Skipped[0].Repo != "skaphos/empty" || res.Skipped[0].Reason != "empty repository" {
		t.Errorf("Skipped[0] = %+v, want {skaphos/empty empty repository}", res.Skipped[0])
	}
}

// TestCollectScopeOrgAbortsOnFatal verifies that a global failure (here a 5xx)
// still aborts the org scan rather than being silently skipped per repo — only
// per-repo conditions are skippable.
func TestCollectScopeOrgAbortsOnFatal(t *testing.T) {
	const oneRepo = `[{"full_name":"skaphos/sting"}]`
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/orgs/skaphos/repos"):
			_, _ = w.Write([]byte(oneRepo))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	if _, err := c.Collect(context.Background(), model.Query{
		Author: "octocat",
		Scope:  model.ScopeOrg,
		Org:    "skaphos",
	}); err == nil {
		t.Fatal("Collect: want error on 5xx; global failures must not be skipped")
	}
}

// openPRsBody lists one open pull request, number 5.
const openPRsBody = `[{"number": 5, "state": "open"}]`

// prCommitsBody is the commit list for PR #5. It contains: a commit already on
// the default branch (def456, must dedup), an in-window commit by the queried
// author on the PR branch (pr789, the target evidence), a commit by a different
// author (other1, must be filtered), and an out-of-window commit by the author
// (old1, must be filtered).
const prCommitsBody = `[
  {
    "sha": "def456",
    "author": {"login": "octocat"},
    "commit": {"message": "repo commit message", "author": {"name": "Octo Cat", "email": "octo@example.com", "date": "2026-05-21T11:00:00Z"}}
  },
  {
    "sha": "pr789",
    "html_url": "https://example.com/c/pr789",
    "author": {"login": "octocat"},
    "commit": {"message": "wip on PR branch", "author": {"name": "Octo Cat", "email": "octo@example.com", "date": "2026-05-22T09:00:00Z"}}
  },
  {
    "sha": "other1",
    "author": {"login": "someoneelse"},
    "commit": {"message": "not our author", "author": {"name": "Someone Else", "email": "else@example.com", "date": "2026-05-22T09:30:00Z"}}
  },
  {
    "sha": "old1",
    "author": {"login": "octocat"},
    "commit": {"message": "before the window", "author": {"name": "Octo Cat", "email": "octo@example.com", "date": "2026-04-01T09:00:00Z"}}
  }
]`

func TestCollectScopeReposWithPullRequests(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/pulls/5/commits"):
			_, _ = w.Write([]byte(prCommitsBody))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/pulls"):
			_, _ = w.Write([]byte(openPRsBody))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			_, _ = w.Write([]byte(repoCommitsBody))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author:              "octocat",
		Scope:               model.ScopeRepos,
		Repos:               []string{"skaphos/sting"},
		Since:               time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		Until:               time.Date(2026, 5, 31, 0, 0, 0, 0, time.UTC),
		IncludePullRequests: true,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	bySHA := map[string]model.Commit{}
	for _, cm := range res.Commits {
		bySHA[cm.SHA] = cm
	}
	if len(res.Commits) != 2 {
		t.Fatalf("len(Commits) = %d, want 2; got %v", len(res.Commits), bySHA)
	}
	repoCommit, ok := bySHA["def456"]
	if !ok {
		t.Fatal("missing default-branch commit def456")
	}
	if repoCommit.Source != "repo" {
		t.Errorf("def456 Source = %q, want repo", repoCommit.Source)
	}
	prCommit, ok := bySHA["pr789"]
	if !ok {
		t.Fatal("missing PR-branch commit pr789")
	}
	if prCommit.Source != "pull/5" {
		t.Errorf("pr789 Source = %q, want pull/5", prCommit.Source)
	}
	if _, ok := bySHA["other1"]; ok {
		t.Error("other1 (different author) should have been filtered out")
	}
	if _, ok := bySHA["old1"]; ok {
		t.Error("old1 (out of window) should have been filtered out")
	}
}

// twoRepoCommitsBody is a two-commit default-branch listing for one repo.
const twoRepoCommitsBody = `[
  {
    "sha": "def456",
    "html_url": "https://example.com/c/def456",
    "author": {"login": "octocat"},
    "commit": {"message": "first", "author": {"name": "Octo Cat", "email": "octo@example.com", "date": "2026-05-21T11:00:00Z"}}
  },
  {
    "sha": "def457",
    "html_url": "https://example.com/c/def457",
    "author": {"login": "octocat"},
    "commit": {"message": "second", "author": {"name": "Octo Cat", "email": "octo@example.com", "date": "2026-05-20T11:00:00Z"}}
  }
]`

// TestCollectReposPullRequestsRespectMaxCommits verifies that once the
// default-branch listing already exceeds MaxCommits for a repo, PR enumeration
// is skipped entirely (no wasted API calls) rather than fetching commits the
// final clip would discard. The client fetches one commit past the cap to detect
// truncation, so the default branch must return MaxCommits+1 commits to fill the
// per-repo budget; here MaxCommits=1 with a two-commit default branch.
func TestCollectReposPullRequestsRespectMaxCommits(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/pulls"):
			t.Errorf("PR enumeration should be skipped once MaxCommits is reached; got %q", r.URL.Path)
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			_, _ = w.Write([]byte(twoRepoCommitsBody))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author:              "octocat",
		Scope:               model.ScopeRepos,
		Repos:               []string{"skaphos/sting"},
		IncludePullRequests: true,
		MaxCommits:          1,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 1 || len(res.Commits) != 1 {
		t.Fatalf("Count = %d, len = %d, want 1/1", res.Count, len(res.Commits))
	}
	if !res.Truncated {
		t.Error("Truncated = false, want true when more commits than MaxCommits exist")
	}
	if res.Commits[0].SHA != "def456" {
		t.Errorf("SHA = %q, want def456", res.Commits[0].SHA)
	}
}

// TestCollectExactMaxCommitsNotTruncated verifies the false-Truncated fix: when
// exactly MaxCommits commits exist and none are dropped, Truncated is false even
// though the cap was reached. The client fetches one past the cap and, finding
// nothing extra, leaves Truncated unset.
func TestCollectExactMaxCommitsNotTruncated(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(twoRepoCommitsBody)) // exactly two commits, no next page
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author:     "octocat",
		Scope:      model.ScopeRepos,
		Repos:      []string{"skaphos/sting"},
		MaxCommits: 2,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 2 || len(res.Commits) != 2 {
		t.Fatalf("Count = %d, len = %d, want 2/2", res.Count, len(res.Commits))
	}
	if res.Truncated {
		t.Error("Truncated = true, want false when exactly MaxCommits commits exist and none dropped")
	}
}

func TestCollectUnsupportedScope(t *testing.T) {
	c, err := New("", "", 10)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Collect(context.Background(), model.Query{Scope: model.Scope("bogus")}); err == nil {
		t.Fatal("expected error for unsupported scope")
	}
	if _, err := c.Collect(context.Background(), model.Query{Scope: model.Scope("")}); err == nil {
		t.Fatal("expected error for empty scope")
	}
}

func TestListReposEmpty(t *testing.T) {
	c, err := New("", "", 10)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Collect(context.Background(), model.Query{Scope: model.ScopeRepos}); err == nil {
		t.Fatal("expected error for empty repos")
	}
}

func TestListReposInvalidTarget(t *testing.T) {
	c, err := New("", "", 10)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Collect(context.Background(), model.Query{
		Scope: model.ScopeRepos,
		Repos: []string{"noslash"},
	}); err == nil {
		t.Fatal("expected error for invalid repo target")
	}
}

func TestListOrgEmpty(t *testing.T) {
	c, err := New("", "", 10)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Collect(context.Background(), model.Query{Scope: model.ScopeOrg}); err == nil {
		t.Fatal("expected error for empty org")
	}
}

func TestCollectMaxCommitsTruncation(t *testing.T) {
	// Search returns two items; MaxCommits=1 should clip and mark truncated.
	const twoItems = `{
      "total_count": 2,
      "incomplete_results": false,
      "items": [
        {"sha": "one", "repository": {"full_name": "o/r"}, "commit": {"message": "m1", "author": {"date": "2026-05-20T10:00:00Z"}}},
        {"sha": "two", "repository": {"full_name": "o/r"}, "commit": {"message": "m2", "author": {"date": "2026-05-20T11:00:00Z"}}}
      ]
    }`
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(twoItems))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author:     "octocat",
		Scope:      model.ScopeSearch,
		MaxCommits: 1,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if !res.Truncated {
		t.Error("Truncated = false, want true")
	}
	if res.Count != 1 || len(res.Commits) != 1 {
		t.Fatalf("Count = %d, len = %d, want 1/1", res.Count, len(res.Commits))
	}
	if res.Commits[0].SHA != "one" {
		t.Errorf("SHA = %q, want one", res.Commits[0].SHA)
	}
}

func TestCollectIncludeStats(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits/def456"):
			_, _ = w.Write([]byte(getCommitStatsBody))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			_, _ = w.Write([]byte(repoCommitsBody))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author:       "octocat",
		Scope:        model.ScopeRepos,
		Repos:        []string{"skaphos/sting"},
		IncludeStats: true,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("Count = %d, want 1", res.Count)
	}
	cm := res.Commits[0]
	if cm.Additions != 42 || cm.Deletions != 7 {
		t.Errorf("Additions/Deletions = %d/%d, want 42/7", cm.Additions, cm.Deletions)
	}
	if cm.Changes != 49 {
		t.Errorf("Changes = %d, want 49", cm.Changes)
	}
}

func TestCollectSearchIncludeStats(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits/abc123"):
			_, _ = w.Write([]byte(getSearchCommitStatsBody))
		case strings.Contains(r.URL.Path, "search/commits"):
			_, _ = w.Write([]byte(searchBody))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author:       "octocat",
		Scope:        model.ScopeSearch,
		IncludeStats: true,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	cm := res.Commits[0]
	if cm.Additions != 3 || cm.Deletions != 2 || cm.Changes != 5 {
		t.Errorf("stats = +%d/-%d/%d, want +3/-2/5", cm.Additions, cm.Deletions, cm.Changes)
	}
}

func TestCollectIncludeFilesAndDiffs(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits/def456"):
			_, _ = w.Write([]byte(getCommitStatsBody))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			_, _ = w.Write([]byte(repoCommitsBody))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author:       "octocat",
		Scope:        model.ScopeRepos,
		Repos:        []string{"skaphos/sting"},
		IncludeFiles: true,
		IncludeDiffs: true,
		MaxDiffBytes: 24,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	files := res.Commits[0].Files
	if len(files) != 2 {
		t.Fatalf("len(Files) = %d, want 2", len(files))
	}
	if files[0].Path != "README.md" || files[0].Status != "modified" {
		t.Errorf("first file = %+v, want README.md modified", files[0])
	}
	if files[0].Patch == "" {
		t.Fatal("first file patch should be included")
	}
	if !files[1].PatchTruncated {
		t.Errorf("second file PatchTruncated = false, want true after shared budget")
	}
}

func TestNewMalformedBaseURL(t *testing.T) {
	if _, err := New("", "://bad", 10); err == nil {
		t.Fatal("expected error for malformed baseURL")
	}
}

func TestNewPerPageClamping(t *testing.T) {
	// perPage < 1 and > 100 should both clamp without error.
	for _, pp := range []int{0, -5, 200} {
		c, err := New("", "", pp)
		if err != nil {
			t.Fatalf("New(perPage=%d): %v", pp, err)
		}
		if c.perPage != 100 {
			t.Errorf("New(perPage=%d).perPage = %d, want 100", pp, c.perPage)
		}
	}
	// In-range value is preserved.
	c, err := New("", "", 50)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.perPage != 50 {
		t.Errorf("perPage = %d, want 50", c.perPage)
	}
}

// TestCollectScopeOrgStopsAtReposPushedBeforeWindow verifies that an org scan
// asks for repositories most-recently-pushed first and stops at the first one
// asks for repositories most-recently-pushed first and does not scan the ones
// last pushed before the window opened, instead of spending a request on every
// dormant repository in the org. A repository without a push timestamp is still
// scanned wherever it appears, including after a stale repository and on a
// later page. A repository pushed shortly before the window opened is also
// still scanned, because a commit from a skewed clock can be dated inside the
// window even though its push was not. The repositories left unscanned are
// disclosed.
func TestCollectScopeOrgSkipsReposPushedBeforeWindow(t *testing.T) {
	const repos = `[
		{"full_name":"skaphos/sting","pushed_at":"2026-05-21T12:00:00Z"},
		{"full_name":"skaphos/unknown"},
		{"full_name":"skaphos/skewed","pushed_at":"2026-05-19T23:59:00Z"},
		{"full_name":"skaphos/dormant","pushed_at":"2026-05-18T23:59:00Z"},
		{"full_name":"skaphos/older","pushed_at":"2023-01-01T00:00:00Z"}
	]`
	const page2 = `[
		{"full_name":"skaphos/oldest","pushed_at":"2022-01-01T00:00:00Z"},
		{"full_name":"skaphos/late-unknown"}
	]`
	var scanned []string
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/orgs/skaphos/repos"):
			if got := r.URL.Query().Get("sort"); got != "pushed" {
				t.Errorf("sort = %q, want pushed", got)
			}
			if got := r.URL.Query().Get("direction"); got != "desc" {
				t.Errorf("direction = %q, want desc", got)
			}
			if r.URL.Query().Get("page") == "2" {
				_, _ = w.Write([]byte(page2))
				return
			}
			w.Header().Set("Link", `<https://api.github.test/orgs/skaphos/repos?page=2>; rel="next"`)
			_, _ = w.Write([]byte(repos))
		case strings.Contains(r.URL.Path, "/repos/skaphos/late-unknown/commits"):
			scanned = append(scanned, "late-unknown")
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			scanned = append(scanned, "sting")
			_, _ = w.Write([]byte(repoCommitsBody))
		case strings.Contains(r.URL.Path, "/repos/skaphos/unknown/commits"):
			scanned = append(scanned, "unknown")
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(r.URL.Path, "/repos/skaphos/skewed/commits"):
			scanned = append(scanned, "skewed")
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected path %q (dormant repos must not be scanned)", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat",
		Scope:  model.ScopeOrg,
		Org:    "skaphos",
		Since:  time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC),
		Until:  time.Date(2026, 5, 22, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 1 || res.Commits[0].SHA != "def456" {
		t.Fatalf("Count = %d, Commits = %+v, want the one in-window commit", res.Count, res.Commits)
	}
	if res.Truncated {
		t.Error("Truncated = true, want false: nothing gathered was cut short")
	}
	if strings.Join(scanned, ",") != "sting,unknown,skewed,late-unknown" {
		t.Errorf("scanned = %v, want [sting unknown skewed late-unknown]", scanned)
	}
	if len(res.Disclosures) != 1 || res.Disclosures[0].Kind != model.DisclosureDormantReposSkipped {
		t.Fatalf("Disclosures = %+v, want one %q", res.Disclosures, model.DisclosureDormantReposSkipped)
	}
	if !strings.Contains(res.Disclosures[0].Reason, "3 repositories") {
		t.Errorf("Reason = %q, want it to count the 3 unscanned repositories", res.Disclosures[0].Reason)
	}
}

// TestCollectScopeOrgScansDormantReposWhenIncludingPRs verifies that the
// pushed-at cutoff is off when open PR branches are scanned: commits on a PR
// from a fork never update the base repository's pushed_at, so a repository
// that looks dormant can still hold in-window PR evidence.
func TestCollectScopeOrgScansDormantReposWhenIncludingPRs(t *testing.T) {
	const repos = `[
		{"full_name":"skaphos/sting","pushed_at":"2026-05-21T12:00:00Z"},
		{"full_name":"skaphos/dormant","pushed_at":"2024-01-01T00:00:00Z"}
	]`
	var pulls []string
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/orgs/skaphos/repos"):
			_, _ = w.Write([]byte(repos))
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			parts := strings.Split(r.URL.Path, "/")
			pulls = append(pulls, parts[len(parts)-2])
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(r.URL.Path, "/commits"):
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	if _, err := c.Collect(context.Background(), model.Query{
		Author:              "octocat",
		Scope:               model.ScopeOrg,
		Org:                 "skaphos",
		IncludePullRequests: true,
		Since:               time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC),
		Until:               time.Date(2026, 5, 22, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if strings.Join(pulls, ",") != "sting,dormant" {
		t.Errorf("PR branches scanned in = %v, want [sting dormant]", pulls)
	}
}

// TestCollectScopeOrgScansRepeatedRepoOnce verifies that a repository listed on
// two pages is scanned once. With most-recently-pushed ordering, a push during
// the scan shifts every repository down one place, so the last entry of one
// page reappears as the first of the next; scanning it again would count its
// commits twice.
func TestCollectScopeOrgScansRepeatedRepoOnce(t *testing.T) {
	const page = `[{"full_name":"skaphos/sting","pushed_at":"2026-05-21T12:00:00Z"}]`
	scans := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/orgs/skaphos/repos"):
			if r.URL.Query().Get("page") != "2" {
				w.Header().Set("Link", `<https://api.github.test/orgs/skaphos/repos?page=2>; rel="next"`)
			}
			_, _ = w.Write([]byte(page))
		case strings.Contains(r.URL.Path, "/repos/skaphos/sting/commits"):
			scans++
			_, _ = w.Write([]byte(repoCommitsBody))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newTestClient(t, srv.URL, 50)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat",
		Scope:  model.ScopeOrg,
		Org:    "skaphos",
		Since:  time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC),
		Until:  time.Date(2026, 5, 22, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if scans != 1 {
		t.Errorf("repository scanned %d times, want 1", scans)
	}
	if res.Count != 1 {
		t.Errorf("Count = %d, want 1 (the repeated repository's commit counted once)", res.Count)
	}
}
