// SPDX-License-Identifier: MIT
package ghclient

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/skaphos/sting/internal/ghrate"
)

// withRateRegistry draws the client's rate governor from r instead of the
// process-wide registry. It is unexported: production clients must share the
// default so concurrent tool calls coordinate; tests use it for isolation and
// an injected clock.
func withRateRegistry(r *ghrate.Registry) Option {
	return func(c *Client) { c.rates = r }
}

// rateKey identifies the rate-limit state a client shares: one API host and
// one credential. GitHub meters each token separately, so two tokens against
// the same host must not wait on each other. The token is hashed so the
// registry never holds it in a readable form.
func rateKey(baseURL, token string) string {
	host := "api.github.com"
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		host = strings.ToLower(u.Host)
	}
	sum := sha256.Sum256([]byte(token))
	return host + "#" + hex.EncodeToString(sum[:8])
}

// rateLimitRetry says when a rate-limited request may be retried — the reset
// time of an exhausted limit, or the wait a secondary limit asked for — or ""
// when err carries no timing. Without it a caller cannot tell a one-minute
// search window from an hour-long core reset.
func rateLimitRetry(err error) string {
	var rl *github.RateLimitError
	if errors.As(err, &rl) && !rl.Rate.Reset.IsZero() {
		return "retry after " + rl.Rate.Reset.UTC().Format(time.RFC3339)
	}
	var ab *github.AbuseRateLimitError
	if errors.As(err, &ab) && ab.RetryAfter != nil {
		return "retry after " + retryWait(*ab.RetryAfter)
	}
	var er *github.ErrorResponse
	if errors.As(err, &er) && er.Response != nil {
		h := er.Response.Header
		if n, convErr := strconv.Atoi(h.Get("Retry-After")); convErr == nil && n >= 0 {
			return "retry after " + retryWait(time.Duration(n)*time.Second)
		}
		if h.Get("X-RateLimit-Remaining") == "0" {
			if n, convErr := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); convErr == nil && n > 0 {
				return "retry after " + time.Unix(n, 0).UTC().Format(time.RFC3339)
			}
		}
	}
	return ""
}

func retryWait(d time.Duration) string {
	return max(d, 0).Round(time.Second).String()
}

// rateLimitResource names the limit that was hit ("search", "core") when the
// provider said, so the message distinguishes the per-minute search limit from
// the hourly core one.
func rateLimitResource(err error) string {
	var rl *github.RateLimitError
	if errors.As(err, &rl) && rl.Rate.Resource != "" {
		return rl.Rate.Resource + " "
	}
	return ""
}
