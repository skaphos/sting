// SPDX-License-Identifier: MIT
// Package ghrate coordinates GitHub rate limits across every client in the
// process. Each MCP tool call builds its own ghclient.Client, so a limit that
// one call learns about would otherwise be invisible to the calls running
// beside it: twelve parallel PR queries would all hit an exhausted search
// limit and fail, rather than one of them noticing and the rest waiting.
//
// The governor works at the HTTP transport layer and is driven by GitHub's own
// response headers (X-RateLimit-Resource, -Remaining, -Reset and Retry-After),
// not by hard-coded limits, so it behaves the same on GitHub Enterprise Server
// where the limits differ. Each resource (core, search, graphql, ...) is
// tracked separately because GitHub meters them separately: an exhausted
// search limit must not hold back core requests.
//
// Waiting is bounded. A wait up to MaxWait is cheaper than failing a query the
// caller would only re-issue; anything longer fails as before, and the provider
// error carries the reset time so the caller can schedule its own retry.
package ghrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skaphos/sting/internal/apibudget"
)

// MaxWait is the longest the governor sleeps for a rate limit before giving up
// and returning the rate-limit failure. It covers GitHub's search window (the
// search limit resets every minute) and short secondary-limit Retry-After
// values, while an exhausted hourly core limit still fails promptly.
const MaxWait = 60 * time.Second

// MaxRetries bounds how many times one request is re-sent after a rate-limited
// response. Each retry also passes through the request budget below the
// governor, so a budget can still stop a query that keeps being throttled.
const MaxRetries = 3

// minBackoff is the wait used when GitHub reports an exhausted limit whose
// reset time is already in the past (clock skew, or a reset that has just
// happened): retrying at once would only burn requests.
const minBackoff = time.Second

// resetBuffer is added to a primary-limit reset time. X-RateLimit-Reset has
// one-second resolution, and a request sent at the exact reset second can still
// be counted against the old window.
const resetBuffer = time.Second

// maxDrain bounds how much of a rate-limited response body is read before the
// connection is reused for the retry.
const maxDrain = 64 << 10

