// SPDX-License-Identifier: MIT
// Package httpcap bounds how many bytes a provider response body may deliver.
//
// Provider clients decode whole response bodies into memory (go-github does so
// internally, and the GitLab client streams into json.Decoder), and per-commit
// caps such as max_diff_bytes are only applied after that decode. A
// misbehaving or hostile API host, or a pathologically large diff, could
// otherwise exhaust memory. Enforcing the cap at the transport keeps every
// provider path covered without touching one of them, the same way
// apibudget meters requests.
package httpcap

import (
	"errors"
	"fmt"
	"io"
	"net/http"
)

// MaxResponseBytes is the default ceiling on a single provider response body.
// It is deliberately generous: a full page of commits, a 300-file comparison,
// or a single commit's detail with every patch GitHub will serve is a small
// fraction of it. It exists to turn unbounded memory growth into a clear error,
// not to shape ordinary results.
const MaxResponseBytes int64 = 32 << 20 // 32 MiB

// ErrResponseTooLarge is the sentinel every oversized-body failure matches with
// errors.Is. The concrete error is a *TooLargeError naming the cap.
var ErrResponseTooLarge = errors.New("provider response body exceeds size cap")

// TooLargeError reports a response body that exceeded the cap.
type TooLargeError struct {
	// Limit is the cap, in bytes, that the body exceeded.
	Limit int64
	// URL is the request URL without its query string, so tokens or search
	// terms carried there never reach an error message.
	URL string
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("provider response from %s exceeds the %d-byte response size cap; "+
		"narrow the query (fewer repos, a shorter window, or no diffs)", e.URL, e.Limit)
}

// Is makes errors.Is(err, ErrResponseTooLarge) hold for every TooLargeError.
func (e *TooLargeError) Is(target error) bool { return target == ErrResponseTooLarge }

// Transport caps the body of every response that passes through it.
type Transport struct {
	next  http.RoundTripper
	limit int64
}

// NewTransport wraps next so no response body can deliver more than limit
// bytes. A nil next uses http.DefaultTransport; limit <= 0 uses
// MaxResponseBytes.
func NewTransport(next http.RoundTripper, limit int64) *Transport {
	if next == nil {
		next = http.DefaultTransport
	}
	if limit <= 0 {
		limit = MaxResponseBytes
	}
	return &Transport{next: next, limit: limit}
}

// RoundTrip dispatches req and wraps the response body in a counting reader.
// A declared Content-Length above the cap is rejected before any of the body
// is read; an undeclared or understated length is caught while reading.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	tooLarge := &TooLargeError{Limit: t.limit, URL: redactedURL(req)}
	if resp.ContentLength > t.limit {
		_ = resp.Body.Close()
		return nil, tooLarge
	}
	resp.Body = &cappedBody{rc: resp.Body, remaining: t.limit, err: tooLarge}
	return resp, nil
}

func redactedURL(req *http.Request) string {
	if req.URL == nil {
		return "provider"
	}
	u := *req.URL
	u.RawQuery, u.Fragment, u.User = "", "", nil
	return u.String()
}

// cappedBody returns err once more than the cap would have been read. It reads
// one byte past the remaining allowance so a body of exactly the cap still
// ends in a clean io.EOF.
type cappedBody struct {
	rc        io.ReadCloser
	remaining int64
	err       error
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.remaining < 0 {
		return 0, b.err
	}
	if int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.rc.Read(p)
	if int64(n) > b.remaining {
		n = int(b.remaining)
		b.remaining = -1
		return n, b.err
	}
	b.remaining -= int64(n)
	return n, err
}

func (b *cappedBody) Close() error { return b.rc.Close() }
