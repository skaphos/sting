// SPDX-License-Identifier: MIT
package ghrate

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skaphos/sting/internal/apibudget"
)

var epoch = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// fakeClock advances only when slept on, so no test really sleeps.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	sleeps  []time.Duration
	onSleep func()
}

func newFakeClock() *fakeClock { return &fakeClock{now: epoch} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	hook := c.onSleep
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}

func (c *fakeClock) slept() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// stub answers each request with the next scripted response and records the
// paths it was sent.
type stub struct {
	mu    sync.Mutex
	paths []string
	reply func(n int, req *http.Request) *http.Response
}

func (s *stub) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.paths = append(s.paths, req.URL.Path)
	n := len(s.paths)
	s.mu.Unlock()
	return s.reply(n, req), nil
}

func (s *stub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.paths)
}

func respond(status int, header map[string]string) *http.Response {
	h := http.Header{}
	for k, v := range header {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(`{}`))}
}

func unix(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func get(t *testing.T, rt http.RoundTripper, ctx context.Context, path string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example.test"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if resp != nil {
		t.Cleanup(func() { _ = resp.Body.Close() })
	}
	return resp, err
}

func TestRetriesAfterRetryAfter(t *testing.T) {
	clock := newFakeClock()
	s := &stub{reply: func(n int, _ *http.Request) *http.Response {
		if n == 1 {
			return respond(http.StatusForbidden, map[string]string{"Retry-After": "5"})
		}
		return respond(http.StatusOK, nil)
	}}
	rt := NewRegistry(clock).Governor("k").Transport(s, 0)
	resp, err := get(t, rt, context.Background(), "/search/issues")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp=%v err=%v, want the retried 200", resp, err)
	}
	if s.count() != 2 {
		t.Errorf("requests = %d, want 2", s.count())
	}
	if got := clock.slept(); len(got) != 1 || got[0] != 5*time.Second {
		t.Errorf("sleeps = %v, want [5s]", got)
	}
}

func TestWaitsForSearchResetBeforeSending(t *testing.T) {
	clock := newFakeClock()
	reset := epoch.Add(30 * time.Second)
	s := &stub{reply: func(_ int, req *http.Request) *http.Response {
		if strings.HasPrefix(req.URL.Path, "/search/") {
			return respond(http.StatusOK, map[string]string{
				"X-RateLimit-Resource": "search", "X-RateLimit-Remaining": "0",
				"X-RateLimit-Limit": "30", "X-RateLimit-Reset": unix(reset),
			})
		}
		return respond(http.StatusOK, map[string]string{
			"X-RateLimit-Resource": "core", "X-RateLimit-Remaining": "4000", "X-RateLimit-Reset": unix(epoch.Add(time.Hour)),
		})
	}}
	rt := NewRegistry(clock).Governor("k").Transport(s, 0)
	if _, err := get(t, rt, context.Background(), "/search/issues"); err != nil {
		t.Fatal(err)
	}
	// Core is metered separately: an exhausted search limit must not hold it.
	if _, err := get(t, rt, context.Background(), "/repos/acme/a/pulls"); err != nil {
		t.Fatal(err)
	}
	if got := clock.slept(); len(got) != 0 {
		t.Fatalf("core request waited on the search limit: %v", got)
	}
	if _, err := get(t, rt, context.Background(), "/search/issues"); err != nil {
		t.Fatal(err)
	}
	want := 30*time.Second + resetBuffer
	if got := clock.slept(); len(got) != 1 || got[0] != want {
		t.Errorf("sleeps = %v, want [%v] before the second search", got, want)
	}
	if s.count() != 3 {
		t.Errorf("requests = %d, want 3 (none wasted on a certain rejection)", s.count())
	}
}

