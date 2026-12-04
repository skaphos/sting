// SPDX-License-Identifier: MIT
package httpcap

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// get fetches url through a capped transport and reads the whole body.
func get(t *testing.T, url string, limit int64) ([]byte, error) {
	t.Helper()
	client := &http.Client{Transport: NewTransport(nil, limit)}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return io.ReadAll(resp.Body)
}

func serve(t *testing.T, body string, declareLength bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !declareLength {
			// Flushing before writing forces chunked encoding, so the client
			// sees no Content-Length and the cap must trip while reading.
			w.(http.Flusher).Flush()
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBodyWithinCapIsUnaffected(t *testing.T) {
	for _, declared := range []bool{true, false} {
		for _, body := range []string{"", "short", strings.Repeat("x", 64)} {
			srv := serve(t, body, declared)
			got, err := get(t, srv.URL, 64)
			if err != nil {
				t.Fatalf("declared=%v len=%d: unexpected error %v", declared, len(body), err)
			}
			if string(got) != body {
				t.Errorf("declared=%v: body = %q, want %q", declared, got, body)
			}
		}
	}
}

func TestOversizedBodyIsRejectedWithCapNamed(t *testing.T) {
	for _, declared := range []bool{true, false} {
		srv := serve(t, strings.Repeat("x", 65), declared)
		_, err := get(t, srv.URL+"/repos/acme/widgets/commits?access_token=secret", 64)
		if err == nil {
			t.Fatalf("declared=%v: oversized body was accepted", declared)
		}
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Errorf("declared=%v: errors.Is(err, ErrResponseTooLarge) = false for %v", declared, err)
		}
		var tl *TooLargeError
		if !errors.As(err, &tl) || tl.Limit != 64 {
			t.Fatalf("declared=%v: want *TooLargeError with Limit 64, got %#v", declared, err)
		}
		if msg := err.Error(); !strings.Contains(msg, "64-byte response size cap") {
			t.Errorf("declared=%v: error does not name the cap: %q", declared, msg)
		}
		// net/http's own *url.Error wrapper may echo the request URL; the cap
		// error itself must not carry the query string.
		if msg := tl.Error(); !strings.Contains(msg, "/repos/acme/widgets/commits") || strings.Contains(msg, "secret") {
			t.Errorf("declared=%v: error should name the path without the query string: %q", declared, msg)
		}
	}
}

// TestPaddedJSONPastCapFailsBeforeDecode: a streaming decoder stops at the end
// of the first JSON value, so the cap must fail the round trip itself rather
// than rely on the decoder reading on into the overflow.
func TestPaddedJSONPastCapFailsBeforeDecode(t *testing.T) {
	for _, declared := range []bool{true, false} {
		srv := serve(t, `{"ok":true}`+strings.Repeat(" ", 4096), declared)
		client := &http.Client{Transport: NewTransport(nil, 1024)}
		resp, err := client.Get(srv.URL)
		if err == nil {
			var v map[string]bool
			decErr := json.NewDecoder(resp.Body).Decode(&v)
			_ = resp.Body.Close()
			t.Fatalf("declared=%v: padded oversized body reached the decoder (decode err %v)", declared, decErr)
		}
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Errorf("declared=%v: err = %v, want the cap error", declared, err)
		}
	}
}

// TestLargeBodyWithinCapIsReadWhole grows the read buffer several times.
func TestLargeBodyWithinCapIsReadWhole(t *testing.T) {
	body := strings.Repeat("y", 5000)
	for _, declared := range []bool{true, false} {
		got, err := get(t, serve(t, body, declared).URL, 5000)
		if err != nil || string(got) != body {
			t.Fatalf("declared=%v: len=%d err=%v", declared, len(got), err)
		}
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestReadCappedPassesReadErrors(t *testing.T) {
	want := errors.New("connection reset")
	if _, err := readCapped(errReader{want}, -1, 10); !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestReadAfterOverflowKeepsFailing(t *testing.T) {
	b := &cappedBody{rc: io.NopCloser(strings.NewReader("abcdef")), remaining: 3, err: &TooLargeError{Limit: 3}}
	buf := make([]byte, 16)
	n, err := b.Read(buf)
	if n != 3 || !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("first read = %d, %v; want 3 bytes and the cap error", n, err)
	}
	if n, err := b.Read(buf); n != 0 || !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("second read = %d, %v; want 0 bytes and the cap error", n, err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestDefaults(t *testing.T) {
	tr := NewTransport(nil, 0)
	if tr.next != http.DefaultTransport || tr.limit != MaxResponseBytes {
		t.Fatalf("NewTransport(nil, 0) = next %v limit %d; want default transport and MaxResponseBytes", tr.next, tr.limit)
	}
	if got := redactedURL(&http.Request{}); got != "provider" {
		t.Errorf("redactedURL without URL = %q", got)
	}
}

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

func TestTransportErrorPassesThrough(t *testing.T) {
	want := errors.New("dial failed")
	req, _ := http.NewRequest(http.MethodGet, "http://example.invalid/", nil)
	_, err := NewTransport(failingTransport{err: want}, 10).RoundTrip(req)
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}
