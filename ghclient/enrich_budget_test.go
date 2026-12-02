// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/skaphos/sting/model"
)

// detailTransport serves one search page of n commits (sha0..sha{n-1}, in
// result order) and per-commit detail whose stats identify the commit, so a
// test can tell exactly which commits were enriched. filePages > 1 splits every
// commit's file list across that many detail pages. failDetail makes every
// detail request fail with a server error.
type detailTransport struct {
	n          int
	perPage    int
	filePages  int
	failDetail bool

	mu      sync.Mutex
	details int
}

func (d *detailTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	page := 1
	if v := req.URL.Query().Get("page"); v != "" {
		_, _ = fmt.Sscanf(v, "%d", &page)
	}

	status := http.StatusOK
	var body string
	switch p := req.URL.Path; {
	case strings.Contains(p, "search/commits"):
		start := (page - 1) * d.perPage
		end := min(start+d.perPage, d.n)
		var items []string
		for i := start; i < end; i++ {
			items = append(items, fmt.Sprintf(
				`{"sha":"sha%d","repository":{"full_name":"skaphos/sting"},`+
					`"commit":{"message":"m","author":{"name":"Octo","email":"octo@example.com","date":"2026-07-20T10:00:00Z"}}}`, i))
		}
		body = fmt.Sprintf(`{"total_count":%d,"incomplete_results":false,"items":[%s]}`,
			d.n, strings.Join(items, ","))
		if end < d.n {
			header.Set("Link", fmt.Sprintf(`<https://api.github.com/x?page=%d>; rel="next"`, page+1))
		}
	case strings.Contains(p, "/commits/"):
		d.mu.Lock()
		d.details++
		d.mu.Unlock()
		if d.failDetail {
			status = http.StatusInternalServerError
			body = `{"message":"boom"}`
			break
		}
		sha := path.Base(p)
		var idx int
		_, _ = fmt.Sscanf(sha, "sha%d", &idx)
		body = fmt.Sprintf(`{"sha":%q,"stats":{"additions":%d,"deletions":0,"total":%d},`+
			`"files":[{"filename":"%s-p%d.go","status":"modified"}]}`, sha, idx+1, idx+1, sha, page)
		if page < d.filePages {
			header.Set("Link", fmt.Sprintf(`<https://api.github.com/x?page=%d>; rel="next"`, page+1))
		}
	default:
		body = `{}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (d *detailTransport) detailRequests() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.details
}

// enrichedPrefix asserts commits[:k] carry their stats and commits[k:] none.
func enrichedPrefix(t *testing.T, commits []model.Commit, k int) {
	t.Helper()
	for i, cm := range commits {
		if want := fmt.Sprintf("sha%d", i); cm.SHA != want {
			t.Fatalf("Commits[%d].SHA = %q, want %q (order must be preserved)", i, cm.SHA, want)
		}
		enriched := cm.Additions != 0
		if i < k && (!enriched || cm.Additions != i+1) {
			t.Errorf("Commits[%d].Additions = %d, want %d (inside the enriched prefix)", i, cm.Additions, i+1)
		}
		if i >= k && enriched {
			t.Errorf("Commits[%d] was enriched past the first %d", i, k)
		}
	}
}

// commitDetailDisclosure returns the enrichment-partial disclosure, if any.
func commitDetailDisclosure(res model.Result) (model.Disclosure, bool) {
	for _, d := range res.Disclosures {
		if d.Kind == model.DisclosureEnrichmentPartial {
			return d, true
		}
	}
	return model.Disclosure{}, false
}

// TestEnrichDetailsTightBudgetIsDeterministic: with 100 commits and budget for
// only 30 detail requests, exactly the first 30 commits in result order are
// enriched, every run, and no request is issued that the ceiling would refuse.
func TestEnrichDetailsTightBudgetIsDeterministic(t *testing.T) {
	const (
		commits = 100
		perPage = 100
		ceiling = 1 + 30 // one search page, then thirty detail requests
	)
	for run := range 20 {
		tr := &detailTransport{n: commits, perPage: perPage}
		c := budgetedQueryClient(tr, perPage, ceiling)
		q := authorQuery(model.ScopeSearch)
		q.IncludeStats = true

		res, err := c.Collect(context.Background(), q)
		if err != nil {
			t.Fatalf("run %d: a budget stop must be a result, not an error: %v", run, err)
		}
		if res.Count != commits {
			t.Fatalf("run %d: Count = %d, want %d (no commit may be discarded)", run, res.Count, commits)
		}
		enrichedPrefix(t, res.Commits, 30)
		if got := tr.detailRequests(); got != 30 {
			t.Errorf("run %d: issued %d detail requests, want exactly 30", run, got)
		}
		if got := c.Cost().Consumed; got != ceiling {
			t.Errorf("run %d: consumed %d, want %d", run, got, ceiling)
		}
		if !res.Truncated {
			t.Errorf("run %d: Truncated = false on a budget-bounded enrichment", run)
		}
		if !hasDisclosure(res.Disclosures, model.DisclosureBudgetBounded) {
			t.Errorf("run %d: missing budget-bounded disclosure: %+v", run, res.Disclosures)
		}
		d, ok := commitDetailDisclosure(res)
		if !ok || !strings.Contains(d.Reason, "Detail fetched for 30 of 100 commits") {
			t.Errorf("run %d: enrichment disclosure = %+v, want detail fetched for 30 of 100", run, d)
		}
		if t.Failed() {
			return
		}
	}
}

// TestEnrichDetailsZeroRemainingBudget: discovery used the whole ceiling, so
// no detail request is dispatched and the result says none were enriched.
func TestEnrichDetailsZeroRemainingBudget(t *testing.T) {
	tr := &detailTransport{n: 10, perPage: 100}
	c := budgetedQueryClient(tr, 100, 1)
	q := authorQuery(model.ScopeSearch)
	q.IncludeStats = true

	res, err := c.Collect(context.Background(), q)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 10 {
		t.Fatalf("Count = %d, want 10", res.Count)
	}
	if got := tr.detailRequests(); got != 0 {
		t.Errorf("issued %d detail requests with no budget left, want 0", got)
	}
	enrichedPrefix(t, res.Commits, 0)
	if !res.Truncated || !hasDisclosure(res.Disclosures, model.DisclosureBudgetBounded) {
		t.Errorf("Truncated = %v, disclosures = %+v; want a budget-bounded result", res.Truncated, res.Disclosures)
	}
	if d, ok := commitDetailDisclosure(res); !ok || !strings.Contains(d.Reason, "Detail fetched for 0 of 10 commits") {
		t.Errorf("enrichment disclosure = %+v, want detail fetched for 0 of 10", d)
	}
}

// TestEnrichDetailsDiscoveryExhaustsBudget: the ceiling stops discovery itself,
// so enrichment never runs; the result must still say no detail was fetched.
func TestEnrichDetailsDiscoveryExhaustsBudget(t *testing.T) {
	tr := &detailTransport{n: 50, perPage: 10}
	c := budgetedQueryClient(tr, 10, 2)
	q := authorQuery(model.ScopeSearch)
	q.IncludeStats = true

	res, err := c.Collect(context.Background(), q)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Count != 20 {
		t.Fatalf("Count = %d, want the 20 commits from two search pages", res.Count)
	}
	if got := tr.detailRequests(); got != 0 {
		t.Errorf("issued %d detail requests, want 0", got)
	}
	if d, ok := commitDetailDisclosure(res); !ok || !strings.Contains(d.Reason, "Detail fetched for 0 of 20 commits") {
		t.Errorf("enrichment disclosure = %+v, want detail fetched for 0 of 20", d)
	}
}

// TestEnrichDetailsWithoutDetailHasNoEnrichmentDisclosure: a budget stop on a
// query that never asked for detail has nothing to disclose about enrichment.
func TestEnrichDetailsWithoutDetailHasNoEnrichmentDisclosure(t *testing.T) {
	tr := &detailTransport{n: 50, perPage: 10}
	c := budgetedQueryClient(tr, 10, 2)

	res, err := c.Collect(context.Background(), authorQuery(model.ScopeSearch))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if d, ok := commitDetailDisclosure(res); ok {
		t.Errorf("unexpected enrichment disclosure without a detail request: %+v", d)
	}
}

// TestEnrichDetailsUnlimitedBudget: max_requests = 0 disables the ceiling, so
// every commit is enriched and nothing is disclosed or truncated.
func TestEnrichDetailsUnlimitedBudget(t *testing.T) {
	const commits = 100
	tr := &detailTransport{n: commits, perPage: 100, filePages: 2}
	c := budgetedQueryClient(tr, 100, 0)
	q := authorQuery(model.ScopeSearch)
	q.IncludeFiles = true

	res, err := c.Collect(context.Background(), q)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	enrichedPrefix(t, res.Commits, commits)
	for i, cm := range res.Commits {
		if len(cm.Files) != 2 {
			t.Errorf("Commits[%d] has %d files, want both pages", i, len(cm.Files))
		}
	}
	if res.Truncated || len(res.Disclosures) != 0 {
		t.Errorf("Truncated = %v, disclosures = %+v; want a complete result", res.Truncated, res.Disclosures)
	}
	if got := tr.detailRequests(); got != 2*commits {
		t.Errorf("issued %d detail requests, want %d", got, 2*commits)
	}
}

// TestEnrichDetailsPaginatedFilesUnderBudget: each commit's files span two
// pages. The first pages are paid for up front; the second pages are fetched
// in result order until the ceiling, so the complete prefix is deterministic
// and the pages already fetched are kept.
func TestEnrichDetailsPaginatedFilesUnderBudget(t *testing.T) {
	const ceiling = 1 + 5 + 2 // search, five first pages, two second pages
	for run := range 20 {
		tr := &detailTransport{n: 5, perPage: 100, filePages: 2}
		c := budgetedQueryClient(tr, 100, ceiling)
		q := authorQuery(model.ScopeSearch)
		q.IncludeFiles = true

		res, err := c.Collect(context.Background(), q)
		if err != nil {
			t.Fatalf("run %d: Collect: %v", run, err)
		}
		enrichedPrefix(t, res.Commits, 5) // every commit has its first page
		for i, cm := range res.Commits {
			want := 1
			if i < 2 {
				want = 2
			}
			if len(cm.Files) != want {
				t.Errorf("run %d: Commits[%d] has %d files, want %d", run, i, len(cm.Files), want)
			}
		}
		if got := c.Cost().Consumed; got != ceiling {
			t.Errorf("run %d: consumed %d, want %d", run, got, ceiling)
		}
		if d, ok := commitDetailDisclosure(res); !ok || !strings.Contains(d.Reason, "Detail fetched for 2 of 5 commits") {
			t.Errorf("run %d: enrichment disclosure = %+v, want detail fetched for 2 of 5", run, d)
		}
		if t.Failed() {
			return
		}
	}
}

// TestEnrichDetailsNonBudgetErrorStillSurfaces: under a ceiling, a provider
// failure during enrichment is an error, not a budget stop.
func TestEnrichDetailsNonBudgetErrorStillSurfaces(t *testing.T) {
	tr := &detailTransport{n: 5, perPage: 100, failDetail: true}
	c := budgetedQueryClient(tr, 100, 50)
	q := authorQuery(model.ScopeSearch)
	q.IncludeStats = true

	res, err := c.Collect(context.Background(), q)
	if err == nil {
		t.Fatal("expected the detail failure to surface as an error")
	}
	if res.Count != 5 || !res.Truncated {
		t.Errorf("Count = %d, Truncated = %v; want the 5 commits kept and marked incomplete", res.Count, res.Truncated)
	}
	if hasDisclosure(res.Disclosures, model.DisclosureBudgetBounded) {
		t.Errorf("a provider failure must not be disclosed as a budget stop: %+v", res.Disclosures)
	}
}