func TestNoRetryBeyondBound(t *testing.T) {
	clock := newFakeClock()
	reset := epoch.Add(time.Hour)
	s := &stub{reply: func(int, *http.Request) *http.Response {
		return respond(http.StatusForbidden, map[string]string{
			"X-RateLimit-Resource": "core", "X-RateLimit-Remaining": "0",
			"X-RateLimit-Limit": "5000", "X-RateLimit-Reset": unix(reset),
		})
	}}
	rt := NewRegistry(clock).Governor("k").Transport(s, 0)
	resp, err := get(t, rt, context.Background(), "/repos/acme/a/commits")
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("resp=%v err=%v, want the provider's 403", resp, err)
	}
	if s.count() != 1 || len(clock.slept()) != 0 {
		t.Fatalf("requests=%d sleeps=%v, want one request and no wait", s.count(), clock.slept())
	}

	// The next request is answered without reaching the provider, carrying
	// the reset time so the caller's error can name it.
	resp, err = get(t, rt, context.Background(), "/repos/acme/b/commits")
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("resp=%v err=%v, want a refusal", resp, err)
	}
	if s.count() != 1 {
		t.Errorf("requests = %d, want the refusal not to be sent", s.count())
	}
	if got := resp.Header.Get("X-RateLimit-Reset"); got != unix(reset.Add(resetBuffer)) {
		t.Errorf("refusal reset = %q, want %q", got, unix(reset.Add(resetBuffer)))
	}
	if resp.Header.Get("X-RateLimit-Remaining") != "0" || resp.Header.Get("X-RateLimit-Limit") != "5000" ||
		resp.Header.Get("X-RateLimit-Resource") != "core" {
		t.Errorf("refusal headers = %v", resp.Header)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), reset.Add(resetBuffer).Format(time.RFC3339)) {
		t.Errorf("refusal body = %s, want the reset time", body)
	}

	// /rate_limit is free and is how a caller learns the state: never held.
	if _, err := get(t, rt, context.Background(), "/rate_limit"); err != nil || s.count() != 2 {
		t.Errorf("rate_limit held: err=%v requests=%d", err, s.count())
	}
}

func TestSecondaryLimitBeyondBoundRefusesAllResources(t *testing.T) {
	clock := newFakeClock()
	s := &stub{reply: func(int, *http.Request) *http.Response {
		return respond(http.StatusTooManyRequests, map[string]string{"Retry-After": "600"})
	}}
	rt := NewRegistry(clock).Governor("k").Transport(s, 0)
	if resp, _ := get(t, rt, context.Background(), "/search/issues"); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want the provider's 429", resp.StatusCode)
	}
	resp, err := get(t, rt, context.Background(), "/repos/acme/a")
	if err != nil || resp.StatusCode != http.StatusForbidden || resp.Header.Get("Retry-After") != "600" {
		t.Fatalf("resp=%v err=%v, want a refusal with Retry-After 600", resp, err)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "secondary-rate-limits") {
		t.Errorf("refusal body = %s, want the secondary-limit documentation_url", body)
	}
	if s.count() != 1 {
		t.Errorf("requests = %d, want 1", s.count())
	}
}

func TestContextCanceledDuringWait(t *testing.T) {
	clock := newFakeClock()
	ctx, cancel := context.WithCancel(context.Background())
	clock.onSleep = cancel
	s := &stub{reply: func(int, *http.Request) *http.Response {
		return respond(http.StatusForbidden, map[string]string{"Retry-After": "20"})
	}}
	rt := NewRegistry(clock).Governor("k").Transport(s, 0)
	_, err := get(t, rt, ctx, "/search/issues")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if s.count() != 1 {
		t.Errorf("requests = %d, want no retry after cancellation", s.count())
	}
}

func TestRetriesBoundedAndCountedAgainstBudget(t *testing.T) {
	throttled := func(int, *http.Request) *http.Response {
		return respond(http.StatusForbidden, map[string]string{"Retry-After": "1"})
	}

	t.Run("bounded", func(t *testing.T) {
		s := &stub{reply: throttled}
		rt := NewRegistry(newFakeClock()).Governor("k").Transport(s, 0)
		resp, err := get(t, rt, context.Background(), "/search/issues")
		if err != nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("resp=%v err=%v", resp, err)
		}
		if s.count() != 1+MaxRetries {
			t.Errorf("requests = %d, want %d", s.count(), 1+MaxRetries)
		}
	})

	t.Run("budget", func(t *testing.T) {
		s := &stub{reply: throttled}
		budget := apibudget.NewTransport(s, 2)
		rt := NewRegistry(newFakeClock()).Governor("k").Transport(budget, 0)
		_, err := get(t, rt, context.Background(), "/search/issues")
		if !errors.Is(err, apibudget.ErrBudgetExceeded) {
			t.Fatalf("err = %v, want the budget to stop the retries", err)
		}
		if budget.Consumed() != 2 || s.count() != 2 {
			t.Errorf("consumed=%d sent=%d, want both attempts counted", budget.Consumed(), s.count())
		}
	})
}

