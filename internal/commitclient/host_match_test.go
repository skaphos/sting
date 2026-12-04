// SPDX-License-Identifier: MIT
package commitclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/internal/credentials"
	"github.com/skaphos/sting/model"
)

const publicHostToken = "public-host-fixture-token"

// hostStore holds a token only for the public provider hosts and records every
// host a lookup asked for.
type hostStore struct {
	mu      sync.Mutex
	lookups []string
}

func (s *hostStore) Save(context.Context, credentials.Provider, string, credentials.Token, bool) (bool, error) {
	return false, nil
}

func (s *hostStore) Load(_ context.Context, _ credentials.Provider, host string) (credentials.Token, credentials.Source, error) {
	s.mu.Lock()
	s.lookups = append(s.lookups, host)
	s.mu.Unlock()
	if host == "github.com" || host == "gitlab.com" {
		return credentials.Token{Type: credentials.TokenTypeOAuth, AccessToken: publicHostToken}, credentials.SourceKeyring, nil
	}
	return credentials.Token{}, "", credentials.ErrNotFound
}

func (s *hostStore) Delete(context.Context, credentials.Provider, string) error { return nil }

func (s *hostStore) List(context.Context) ([]credentials.CredentialRef, error) { return nil, nil }

func (s *hostStore) hosts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lookups...)
}

// publicTokenTrap is a loopback server standing in for a self-hosted instance.
// It records whether any request arrived carrying the public host's token (the
// value is compared, never logged).
func publicTokenTrap(t *testing.T, body string) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	var leaked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+publicHostToken {
			leaked.Store(true)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &leaked
}

// TestPaddedBaseURLLooksUpTheRequestHost: a base URL with surrounding
// whitespace used to fail the credential-host parse and fall back to the public
// host, while the client trimmed the same value and sent the request to the
// configured instance, so the public host's stored token reached a different
// host. The lookup host and the request host must always agree.
func TestPaddedBaseURLLooksUpTheRequestHost(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(t *testing.T, base string){
		"github commits": func(t *testing.T, base string) {
			cfg := config.Default()
			cfg.BaseURL = base
			q := model.Query{Provider: model.ProviderGitHub, Author: "alice", Scope: model.ScopeRepos, Repos: []string{"acme/app"}, MaxRequests: 10}
			c, err := New(cfg, q)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, _ = c.Collect(ctx, q)
		},
		"github activity": func(t *testing.T, base string) {
			cfg := config.Default()
			cfg.BaseURL = base
			c, err := NewActivity(cfg, model.ActivityQuery{Provider: model.ProviderGitHub, Repo: "acme/app", MaxRequests: 10})
			if err != nil {
				t.Fatalf("NewActivity: %v", err)
			}
			_, _ = c.CollectActivity(ctx, model.ActivityQuery{Provider: model.ProviderGitHub, Repo: "acme/app", MaxRequests: 10})
		},
		"github prs and inbox": func(t *testing.T, base string) {
			cfg := config.Default()
			cfg.BaseURL = base
			c, err := NewPR(cfg)
			if err != nil {
				t.Fatalf("NewPR: %v", err)
			}
			_, _ = c.CollectPRs(ctx, model.PRQuery{Author: "alice", Repos: []string{"acme/app"}, MaxRequests: 10})
			_, _ = c.CollectPRInbox(ctx, model.PRInboxQuery{User: "alice", Repos: []string{"acme/app"}, MaxRequests: 10})
		},
		"gitlab commits": func(t *testing.T, base string) {
			cfg := config.Default()
			cfg.GitLabBaseURL = base
			q := model.Query{Provider: model.ProviderGitLab, Author: "alice", Scope: model.ScopeRepos, Repos: []string{"acme/app"}, MaxRequests: 10}
			c, err := New(cfg, q)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, _ = c.Collect(ctx, q)
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			store := &hostStore{}
			useStore(t, store, nil)
			srv, leaked := publicTokenTrap(t, `[]`)
			u, _ := url.Parse(srv.URL)

			run(t, "  "+srv.URL+"/api/v3/  ")

			if leaked.Load() {
				t.Fatal("the public host's stored token was sent to the configured instance")
			}
			lookups := store.hosts()
			if len(lookups) == 0 {
				t.Fatal("no stored-credential lookup happened")
			}
			for _, h := range lookups {
				if h != u.Hostname() {
					t.Errorf("credential lookup host = %q, want the request host %q", h, u.Hostname())
				}
			}
		})
	}
}

// TestCredentialHostFailsSafe: a non-empty base URL whose host cannot be
// derived must never select the public host's credential.
func TestCredentialHostFailsSafe(t *testing.T) {
	for _, base := range []string{"http://\x7f/", "https://[bad", "https:///api/v3/"} {
		if got := credentialHost(base, "github.com"); got == "github.com" {
			t.Errorf("credentialHost(%q) = github.com, want no public-host fallback", base)
		}
	}
	if got := credentialHost("   ", "github.com"); got != "github.com" {
		t.Errorf("credentialHost(whitespace) = %q, want the public default", got)
	}

	store := &hostStore{}
	useStore(t, store, nil)
	tok, r := resolveToken("", model.ProviderGitHub, credentials.ProviderGitHub, credentialHost("https://[bad", "github.com"))
	if tok != "" {
		t.Error("an underivable credential host still produced a token")
	}
	if len(store.hosts()) != 0 {
		t.Errorf("stored-credential lookup ran for an underivable host: %v", store.hosts())
	}
	if r.source != sourceAnonymous {
		t.Errorf("source = %v, want anonymous", r.source)
	}
}
