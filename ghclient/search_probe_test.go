// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skaphos/sting/model"
)

// TestSearchTruncationFromTotalCount proves truncation is decided from the
// search response's total count rather than by fetching a probe commit: when
// max_commits equals the page size, the first response already answers whether
// more commits exist, so no second (scarce) search request is spent.
func TestSearchTruncationFromTotalCount(t *testing.T) {
	const pageSize = 3
	for _, tc := range []struct {
		name          string
		total         int
		wantCount     int
		wantTruncated bool
	}{
		{name: "fewer than cap", total: 2, wantCount: 2, wantTruncated: false},
		{name: "exact fit", total: 3, wantCount: 3, wantTruncated: false},
		{name: "one over", total: 4, wantCount: 3, wantTruncated: true},
		{name: "well over", total: 40, wantCount: 3, wantTruncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var items []string
				for i := range min(pageSize, tc.total) {
					items = append(items, fmt.Sprintf(`{"sha":"sha%d","repository":{"full_name":"o/r"}}`, i))
				}
				// No Link header: truncation must come from total_count alone.
				fmt.Fprintf(w, `{"total_count":%d,"items":[%s]}`, tc.total, strings.Join(items, ","))
			}))
			defer srv.Close()

			c := newTestClient(t, srv.URL, pageSize)
			res, err := c.Collect(context.Background(), model.Query{
				Author:     "octocat",
				Scope:      model.ScopeSearch,
				MaxCommits: pageSize,
			})
			if err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("search requests = %d, want 1", got)
			}
			if res.Count != tc.wantCount {
				t.Errorf("Count = %d, want %d", res.Count, tc.wantCount)
			}
			if res.Truncated != tc.wantTruncated {
				t.Errorf("Truncated = %v, want %v", res.Truncated, tc.wantTruncated)
			}
		})
	}
}

// TestSearchTruncationWithoutTotalCount covers responses that omit total_count:
// commits cut from the final page by the cap, and a cap reached with a next
// page, must still report truncation, while an exact fit on a final page must
// not.
func TestSearchTruncationWithoutTotalCount(t *testing.T) {
	const pageSize = 100
	for _, tc := range []struct {
		name          string
		maxCommits    int
		items         int
		next          bool
		wantCount     int
		wantTruncated bool
	}{
		{name: "cap midway through final page", maxCommits: 50, items: 100, wantCount: 50, wantTruncated: true},
		{name: "one cut from final page", maxCommits: 99, items: 100, wantCount: 99, wantTruncated: true},
		{name: "exact fit on final page", maxCommits: 100, items: 100, wantCount: 100, wantTruncated: false},
		{name: "fewer than cap", maxCommits: 150, items: 40, wantCount: 40, wantTruncated: false},
		{name: "exact fit with next page", maxCommits: 100, items: 100, next: true, wantCount: 100, wantTruncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var items []string
				for i := range tc.items {
					items = append(items, fmt.Sprintf(`{"sha":"sha%d","repository":{"full_name":"o/r"}}`, i))
				}
				if tc.next {
					w.Header().Set("Link", fmt.Sprintf(`<http://%s/search/commits?page=2>; rel="next"`, r.Host))
				}
				// total_count deliberately absent.
				fmt.Fprintf(w, `{"items":[%s]}`, strings.Join(items, ","))
			}))
			defer srv.Close()

			c := newTestClient(t, srv.URL, pageSize)
			res, err := c.Collect(context.Background(), model.Query{
				Author:     "octocat",
				Scope:      model.ScopeSearch,
				MaxCommits: tc.maxCommits,
			})
			if err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("search requests = %d, want 1", got)
			}
			if res.Count != tc.wantCount {
				t.Errorf("Count = %d, want %d", res.Count, tc.wantCount)
			}
			if res.Truncated != tc.wantTruncated {
				t.Errorf("Truncated = %v, want %v", res.Truncated, tc.wantTruncated)
			}
		})
	}
}
