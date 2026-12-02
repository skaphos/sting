// SPDX-License-Identifier: MIT
package gitlabclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/skaphos/sting/internal/httpcap"
	"github.com/skaphos/sting/model"
)

// shrinkResponseCap lowers the client's response body cap for one test so an
// oversized body can be served without tens of megabytes. Not parallel-safe:
// callers must not call t.Parallel.
func shrinkResponseCap(t *testing.T, limit int64) {
	t.Helper()
	orig := maxResponseBytes
	maxResponseBytes = limit
	t.Cleanup(func() { maxResponseBytes = orig })
}

// oversizedDiff is a well-formed diff list far larger than the test cap, the
// shape a pathologically large commit would produce.
var oversizedDiff = `[{"old_path":"big.txt","new_path":"big.txt","diff":"` + strings.Repeat("+x\\n", 4096) + `"}]`

func TestOversizedRepoResponseKeepsEarlierRepo(t *testing.T) {
	shrinkResponseCap(t, 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.EscapedPath(), "projects/acme%2Fhuge") {
			_, _ = w.Write([]byte(`[{"id":"` + strings.Repeat("f", 8192) + `"}]`))
			return
		}
		_, _ = w.Write([]byte(gitlabCommitsBody))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 100)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat", Scope: model.ScopeRepos, Repos: []string{"acme/small", "acme/huge"},
	})
	if !errors.Is(err, httpcap.ErrResponseTooLarge) {
		t.Fatalf("err = %v, want the response size cap error", err)
	}
	if !strings.Contains(err.Error(), "4096-byte response size cap") {
		t.Errorf("error does not identify the cap: %v", err)
	}
	if res.Count != 1 || res.Commits[0].Repo != "acme/small" || !res.Truncated {
		t.Fatalf("partial result = %+v, want the earlier repository retained and Truncated", res)
	}
}

// TestOversizedDiffIsRejectedBeforeDecode is the max_diff_bytes gap: the
// per-commit patch cap only trims after a full decode, so the transport cap is
// what stops a huge diff from being held in memory.
func TestOversizedDiffIsRejectedBeforeDecode(t *testing.T) {
	shrinkResponseCap(t, 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/diff") {
			_, _ = w.Write([]byte(oversizedDiff))
			return
		}
		_, _ = w.Write([]byte(gitlabCommitsBody))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 100)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat", Scope: model.ScopeRepos, Repos: []string{"acme/small"},
		IncludeDiffs: true, MaxDiffBytes: 100,
	})
	if !errors.Is(err, httpcap.ErrResponseTooLarge) {
		t.Fatalf("err = %v, want the response size cap error", err)
	}
	if res.Count != 1 || res.Commits[0].SHA != "abc123" || !res.Truncated {
		t.Fatalf("partial result = %+v, want the listed commit retained and Truncated", res)
	}
}

func TestResponseCapLeavesNormalResponsesAlone(t *testing.T) {
	shrinkResponseCap(t, int64(len(gitlabCommitsBody)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(gitlabCommitsBody))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 100)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat", Scope: model.ScopeRepos, Repos: []string{"acme/small"},
	})
	if err != nil || res.Count != 1 || res.Truncated {
		t.Fatalf("res=%+v err=%v; want one clean commit", res, err)
	}
}