// Clock is the time source and sleeper. Tests inject a fake so no test really
// sleeps.
type Clock interface {
	Now() time.Time
	// Sleep blocks for d or until ctx is done, returning ctx.Err() in the
	// latter case.
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Registry hands out one Governor per key. The process-wide default is what
// lets independent clients coordinate.
type Registry struct {
	clock Clock
	mu    sync.Mutex
	govs  map[string]*Governor
}

var defaultRegistry = NewRegistry(nil)

// Default returns the process-wide registry.
func Default() *Registry { return defaultRegistry }

// NewRegistry builds a registry whose governors use clock; nil means the real
// clock.
func NewRegistry(clock Clock) *Registry {
	if clock == nil {
		clock = realClock{}
	}
	return &Registry{clock: clock, govs: map[string]*Governor{}}
}

// Governor returns the governor for key, creating it on first use. Callers key
// by API host and credential: GitHub meters each token separately, so two
// tokens against the same host must not throttle each other.
func (r *Registry) Governor(key string) *Governor {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.govs[key]
	if !ok {
		g = &Governor{clock: r.clock, resources: map[string]resourceState{}}
		r.govs[key] = g
	}
	return g
}

// Governor holds the rate-limit state shared by every client of one host and
// credential.
type Governor struct {
	clock Clock

	mu        sync.Mutex
	resources map[string]resourceState
	// pausedUntil is a secondary-limit pause (Retry-After). GitHub applies
	// secondary limits to the credential rather than to one resource, so it
	// holds back every request.
	pausedUntil time.Time
}

// resourceState is what the governor knows of one resource's quota.
//
// remaining is the lowest X-RateLimit-Remaining seen for the current window,
// which is identified by the raw X-RateLimit-Reset value. Within one window
// GitHub's count only falls, so the lowest value is the newest one: a response
// that was overtaken in flight and arrives late cannot reopen quota a newer
// response has already reported spent. A response for an older window is
// ignored outright.
//
// pending counts requests sent (or about to be) whose responses have not been
// observed yet. They will be charged, but may not be counted in remaining, so
// the quota a new request may take is remaining - pending. That errs low while
// responses are outstanding and corrects itself as each one is observed.
type resourceState struct {
	limit     int
	remaining int
	window    int64
	reset     time.Time
	pending   int
}

// reservation is one request's claim on a resource's quota, taken just before
// it is sent and released exactly once: when its response is observed, or
// when it fails without one.
type reservation struct {
	resource string
	window   int64
}

// outcome says how a reservation ended when no response headers settle it.
type outcome int

const (
	// refunded: the request certainly never reached GitHub (the budget
	// refused it, its body could not be built, or its context had ended), so
	// it was not charged.
	refunded outcome = iota
	// charged: the request may have reached GitHub (a network error, an
	// attempt timeout, or a response without rate headers), so it is counted
	// as spent. If it was not, the estimate stays one low until the window
	// resets, which can only hold requests back, never let extra ones through.
	charged
)

// hold describes why a request must wait before it may be sent.
type hold struct {
	wait      time.Duration
	secondary bool
	// speculative marks a hold that only waits for in-flight requests to be
	// answered: GitHub has not reported a limit, so it may be bypassed after
	// the bounded rounds. Every other hold is confirmed by GitHub's headers.
	speculative bool
	resource    string
	limit       int
	reset       time.Time
}

// reserve reports how long a request against resource must wait. When it may
// go now, it takes a reservation on the known remaining quota, so a burst of
// concurrent requests stops at the limit instead of all being sent and all
// failing.
func (g *Governor) reserve(resource string) (hold, reservation, bool) {
	now := g.clock.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.holdLocked(resource, now)
	if h.wait > 0 {
		return h, reservation{}, false
	}
	return h, g.takeLocked(resource), true
}

// take reserves quota for a request that has waited its bounded rounds and is
// sent despite a speculative hold. A confirmed hold (exhausted quota or a
// secondary-limit pause, possibly learned while it waited from an in-flight
// response) still refuses it, and no reservation is taken then.
func (g *Governor) take(resource string) (hold, reservation, bool) {
	now := g.clock.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.holdLocked(resource, now)
	if h.wait > 0 && !h.speculative {
		return h, reservation{}, false
	}
	return h, g.takeLocked(resource), true
}

// holdLocked reports how long a request against resource must wait now.
func (g *Governor) holdLocked(resource string, now time.Time) hold {
	h := hold{resource: resource}
	if g.pausedUntil.After(now) {
		h.wait, h.secondary = g.pausedUntil.Sub(now), true
	}
	st := g.resources[resource]
	if st.reset.After(now) {
		switch {
		case st.remaining <= 0:
			if d := st.reset.Sub(now); d > h.wait {
				h.wait, h.secondary = d, false
			}
			h.limit, h.reset = st.limit, st.reset
		case st.remaining <= st.pending:
			// The quota left is spoken for by requests still in flight. Their
			// answers settle whether any is really left, so wait briefly for
			// them rather than sending a request that may be rejected, or
			// refusing one that may yet succeed. A confirmed pause, if any,
			// is waited out first.
			if h.wait <= 0 {
				h.wait, h.speculative = min(minBackoff, st.reset.Sub(now)), true
			}
		}
	}
	return h
}

func (g *Governor) takeLocked(resource string) reservation {
	st := g.resources[resource]
	st.pending++
	g.resources[resource] = st
	return reservation{resource: resource, window: st.window}
}

// releaseLocked ends res without response headers to settle it.
func (g *Governor) releaseLocked(res reservation, how outcome) {
	st, ok := g.resources[res.resource]
	if !ok {
		return
	}
	if st.pending > 0 {
		st.pending--
	}
	if how == charged && st.window != 0 && st.window == res.window && st.remaining > 0 {
		st.remaining--
	}
	g.resources[res.resource] = st
}

// release ends a reservation whose request failed before any response.
func (g *Governor) release(res reservation, how outcome) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.releaseLocked(res, how)
}

