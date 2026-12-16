// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// useDialMap points http.DefaultTransport (which New's client and go-github
// wrap) at loopback listeners by host:port, trusting the httptest certificate,
// so tests can use real-looking hostnames without leaving the machine.
func useDialMap(t *testing.T, tlsSrv *httptest.Server, addrs map[string]string) {
	t.Helper()
	tr := tlsSrv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		target, ok := addrs[addr]
		if !ok {
			t.Errorf("unexpected dial to %q", addr)
			target = "127.0.0.1:1"
		}
		var d net.Dialer
		return d.DialContext(ctx, network, target)
	}
	orig := http.DefaultTransport
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = orig })
}

// TestRedirectDoesNotForwardToken checks the GitHub path for the redirect holes
// fixed in gitlabclient: go-github attaches the token per request only when the
// request's scheme, host and port match the base URL, and the initial request
// never carries the header itself, so net/http has nothing to copy to a
// downgraded, other-port or subdomain redirect target.
func TestRedirectDoesNotForwardToken(t *testing.T) {
	var gotToken, hit atomic.Bool
	record := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Store(true)
		if r.Header.Get("Authorization") != "" {
			gotToken.Store(true)
		}
		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	})
	tlsRecorder := httptest.NewTLSServer(record)
	defer tlsRecorder.Close()
	plainRecorder := httptest.NewServer(record)
	defer plainRecorder.Close()

	for name, target := range map[string]string{
		"https to http": "http://example.com/api/v3/users/octocat",
		"another port":  "https://example.com:8443/api/v3/users/octocat",
		"subdomain":     "https://api.example.com/api/v3/users/octocat",
		"same origin":   "/api/v3/moved",
	} {
		t.Run(name, func(t *testing.T) {
			gotToken.Store(false)
			hit.Store(false)
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/moved") {
					record(w, r)
					return
				}
				http.Redirect(w, r, target, http.StatusFound)
			}))
			defer origin.Close()
			useDialMap(t, origin, map[string]string{
				"example.com:443":     origin.Listener.Addr().String(),
				"example.com:80":      plainRecorder.Listener.Addr().String(),
				"example.com:8443":    tlsRecorder.Listener.Addr().String(),
				"api.example.com:443": tlsRecorder.Listener.Addr().String(),
			})

			c, err := New("redirect-fixture-token", "https://example.com/api/v3/", 100)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, _, _ = c.gh.Users.Get(context.Background(), "octocat")
			if !hit.Load() {
				t.Fatal("redirect target was never reached, so the check proves nothing")
			}
			wantToken := name == "same origin"
			if gotToken.Load() != wantToken {
				t.Errorf("token delivered = %v, want %v", gotToken.Load(), wantToken)
			}
		})
	}
}

// TestMalformedLocationError: net/http quotes an unparseable Location header in
// its error, so without locationGuard a malformed Location carrying userinfo
// would surface its password through go-github's error.
func TestMalformedLocationError(t *testing.T) {
	// go-github's RedirectionError prints a nil Location here, and fmt recovers
	// the fault.
	if runtime.GOOS == "windows" {
		t.Skip("recovering a nil fault can crash the Go runtime on Windows: golang/go#81238")
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://user:hunter2@[bad")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	useDialMap(t, srv, map[string]string{"example.com:443": srv.Listener.Addr().String()})

	c, err := New("redirect-fixture-token", "https://example.com/api/v3/", 100)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, _, err = c.gh.Users.Get(context.Background(), "octocat")
	if err == nil {
		t.Fatal("want an error for a malformed Location")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Error("go-github error echoes the password from a malformed Location header")
	}
}