func TestPermissionDenialNotRetried(t *testing.T) {
	s := &stub{reply: func(int, *http.Request) *http.Response { return respond(http.StatusForbidden, nil) }}
	rt := NewRegistry(newFakeClock()).Governor("k").Transport(s, 0)
	if resp, err := get(t, rt, context.Background(), "/repos/acme/a"); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	if s.count() != 1 {
		t.Errorf("requests = %d, want 1", s.count())
	}
}

func TestPastResetBacksOffBriefly(t *testing.T) {
	clock := newFakeClock()
	s := &stub{reply: func(n int, _ *http.Request) *http.Response {
		if n == 1 {
			return respond(http.StatusForbidden, map[string]string{
				"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": unix(epoch.Add(-time.Minute)),
			})
		}
		return respond(http.StatusOK, nil)
	}}
	rt := NewRegistry(clock).Governor("k").Transport(s, 0)
	if resp, err := get(t, rt, context.Background(), "/repos/acme/a"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	if got := clock.slept(); len(got) != 1 || got[0] != minBackoff {
		t.Errorf("sleeps = %v, want [%v]", got, minBackoff)
	}
}

func TestRetryReplaysBody(t *testing.T) {
	var bodies []string
	s := &stub{reply: func(n int, req *http.Request) *http.Response {
		b, _ := io.ReadAll(req.Body)
		bodies = append(bodies, string(b))
		if n == 1 {
			return respond(http.StatusForbidden, map[string]string{"Retry-After": "1"})
		}
		return respond(http.StatusOK, nil)
	}}
	rt := NewRegistry(newFakeClock()).Governor("k").Transport(s, 0)
	req, err := http.NewRequest(http.MethodPost, "https://api.example.test/graphql", strings.NewReader("q"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()
	if len(bodies) != 2 || bodies[1] != "q" {
		t.Errorf("bodies = %q, want the body replayed", bodies)
	}
}

// blocking never answers until its request's context ends.
type blocking struct{}

func (blocking) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestAttemptTimeout(t *testing.T) {
	rt := NewRegistry(newFakeClock()).Governor("k").Transport(blocking{}, 10*time.Millisecond)
	if _, err := get(t, rt, context.Background(), "/repos/acme/a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the attempt timeout", err)
	}
}

func TestRegistrySharesGovernorPerKey(t *testing.T) {
	r := NewRegistry(nil)
	if first := r.Governor("a"); first != r.Governor("a") {
		t.Error("same key must share a governor")
	}
	if r.Governor("a") == r.Governor("b") {
		t.Error("different keys must not share a governor")
	}
	if d := Default(); d != Default() {
		t.Error("the default registry must be process-wide")
	}
}

func TestResourceFor(t *testing.T) {
	cases := map[string]string{
		"/search/issues":        "search",
		"/api/v3/search/issues": "search",
		"/search/code":          "code_search",
		"/graphql":              "graphql",
		"/api/graphql":          "graphql",
		"/repos/acme/search":    "core",
	}
	for path, want := range cases {
		if got, governed := resourceFor(path); got != want || !governed {
			t.Errorf("resourceFor(%q) = %q, %v; want %q", path, got, governed, want)
		}
	}
	if _, governed := resourceFor("/api/v3/rate_limit"); governed {
		t.Error("/rate_limit must not be governed")
	}
}

func TestRealClock(t *testing.T) {
	var c realClock
	if c.Now().IsZero() {
		t.Error("Now is zero")
	}
	if err := c.Sleep(context.Background(), time.Millisecond); err != nil {
		t.Errorf("Sleep = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("Sleep(canceled) = %v", err)
	}
}

// gate holds each request until the test answers it, so a test controls the
// order in which concurrent responses are observed. A request for a path
// with no answer channel fails, which is how a test notices a request that
// should never have been sent.
type gate struct {
	mu      sync.Mutex
	sent    []string
	arrived chan string
	answers map[string]chan *http.Response
}

func newGate(paths ...string) *gate {
	g := &gate{arrived: make(chan string, 16), answers: map[string]chan *http.Response{}}
	for _, p := range paths {
		g.answers[p] = make(chan *http.Response, 1)
	}
	return g
}

func (g *gate) RoundTrip(req *http.Request) (*http.Response, error) {
	g.mu.Lock()
	g.sent = append(g.sent, req.URL.Path)
	ch, ok := g.answers[req.URL.Path]
	g.mu.Unlock()
	if !ok {
		return nil, errors.New("unexpected request to " + req.URL.Path)
	}
	g.arrived <- req.URL.Path
	return <-ch, nil
}

func (g *gate) answer(path string, resp *http.Response) { g.answers[path] <- resp }

func (g *gate) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.sent)
}

// launch sends a request on its own goroutine and waits until it reaches the
// gate. The returned channel yields its error once the governor has observed
// its response.
func launch(t *testing.T, rt http.RoundTripper, g *gate, path string) <-chan error {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://api.example.test"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return launchReq(t, rt, g, req)
}

func launchReq(t *testing.T, rt http.RoundTripper, g *gate, req *http.Request) <-chan error {
	t.Helper()
	path := req.URL.Path
	done := make(chan error, 1)
	go func() {
		resp, err := rt.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	if got := <-g.arrived; got != path {
		t.Fatalf("arrived %q, want %q", got, path)
	}
	return done
}

func coreHeaders(remaining int, reset time.Time) map[string]string {
	return map[string]string{
		"X-RateLimit-Resource": "core", "X-RateLimit-Remaining": strconv.Itoa(remaining),
		"X-RateLimit-Limit": "5000", "X-RateLimit-Reset": unix(reset),
	}
}

func TestLateResponseCannotReopenWindow(t *testing.T) {
	reset := epoch.Add(time.Hour)
	g := newGate("/repos/acme/prime", "/repos/acme/a", "/repos/acme/b")
	rt := NewRegistry(newFakeClock()).Governor("k").Transport(g, 0)
	g.answer("/repos/acme/prime", respond(http.StatusOK, coreHeaders(2, reset)))
	if _, err := get(t, rt, context.Background(), "/repos/acme/prime"); err != nil {
		t.Fatal(err)
	}
	<-g.arrived

	a := launch(t, rt, g, "/repos/acme/a")
	b := launch(t, rt, g, "/repos/acme/b")
	// b was counted after a, so it reports less; its answer overtakes a's.
	g.answer("/repos/acme/b", respond(http.StatusOK, coreHeaders(0, reset)))
	if err := <-b; err != nil {
		t.Fatal(err)
	}
	g.answer("/repos/acme/a", respond(http.StatusOK, coreHeaders(1, reset)))
	if err := <-a; err != nil {
		t.Fatal(err)
	}

	resp, err := get(t, rt, context.Background(), "/repos/acme/c")
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("resp=%v err=%v, want a refusal: the late answer must not reopen the window", resp, err)
	}
	if g.count() != 3 {
		t.Errorf("requests = %d, want 3", g.count())
	}
}

func TestObservationKeepsInFlightReservations(t *testing.T) {
	clock := newFakeClock()
	reset := epoch.Add(time.Hour)
	g := newGate("/repos/acme/prime", "/repos/acme/a", "/repos/acme/b")
	rt := NewRegistry(clock).Governor("k").Transport(g, 0)
	g.answer("/repos/acme/prime", respond(http.StatusOK, coreHeaders(2, reset)))
	if _, err := get(t, rt, context.Background(), "/repos/acme/prime"); err != nil {
		t.Fatal(err)
	}
	<-g.arrived

	a := launch(t, rt, g, "/repos/acme/a")
	b := launch(t, rt, g, "/repos/acme/b")
	// a is answered before GitHub has counted b: one left, but b holds it.
	g.answer("/repos/acme/a", respond(http.StatusOK, coreHeaders(1, reset)))
	if err := <-a; err != nil {
		t.Fatal(err)
	}
	clock.onSleep = func() {
		clock.onSleep = nil
		g.answer("/repos/acme/b", respond(http.StatusOK, coreHeaders(0, reset)))
		if err := <-b; err != nil {
			t.Error(err)
		}
	}
	resp, err := get(t, rt, context.Background(), "/repos/acme/c")
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("resp=%v err=%v, want a refusal once b spends the last unit", resp, err)
	}
	if got := clock.slept(); len(got) != 1 || got[0] != minBackoff {
		t.Errorf("sleeps = %v, want one brief wait for b's answer", got)
	}
	if g.count() != 3 {
		t.Errorf("requests = %d, want 3: c must not be sent past the limit", g.count())
	}
}