// failed classifies an attempt error: a budget refusal is certain never to
// have been sent; anything else may have reached GitHub.
func failed(err error) outcome {
	if errors.Is(err, apibudget.ErrBudgetExceeded) {
		return refunded
	}
	return charged
}

// observe records the rate headers of res's response and releases res. It
// returns the resource the response was charged to, which GitHub names in
// X-RateLimit-Resource; the path-based guess is only a fallback for servers
// that omit the header.
func (g *Governor) observe(res reservation, resp *http.Response) string {
	h := resp.Header
	resource := res.resource
	if named := strings.ToLower(strings.TrimSpace(h.Get("X-RateLimit-Resource"))); named != "" {
		resource = named
	}
	now := g.clock.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	// Only a rate-limit rejection (403 or 429, the statuses go-github also
	// requires for its rate-limit errors) pauses the whole credential. A
	// Retry-After on anything else, such as a 503 during maintenance, is
	// about that response alone.
	if d, ok := retryAfter(h); ok && rateLimitStatus(resp.StatusCode) {
		if until := now.Add(d); until.After(g.pausedUntil) {
			g.pausedUntil = until
		}
	}
	remaining, haveRemaining := intHeader(h, "X-RateLimit-Remaining")
	reset, haveReset := intHeader(h, "X-RateLimit-Reset")
	if !haveRemaining || !haveReset {
		// A partial observation (a proxy that strips some headers) must not
		// erase what an earlier full one reported, but the request was
		// still charged.
		g.releaseLocked(res, charged)
		return resource
	}
	g.releaseLocked(res, refunded) // the headers below account for it
	limit, haveLimit := intHeader(h, "X-RateLimit-Limit")
	window := int64(reset)
	effective := time.Unix(window, 0).Add(resetBuffer)
	if remaining <= 0 && !effective.After(now) {
		effective = now.Add(minBackoff)
	}
	st := g.resources[resource]
	switch {
	case window < st.window:
		// An older window, answered after a newer one: stale.
		return resource
	case window == st.window:
		st.remaining = min(st.remaining, remaining)
		if effective.After(st.reset) {
			st.reset = effective
		}
		if haveLimit {
			st.limit = limit
		}
	default:
		st.window, st.remaining, st.reset, st.limit = window, remaining, effective, 0
		if haveLimit {
			st.limit = limit
		}
	}
	g.resources[resource] = st
	return resource
}

// Transport wraps next with the governor. attemptTimeout bounds each attempt
// (headers and body) on its own, replacing an http.Client-wide timeout, which
// would otherwise also cut short a legitimate rate-limit wait. next is where
// every attempt is dispatched, so a request budget installed there counts
// retries and can refuse them.
func (g *Governor) Transport(next http.RoundTripper, attemptTimeout time.Duration) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	return &transport{gov: g, next: next, attemptTimeout: attemptTimeout}
}

// Admitter is implemented by a transport below the governor that can refuse a
// request before dispatch, such as the request budget. Admit reports, without
// consuming anything, whether req would be refused; the governor asks before
// it waits, so a request that cannot be paid for fails at once with the
// refusal rather than waiting or being reported as rate limited.
type Admitter interface {
	Admit(req *http.Request) error
}

type transport struct {
	gov            *Governor
	next           http.RoundTripper
	attemptTimeout time.Duration
}

