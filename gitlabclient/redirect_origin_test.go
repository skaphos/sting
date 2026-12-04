// SPDX-License-Identifier: MIT
package gitlabclient

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// tokenRecorder is an https test server that records whether any request it
// received carried a bearer token. It never logs the header value.
func tokenRecorder(t *testing.T) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	var gotToken atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			gotToken.Store(true)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &gotToken
}

// TestGetRefusesRedirectToAnotherPort: net/http keeps the Authorization header
// on a redirect to the same hostname regardless of port, so an https redirect
// to another port on the configured host would hand the token to a service
// sting was never configured for. It must be refused.
func TestGetRefusesRedirectToAnotherPort(t *testing.T) {
	other, otherToken := tokenRecorder(t)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/v4/user", http.StatusFound)
	}))
	defer origin.Close()

	c, _ := newRedirectTestClient(t, origin)
	var dest map[string]any
	_, err := c.get(context.Background(), "get user", "user", nil, &dest)
	if otherToken.Load() {
		t.Fatal("bearer token was forwarded to a different port after a redirect")
	}
	if err == nil {
		t.Fatal("get followed a redirect to another port, want it refused")
	}
}

// TestGetRefusesRedirectToSubdomain: net/http also keeps the Authorization
// header on a redirect to a subdomain of the original host. The two names are
// mapped onto loopback listeners by the dialer, so nothing leaves the machine.
func TestGetRefusesRedirectToSubdomain(t *testing.T) {
	sub, subToken := tokenRecorder(t)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://api.example.com/api/v4/user", http.StatusFound)
	}))
	defer origin.Close()

	addrs := map[string]string{
		"example.com":     origin.Listener.Addr().String(),
		"api.example.com": sub.Listener.Addr().String(),
	}
	tr := origin.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		target, ok := addrs[host]
		if !ok {
			t.Errorf("unexpected dial to %q", host)
			target = "127.0.0.1:1"
		}
		var d net.Dialer
		return d.DialContext(ctx, network, target)
	}

	c, err := New("redirect-fixture-token", "https://example.com/api/v4/", 10)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.http.Transport = tr
	var dest map[string]any
	_, err = c.get(context.Background(), "get user", "user", nil, &dest)
	if subToken.Load() {
		t.Fatal("bearer token was forwarded to a subdomain after a redirect")
	}
	if err == nil {
		t.Fatal("get followed a redirect to a subdomain, want it refused")
	}
}

// TestGetMalformedLocationDoesNotEchoUserinfo: net/http quotes the whole
// Location header in the error when it cannot parse it, so a malformed Location
// carrying userinfo would otherwise surface the password in sting's error.
func TestGetMalformedLocationDoesNotEchoUserinfo(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://user:hunter2@[bad")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	c, _ := newRedirectTestClient(t, srv)
	var dest map[string]any
	_, err := c.get(context.Background(), "get user", "user", nil, &dest)
	if err == nil {
		t.Fatal("get accepted a malformed Location, want an error")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Error("error echoes the password from a malformed Location header")
	}
}