func TestInFlightHoldIsBounded(t *testing.T) {
	clock := newFakeClock()
	reset := epoch.Add(time.Hour)
	g := newGate("/repos/acme/prime", "/repos/acme/a", "/repos/acme/c")
	rt := NewRegistry(clock).Governor("k").Transport(g, 0)
	g.answer("/repos/acme/prime", respond(http.StatusOK, coreHeaders(1, reset)))
	if _, err := get(t, rt, context.Background(), "/repos/acme/prime"); err != nil {
		t.Fatal(err)
	}
	<-g.arrived

	a := launch(t, rt, g, "/repos/acme/a")
	// a never answers while c waits: c is sent after the bounded rounds and
	// GitHub decides, rather than being refused on a guess.
	g.answer("/repos/acme/c", respond(http.StatusOK, coreHeaders(0, reset)))
	resp, err := get(t, rt, context.Background(), "/repos/acme/c")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp=%v err=%v, want c sent after waiting", resp, err)
	}
	if got := clock.slept(); len(got) != maxWaitRounds {
		t.Errorf("sleeps = %v, want %d brief waits", got, maxWaitRounds)
	}
	g.answer("/repos/acme/a", respond(http.StatusOK, coreHeaders(0, reset)))
	if err := <-a; err != nil {
		t.Fatal(err)
	}
}