// RoundTrip implements http.RoundTripper.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	resource, governed := resourceFor(req.URL.Path)
	if !governed {
		return t.attempt(req, req.Body)
	}
	for retry := 0; ; retry++ {
		// unsent ends the request before this attempt is dispatched. Until
		// the first dispatch the original body is still this transport's to
		// close, as the RoundTripper contract requires; after it, the lower
		// transport has taken it.
		unsent := func(resp *http.Response, err error) (*http.Response, error) {
			if retry == 0 && req.Body != nil {
				_ = req.Body.Close()
			}
			return resp, err
		}
		// A request already given up on reports its own cancellation, and
		// one its budget can no longer pay for reports the budget stop,
		// rather than waiting for or being refused on a hold.
		if err := req.Context().Err(); err != nil {
			return unsent(nil, err)
		}
		if a, ok := t.next.(Admitter); ok {
			if err := a.Admit(req); err != nil {
				return unsent(nil, err)
			}
		}
		res, resp, err := t.awaitTurn(req, resource)
		if resp != nil || err != nil {
			return unsent(resp, err)
		}
		if err := req.Context().Err(); err != nil {
			t.gov.release(res, refunded)
			return unsent(nil, err)
		}
		body, err := attemptBody(req, retry)
		if err != nil {
			t.gov.release(res, refunded)
			return nil, err
		}
		resp, err = t.attempt(req, body)
		if err != nil {
			t.gov.release(res, failed(err))
			return nil, err
		}
		resource = t.gov.observe(res, resp)
		if !rateLimited(resp) || retry >= MaxRetries || !replayable(req) {
			return resp, nil
		}
		// Retry only when the response says how long to wait and that wait is
		// short; otherwise hand the real response back so its headers reach
		// the caller's error.
		_, hasRetryAfter := retryAfter(resp.Header)
		_, hasReset := intHeader(resp.Header, "X-RateLimit-Reset")
		if (!hasRetryAfter && !hasReset) || t.gov.peek(resource) > MaxWait {
			return resp, nil
		}
		drain(resp)
	}
}

// maxWaitRounds bounds how many consecutive holds one request sits through
// before it is sent despite a speculative hold (waiting on in-flight
// answers). A hold can be renewed while a request waits (other requests spend
// the fresh window first); after a few rounds GitHub's own answer is better
// than waiting on. A hold GitHub has confirmed still refuses it.
const maxWaitRounds = MaxRetries + 1

// awaitTurn blocks until req may be sent. It returns a refusal response when
// the hold is longer than MaxWait, and the context error when the caller gives
// up while waiting; both nil means send now, under the returned reservation,
// which the caller must release or settle with observe.
func (t *transport) awaitTurn(req *http.Request, resource string) (reservation, *http.Response, error) {
	for range maxWaitRounds {
		h, res, ok := t.gov.reserve(resource)
		if ok {
			return res, nil, nil
		}
		if h.wait > MaxWait {
			return reservation{}, refusal(req, h), nil
		}
		if err := t.gov.clock.Sleep(req.Context(), h.wait); err != nil {
			return reservation{}, nil, err
		}
	}
	h, res, ok := t.gov.take(resource)
	if !ok {
		return reservation{}, refusal(req, h), nil
	}
	return res, nil, nil
}

// peek reports the current hold for resource without reserving quota.
func (g *Governor) peek(resource string) time.Duration {
	now := g.clock.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	var wait time.Duration
	if g.pausedUntil.After(now) {
		wait = g.pausedUntil.Sub(now)
	}
	if st, ok := g.resources[resource]; ok && st.remaining <= 0 && st.reset.After(now) {
		wait = max(wait, st.reset.Sub(now))
	}
	return wait
}

