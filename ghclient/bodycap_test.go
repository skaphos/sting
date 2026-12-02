// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

const capTestCommits = `[
	{"sha":"aaa111","html_url":"https://example.com/c/aaa111","author":{"login":"octocat"},
	 "commit":{"message":"first","author":{"name":"Octo","email":"octo@example.com","date":"2026-07-20T10:00:00Z"}}}
]`

// TestOversizedResponseStopsWithCapErrorAndKeepsEvidence covers the body cap
// end to end: a provider that serves an oversized body for one repository
// yields a clear error naming the cap, while the commits already gathered from
// the earlier repository are returned rather than discarded.
func TestOversizedResponseStopsWithCapErrorAndKeepsEvidence(t *testing.T) {
	shrinkResponseCap(t, 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/repos/acme/huge/") {
			// Valid JSON, just far larger than the cap.
			_, _ = w.Write([]byte(`[{"sha":"` + strings.Repeat("f", 8192) + `"}]`))
			return
		}
		_, _ = w.Write([]byte(capTestCommits))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, 100)
	res, err := c.Collect(context.Background(), model.Query{
		Author: "octocat", Scope: model.ScopeRepos, Repos: []string{"acme/small", "acme/huge"},
		Since: time.Date(2026, 7, 18, 0, 0, 0, 0, time.UTC), Until: time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC),
	})
	if !errors.Is(err, httpcap.ErrResponseTooLarge) {
		t.Fatalf("err = %v, want the response size cap error", err)
	}
	if !strings.Contains(err.Error(), "4096-byte response size cap") {
		t.Errorf("error does not identify the cap: %v", err)
	}
	if res.Count != 1 || len(res.Commits) != 1 || res.Commits[0].SHA != "aaa111" {
		t.Fatalf("partial evidence lost: %+v", res.Commits)
	}
	if !res.Truncated {
		t.Error("Truncated = false on a result stopped by the cap")
	}
}

// TestResponseCapLeavesNormalResponsesAlone pins that the cap is invisible to
// ordinary responses, metered or not.
func TestResponseCapLeavesNormalResponsesAlone(t *testing.T) {
	shrinkResponseCap(t, int64(len(capTestCommits)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(capTestCommits))
	}))
	defer srv.Close()

	for _, opts := range [][]Option{nil, {WithRequestBudget(10)}} {
		c, err := New("", srv.URL+"/", 100, opts...)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.Collect(context.Background(), model.Query{
			Author: "octocat", Scope: model.ScopeRepos, Repos: []string{"acme/small"},
			Since: time.Date(2026, 7, 18, 0, 0, 0, 0, time.UTC), Until: time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC),
		})
		if err != nil || res.Count != 1 || res.Truncated {
			t.Fatalf("opts=%d: res=%+v err=%v; want one clean commit", len(opts), res, err)
		}
	}
}

// TestPRErrorReasonNamesResponseCap keeps the sanitized PR failure text
// attributable when the cap is the cause.
func TestPRErrorReasonNamesResponseCap(t *testing.T) {
	got := prErrorReason(&httpcap.TooLargeError{Limit: maxResponseBytes, URL: "https://api.example.com/x"})
	if !strings.Contains(got, "response size cap") {
		t.Fatalf("prErrorReason = %q, want the response size cap named", got)
	}
}