func TestOlderWindowIgnored(t *testing.T) {
	clock := newFakeClock()
	g := newGate("/repos/acme/a", "/repos/acme/b", "/repos/acme/c")
	rt := NewRegistry(clock).Governor("k").Transport(g, 0)
	a := launch(t, rt, g, "/repos/acme/a")
	b := launch(t, rt, g, "/repos/acme/b")
	// The window rolled over between a and b; a's answer, from the old
	// window, arrives last.
	g.answer("/repos/acme/b", respond(http.StatusOK, coreHeaders(4999, epoch.Add(time.Hour))))
	if err := <-b; err != nil {
		t.Fatal(err)
	}
	g.answer("/repos/acme/a", respond(http.StatusOK, coreHeaders(0, epoch.Add(-time.Second))))
	if err := <-a; err != nil {
		t.Fatal(err)
	}
	g.answer("/repos/acme/c", respond(http.StatusOK, coreHeaders(4998, epoch.Add(time.Hour))))
	if resp, err := get(t, rt, context.Background(), "/repos/acme/c"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	if got := clock.slept(); len(got) != 0 {
		t.Errorf("sleeps = %v, want none: the old window's answer is stale", got)
	}
}

func TestBudgetRefusalReleasesReservation(t *testing.T) {
	reset := epoch.Add(time.Hour)
	s := &stub{reply: func(int, *http.Request) *http.Response {
		return respond(http.StatusOK, coreHeaders(1, reset))
	}}
	gov := NewRegistry(newFakeClock()).Governor("k")
	first := gov.Transport(apibudget.NewTransport(s, 1), 0)
	second := gov.Transport(apibudget.NewTransport(s, 10), 0)
	if _, err := get(t, first, context.Background(), "/repos/acme/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := get(t, first, context.Background(), "/repos/acme/b"); !errors.Is(err, apibudget.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want the first client's budget to refuse", err)
	}
	// The refused request never reached GitHub, so the last unit is still
	// there for a client with its own budget.
	resp, err := get(t, second, context.Background(), "/repos/acme/c")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp=%v err=%v, want the second client's request sent", resp, err)
	}
	if s.count() != 2 {
		t.Errorf("requests = %d, want 2", s.count())
	}
}

func TestCanceledBeforeSendReleasesReservation(t *testing.T) {
	s := &stub{reply: func(int, *http.Request) *http.Response {
		return respond(http.StatusOK, coreHeaders(1, epoch.Add(time.Hour)))
	}}
	rt := NewRegistry(newFakeClock()).Governor("k").Transport(s, 0)
	if _, err := get(t, rt, context.Background(), "/repos/acme/a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := get(t, rt, ctx, "/repos/acme/b"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if resp, err := get(t, rt, context.Background(), "/repos/acme/c"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp=%v err=%v, want the unit the canceled request held", resp, err)
	}
	if s.count() != 2 {
		t.Errorf("requests = %d, want 2: the canceled request is not sent", s.count())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestUncertainFailureStaysCharged(t *testing.T) {
	reset := epoch.Add(time.Hour)
	cases := map[string]func() (*http.Response, error){
		"network error":   func() (*http.Response, error) { return nil, errors.New("connection reset") },
		"no rate headers": func() (*http.Response, error) { return respond(http.StatusOK, nil), nil },
	}
	for name, second := range cases {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			sent := 0
			rt := NewRegistry(newFakeClock()).Governor("k").Transport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				mu.Lock()
				sent++
				n := sent
				mu.Unlock()
				if n == 2 {
					return second()
				}
				return respond(http.StatusOK, coreHeaders(1, reset)), nil
			}), 0)
			if _, err := get(t, rt, context.Background(), "/repos/acme/a"); err != nil {
				t.Fatal(err)
			}
			_, _ = get(t, rt, context.Background(), "/repos/acme/b")
			// b may have reached GitHub and spent the last unit: c is held.
			resp, err := get(t, rt, context.Background(), "/repos/acme/c")
			if err != nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("resp=%v err=%v, want a refusal", resp, err)
			}
			if sent != 2 {
				t.Errorf("requests = %d, want 2", sent)
			}
		})
	}
}