// attempt dispatches one try under its own timeout. The timeout's context
// lives until the response body is closed, so a slow body read is bounded too.
func (t *transport) attempt(req *http.Request, body io.ReadCloser) (*http.Response, error) {
	ctx, cancel := req.Context(), context.CancelFunc(func() {})
	if t.attemptTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, t.attemptTimeout)
	}
	out := req.Clone(ctx)
	out.Body = body
	resp, err := t.next.RoundTrip(out)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.Body == nil {
		cancel()
		return resp, nil
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// attemptBody returns the body for attempt number retry: the original on the
// first, a fresh copy on later ones.
func attemptBody(req *http.Request, retry int) (io.ReadCloser, error) {
	if retry == 0 || req.Body == nil || req.Body == http.NoBody {
		return req.Body, nil
	}
	return req.GetBody()
}

// replayable reports whether req can be sent again: it has no body, or one
// the standard library can recreate.
func replayable(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrain))
	_ = resp.Body.Close()
}

// rateLimited reports whether resp is a GitHub rate-limit rejection: a 403 or
// 429 carrying either a Retry-After (secondary limit) or an exhausted
// X-RateLimit-Remaining (primary limit). A 403 without those signals is a
// permission denial and is returned untouched.
func rateLimited(resp *http.Response) bool {
	if !rateLimitStatus(resp.StatusCode) {
		return false
	}
	if _, ok := retryAfter(resp.Header); ok {
		return true
	}
	return resp.Header.Get("X-RateLimit-Remaining") == "0"
}

func rateLimitStatus(code int) bool {
	return code == http.StatusForbidden || code == http.StatusTooManyRequests
}

// resourceFor guesses the rate-limit resource a request will be charged to, so
// a request can wait on known exhaustion before it is sent. The response's
// X-RateLimit-Resource header is authoritative once it arrives. The
// GitHub Enterprise Server API prefix is stripped first. /rate_limit is not
// governed: GitHub does not charge it, and it is how a caller learns the state.
func resourceFor(path string) (string, bool) {
	p := strings.TrimPrefix(path, "/api/v3")
	switch {
	case p == "/rate_limit":
		return "", false
	case strings.HasPrefix(p, "/search/code"):
		return "code_search", true
	case strings.HasPrefix(p, "/search/"):
		return "search", true
	case p == "/graphql" || path == "/api/graphql":
		return "graphql", true
	}
	return "core", true
}

// refusal answers a request that would certainly be rejected without sending
// it, in the shape GitHub itself uses, so go-github produces its usual typed
// rate-limit error carrying the reset time or Retry-After.
func refusal(req *http.Request, h hold) *http.Response {
	header := http.Header{}
	header.Set("Content-Type", "application/json; charset=utf-8")
	var msg, doc string
	if h.secondary {
		header.Set("Retry-After", strconv.FormatInt(int64(math.Ceil(h.wait.Seconds())), 10))
		msg = fmt.Sprintf("secondary rate limit in effect for %s; not sent", h.wait.Round(time.Second))
		doc = "https://docs.github.com/rest/using-the-rest-api/rate-limits-for-the-rest-api#about-secondary-rate-limits"
	} else {
		header.Set("X-RateLimit-Remaining", "0")
		header.Set("X-RateLimit-Reset", strconv.FormatInt(h.reset.Unix(), 10))
		header.Set("X-RateLimit-Resource", h.resource)
		if h.limit > 0 {
			header.Set("X-RateLimit-Limit", strconv.Itoa(h.limit))
		}
		msg = fmt.Sprintf("API rate limit for the %s resource exhausted until %s; not sent",
			h.resource, h.reset.UTC().Format(time.RFC3339))
		doc = "https://docs.github.com/rest/using-the-rest-api/rate-limits-for-the-rest-api"
	}
	body := fmt.Sprintf("{%q:%q,%q:%q}", "message", msg, "documentation_url", doc)
	return &http.Response{
		Status:        "403 Forbidden",
		StatusCode:    http.StatusForbidden,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// retryAfter parses Retry-After as delay-seconds, the form GitHub sends.
func retryAfter(h http.Header) (time.Duration, bool) {
	n, ok := intHeader(h, "Retry-After")
	if !ok || n < 0 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

func intHeader(h http.Header, key string) (int, bool) {
	raw := strings.TrimSpace(h.Get(key))
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return n, true
}
