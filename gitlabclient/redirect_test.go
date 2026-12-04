// SPDX-License-Identifier: MIT
package gitlabclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// offLoopbackGuard passes loopback requests to next and refuses everything
// else without dialing, recording whether a refused request carried a bearer
// token. It keeps the redirect tests off the network.
type offLoopbackGuard struct {
	next      http.RoundTripper
	offHost   atomic.Bool
	offHostTk atomic.Bool
}

func (g *offLoopbackGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if h := req.URL.Hostname(); h != "127.0.0.1" && h != "localhost" && h != "::1" {
		g.offHost.Store(true)
		if req.Header.Get("Authorization") != "" {
			g.offHostTk.Store(true)
		}
		return nil, errors.New("test transport: refusing to dial a non-loopback host")
	}
	return g.next.RoundTrip(req)
}

// newRedirectTestClient builds a client against an https httptest server,
// trusting its certificate through a loopback-only guard transport.
func newRedirectTestClient(t *testing.T, srv *httptest.Server) (*Client, *offLoopbackGuard) {
	t.Helper()
	c, err := New("redirect-fixture-token", srv.URL+"/api/v4/", 10)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	guard := &offLoopbackGuard{next: srv.Client().Transport}
	c.http.Transport = guard
	return c, guard
}

// TestGetRefusesHTTPSDowngradeRedirect: Go forwards the Authorization header on
// a redirect to the same hostname whatever the scheme, so an https base URL that
// redirects to http on the same host would put the token on the wire in
// cleartext. The redirect must be refused before the cleartext request is sent.
func TestGetRefusesHTTPSDowngradeRedirect(t *testing.T) {
	var plainHits, plainToken atomic.Bool
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Store(true)
		if r.Header.Get("Authorization") != "" {
			plainToken.Store(true)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer plain.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/api/v4/user", http.StatusFound)
	}))
	defer tlsSrv.Close()

	c, _ := newRedirectTestClient(t, tlsSrv)
	var dest map[string]any
	_, err := c.get(context.Background(), "get user", "user", nil, &dest)
	if plainToken.Load() {
		t.Fatal("bearer token was sent over cleartext http after a redirect")
	}
	if err == nil {
		t.Fatal("get followed an https-to-http redirect, want it refused")
	}
	if plainHits.Load() {
		t.Error("cleartext redirect target was contacted, want the redirect refused before sending")
	}
	if strings.Contains(err.Error(), "redirect-fixture-token") {
		t.Error("error echoes the token")
	}
}

// TestGetRefusesRedirectToRemoteHTTP: a redirect target must pass the same
// base-URL rule as the configured URL, so cleartext http to a remote host is
// refused before any request is made, whether the origin was https or loopback
// http. The error must not echo userinfo from the server-chosen Location.
func TestGetRefusesRedirectToRemoteHTTP(t *testing.T) {
	redirect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://user:hunter2@gitlab.example.invalid/api/v4/user", http.StatusFound)
	})
	for name, newServer := range map[string]func(http.Handler) *httptest.Server{
		"https origin":         httptest.NewTLSServer,
		"loopback http origin": httptest.NewServer,
	} {
		t.Run(name, func(t *testing.T) {
			srv := newServer(redirect)
			defer srv.Close()

			c, guard := newRedirectTestClient(t, srv)
			var dest map[string]any
			_, err := c.get(context.Background(), "get user", "user", nil, &dest)
			if guard.offHost.Load() || guard.offHostTk.Load() {
				t.Fatal("request was attempted against the remote http redirect target")
			}
			if err == nil {
				t.Fatal("get followed a redirect to remote http, want it refused")
			}
			if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "user@") {
				t.Errorf("error echoes userinfo from the redirect target: %v", err)
			}
		})
	}
}

// TestStripURLErrorUserinfo covers the non-URL and unparseable branches.
func TestStripURLErrorUserinfo(t *testing.T) {
	plain := errors.New("boom")
	if got := stripURLErrorUserinfo(plain); got != plain {
		t.Errorf("non-URL error changed: %v", got)
	}
	ue := &url.Error{Op: "Get", URL: "http://user:hunter2@[bad", Err: plain}
	if got := stripURLErrorUserinfo(ue).Error(); strings.Contains(got, "hunter2") {
		t.Errorf("unparseable URL error echoes userinfo: %v", got)
	}
}

// TestGetFollowsSameSchemeRedirect: https-to-https redirects (for example a
// renamed project) keep working, and the ten-redirect cap still applies.
func TestGetFollowsSameSchemeRedirect(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/old":
			http.Redirect(w, r, "/api/v4/new", http.StatusMovedPermanently)
		case "/api/v4/new":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.Redirect(w, r, r.URL.Path, http.StatusFound) // endless loop
		}
	}))
	defer tlsSrv.Close()

	c, _ := newRedirectTestClient(t, tlsSrv)
	var dest map[string]any
	if _, err := c.get(context.Background(), "get", "old", nil, &dest); err != nil {
		t.Fatalf("get with https redirect: %v", err)
	}
	if dest["ok"] != true {
		t.Errorf("dest = %v, want the redirected response", dest)
	}

	_, err := c.get(context.Background(), "get", "loop", nil, &dest)
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("redirect loop error = %v, want the ten-redirect cap", err)
	}
}