func TestCanceledRequestNotReportedAsRefusal(t *testing.T) {
	s := &stub{reply: func(int, *http.Request) *http.Response {
		return respond(http.StatusOK, coreHeaders(0, epoch.Add(time.Hour)))
	}}
	rt := NewRegistry(newFakeClock()).Governor("k").Transport(s, 0)
	if _, err := get(t, rt, context.Background(), "/repos/acme/a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp, err := get(t, rt, ctx, "/repos/acme/b")
	if !errors.Is(err, context.Canceled) || resp != nil {
		t.Fatalf("resp=%v err=%v, want context.Canceled rather than a rate-limit refusal", resp, err)
	}
	if s.count() != 1 {
		t.Errorf("requests = %d, want 1", s.count())
	}
}

func TestForcedSendRechecksHold(t *testing.T) {
	hour, soon := epoch.Add(time.Hour), epoch.Add(30*time.Second)
	cases := map[string]struct {
		reset time.Time
		last  *http.Response
		// alsoB keeps a second request in flight, so the quota stays only
		// speculatively held and the pause from a's answer is the sole
		// confirmed hold.
		alsoB bool
	}{
		"exhausted until reset": {hour, respond(http.StatusOK, coreHeaders(0, hour)), false},
		"secondary limit":       {hour, respond(http.StatusForbidden, map[string]string{"Retry-After": "600"}), false},
		// Confirmed holds shorter than MaxWait are not bypassed either: only
		// the speculative wait on in-flight answers is.
		"exhausted shortly":     {soon, respond(http.StatusOK, coreHeaders(0, soon)), false},
		"short secondary limit": {hour, respond(http.StatusForbidden, map[string]string{"Retry-After": "5"}), true},
	}
	for name, tc := range cases {
		last := tc.last
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			g := newGate("/repos/acme/prime", "/repos/acme/a", "/repos/acme/b")
			gov := NewRegistry(clock).Governor("k")
			rt := gov.Transport(g, 0)
			quota, sent := 1, 2
			if tc.alsoB {
				quota, sent = 2, 3
			}
			g.answer("/repos/acme/prime", respond(http.StatusOK, coreHeaders(quota, tc.reset)))
			if _, err := get(t, rt, context.Background(), "/repos/acme/prime"); err != nil {
				t.Fatal(err)
			}
			<-g.arrived
			var b <-chan error
			if tc.alsoB {
				b = launch(t, rt, g, "/repos/acme/b")
			}

			// a's body cannot be replayed, so a rate-limited answer is handed
			// back rather than retried; only c sleeps on the fake clock.
			req, err := http.NewRequest(http.MethodPost, "https://api.example.test/repos/acme/a",
				io.NopCloser(strings.NewReader("q")))
			if err != nil {
				t.Fatal(err)
			}
			a := launchReq(t, rt, g, req)
			// c waits behind a; during its last brief wait a's answer
			// confirms a hold, so c must be refused, not sent.
			sleeps := 0
			clock.onSleep = func() {
				sleeps++
				if sleeps == maxWaitRounds {
					g.answer("/repos/acme/a", last)
					if err := <-a; err != nil {
						t.Error(err)
					}
				}
			}
			resp, err := get(t, rt, context.Background(), "/repos/acme/c")
			if err != nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("resp=%v err=%v, want a refusal", resp, err)
			}
			if sleeps != maxWaitRounds {
				t.Errorf("sleeps = %d, want %d", sleeps, maxWaitRounds)
			}
			if g.count() != sent {
				t.Errorf("requests = %d, want %d: c must not be sent", g.count(), sent)
			}
			if b != nil {
				g.answer("/repos/acme/b", respond(http.StatusOK, coreHeaders(0, tc.reset)))
				if err := <-b; err != nil {
					t.Fatal(err)
				}
			}
			gov.mu.Lock()
			pending := gov.resources["core"].pending
			gov.mu.Unlock()
			if pending != 0 {
				t.Errorf("pending = %d, want 0: the refusal must hold no reservation", pending)
			}
		})
	}
}

