// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/skaphos/sting/internal/ghrate"
)

// stepClock advances only when slept on, so rate-limit tests never sleep.
type stepClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

func (c *stepClock) slept() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sleeps)
}

// TestClientsShareRateState is the concurrent-tool-call case: one client
// learns the search limit is spent, and a second client for the same host and
// credential waits for the reset instead of sending a request that would fail.
// A different credential has its own quota and is not held.
func TestClientsShareRateState(t *testing.T) {
	clock := &stepClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	var mu sync.Mutex
	searches := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		searches++
		mu.Unlock()
		w.Header().Set("X-RateLimit-Resource", "search")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(clock.Now().Add(20*time.Second).Unix(), 10))
		_, _ = w.Write([]byte(`{"total_count":0,"items":[]}`))
	}))
	defer srv.Close()

	reg := ghrate.NewRegistry(clock)
	search := func(token string) {
		t.Helper()
		c, err := New(token, srv.URL+"/", 100, withRateRegistry(reg))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.gh.Search.Issues(context.Background(), "is:pr", nil); err != nil {
			t.Fatalf("search: %v", err)
		}
	}

	search("token-a")
	if clock.slept() != 0 {
		t.Fatal("first search waited")
	}
	search("token-a")
	if clock.slept() != 1 {
		t.Fatalf("second client did not wait for the shared search reset (sleeps=%d)", clock.slept())
	}
	search("token-b")
	if clock.slept() != 1 {
		t.Error("a different credential waited on another token's quota")
	}
	if searches != 3 {
		t.Errorf("searches = %d, want 3", searches)
	}
}

// TestRateLimitBeyondBoundNamesReset checks the end of the line: a search
// limit that resets too far ahead to wait for fails the PR stream, and the
// reason carries the concrete reset time instead of a vague "retry later".
func TestRateLimitBeyondBoundNamesReset(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Resource", "search")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	defer srv.Close()

	c, err := New("tok", srv.URL+"/", 100, withRateRegistry(ghrate.NewRegistry(nil)))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.gh.Search.Issues(context.Background(), "is:pr", nil)
	if err == nil {
		t.Fatal("want the rate limit to fail the call")
	}
	want := "GitHub search rate limit; retry after " + reset.Format(time.RFC3339)
	if got := prErrorReason(err); got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

func TestRateLimitReasonText(t *testing.T) {
	reset := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
	ninety := 90 * time.Second
	header := func(k, v string) http.Header { h := http.Header{}; h.Set(k, v); return h }
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"primary", &github.RateLimitError{Rate: github.Rate{Reset: github.Timestamp{Time: reset}, Resource: "search"}},
			"GitHub search rate limit; retry after 2026-06-01T13:00:00Z"},
		{"primary without reset", &github.RateLimitError{}, "GitHub rate limit; retry after the provider reset"},
		{"secondary", &github.AbuseRateLimitError{RetryAfter: &ninety}, "GitHub rate limit; retry after 1m30s"},
		{"untyped retry-after", &github.ErrorResponse{Response: &http.Response{StatusCode: 403, Header: header("Retry-After", "30")}},
			"GitHub rate limit; retry after 30s"},
		{"untyped untimed", &github.ErrorResponse{Response: &http.Response{StatusCode: 403, Header: http.Header{}}, Message: "rate limit"},
			"GitHub rate limit; retry later"},
	}
	for _, tc := range cases {
		if got := prErrorReason(tc.err); got != tc.want {
			t.Errorf("%s: reason = %q, want %q", tc.name, got, tc.want)
		}
	}

	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "0")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
	if got := rateLimitRetry(&github.ErrorResponse{Response: &http.Response{Header: h}}); got != "retry after 2026-06-01T13:00:00Z" {
		t.Errorf("untyped primary = %q", got)
	}

	if got := apiError("search", &github.AbuseRateLimitError{Response: limitResponse(), RetryAfter: &ninety}).Error(); !strings.Contains(got, "retry after 1m30s") {
		t.Errorf("apiError(secondary) = %q, want the wait", got)
	}
	if got := apiError("search", &github.RateLimitError{Response: limitResponse(), Rate: github.Rate{Reset: github.Timestamp{Time: reset}, Resource: "search"}}).Error(); !strings.Contains(got, "github search rate limit exceeded (resets 2026-06-01T13:00:00Z)") {
		t.Errorf("apiError(primary) = %q", got)
	}
}

func TestRateKey(t *testing.T) {
	if rateKey("", "t") != rateKey("https://api.github.com/", "t") {
		t.Error("default host must key like the explicit public API")
	}
	if rateKey("https://ghe.example.test/api/v3/", "t") == rateKey("", "t") {
		t.Error("different hosts must not share state")
	}
	if rateKey("", "a") == rateKey("", "b") {
		t.Error("different tokens must not share state")
	}
	if strings.Contains(rateKey("", "secret-token"), "secret-token") {
		t.Error("key must not hold the token")
	}
}