func TestRetryAfterOnOtherStatusIsNotAPause(t *testing.T) {
	clock := newFakeClock()
	s := &stub{reply: func(n int, _ *http.Request) *http.Response {
		if n == 1 {
			return respond(http.StatusServiceUnavailable, map[string]string{"Retry-After": "120"})
		}
		return respond(http.StatusOK, nil)
	}}
	rt := NewRegistry(clock).Governor("k").Transport(s, 0)
	if resp, err := get(t, rt, context.Background(), "/repos/acme/a"); err != nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("resp=%v err=%v, want the provider's 503 handed back", resp, err)
	}
	for _, path := range []string{"/repos/acme/b", "/search/issues"} {
		if resp, err := get(t, rt, context.Background(), path); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: resp=%v err=%v, want it sent: a 503 is not a rate limit", path, resp, err)
		}
	}
	if s.count() != 3 || len(clock.slept()) != 0 {
		t.Errorf("requests=%d sleeps=%v, want 3 requests and no wait", s.count(), clock.slept())
	}
}

func TestBudgetStopBeforeWaiting(t *testing.T) {
	cases := map[string]time.Time{
		"short hold": epoch.Add(20 * time.Second),
		"long hold":  epoch.Add(time.Hour),
	}
	for name, reset := range cases {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			s := &stub{reply: func(int, *http.Request) *http.Response {
				return respond(http.StatusOK, coreHeaders(0, reset))
			}}
			budget := apibudget.NewTransport(s, 1)
			rt := NewRegistry(clock).Governor("k").Transport(budget, 0)
			if _, err := get(t, rt, context.Background(), "/repos/acme/a"); err != nil {
				t.Fatal(err)
			}
			resp, err := get(t, rt, context.Background(), "/repos/acme/b")
			if !errors.Is(err, apibudget.ErrBudgetExceeded) || resp != nil {
				t.Fatalf("resp=%v err=%v, want the budget stop, not a rate-limit wait or refusal", resp, err)
			}
			if got := clock.slept(); len(got) != 0 {
				t.Errorf("sleeps = %v, want none for a request the budget cannot pay for", got)
			}
			// An unmetered request is not stopped by the spent budget; it
			// still waits on the quota hold like any other.
			if name == "short hold" {
				resp, err := get(t, rt, apibudget.Unmetered(context.Background()), "/repos/acme/c")
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("unmetered: resp=%v err=%v, want it sent", resp, err)
				}
			}
		})
	}
}

// trackedBody records whether it was closed.
type trackedBody struct {
	io.Reader
	mu     sync.Mutex
	closed bool
}

func (b *trackedBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return nil
}

func (b *trackedBody) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func TestUnsentRequestBodyClosed(t *testing.T) {
	exhausted := func(int, *http.Request) *http.Response {
		return respond(http.StatusOK, coreHeaders(0, epoch.Add(time.Hour)))
	}
	cases := map[string]struct {
		ceiling int
		ctx     func() context.Context
	}{
		"refusal": {ctx: context.Background},
		"canceled": {ctx: func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}},
		"budget stop": {ceiling: 1, ctx: context.Background},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := &stub{reply: exhausted}
			rt := NewRegistry(newFakeClock()).Governor("k").Transport(apibudget.NewTransport(s, tc.ceiling), 0)
			if _, err := get(t, rt, context.Background(), "/repos/acme/a"); err != nil {
				t.Fatal(err)
			}
			body := &trackedBody{Reader: strings.NewReader("q")}
			req, err := http.NewRequestWithContext(tc.ctx(), http.MethodPost, "https://api.example.test/repos/acme/b", body)
			if err != nil {
				t.Fatal(err)
			}
			resp, _ := rt.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if s.count() != 1 {
				t.Fatalf("requests = %d, want b unsent", s.count())
			}
			if !body.isClosed() {
				t.Error("an unsent request's body must be closed")
			}
		})
	}
}
