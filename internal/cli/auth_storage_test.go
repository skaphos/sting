// SPDX-License-Identifier: MIT
package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	zkeyring "github.com/zalando/go-keyring"

	"github.com/skaphos/sting/internal/credentials"
	"github.com/skaphos/sting/internal/credtest"
	"github.com/skaphos/sting/internal/keyring"
)

// TestMain confines the whole package to a throwaway home/config directory and
// go-keyring's in-memory mock, so no test (auth, logout, init, ...) can ever
// read or delete a developer's real stored credential.
func TestMain(m *testing.M) { os.Exit(credtest.Main(m)) }

// freshKeyring isolates the home and config directories and resets the mock
// keyring (isolateHome does both), so each test starts with neither a
// hosts.yml nor any keyring secret.
func freshKeyring(t *testing.T) string {
	t.Helper()
	return isolateHome(t)
}

func hostsYAML(t *testing.T, home string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".config", "sting", "hosts.yml"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read hosts.yml: %v", err)
	}
	return string(data)
}

// loadEffective returns the credential a query would use for (provider, host).
func loadEffective(t *testing.T, provider credentials.Provider, host string) (credentials.Token, credentials.Source) {
	t.Helper()
	store, err := credentials.New()
	if err != nil {
		t.Fatalf("credentials.New: %v", err)
	}
	tok, src, err := store.Load(context.Background(), provider, host)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return tok, src
}

func setGitLabWithToken(t *testing.T, insecure bool) {
	t.Helper()
	origWithToken, origInsecure, origHost := authGitLabWithToken, authGitLabInsecure, authGitLabHostname
	t.Cleanup(func() {
		authGitLabWithToken, authGitLabInsecure, authGitLabHostname = origWithToken, origInsecure, origHost
	})
	authGitLabWithToken, authGitLabInsecure, authGitLabHostname = true, insecure, ""
}

// Without --insecure-storage a keyring failure must not silently write the
// token to plaintext; the error must explain how to opt in.
func TestRunAuthGitLab_WithToken_KeyringUnavailableRequiresConsent(t *testing.T) {
	home := freshKeyring(t)
	zkeyring.MockInitWithError(errors.New("no secret service"))
	setGitLabWithToken(t, false)

	cmd, out, _ := newCmd()
	cmd.SetIn(strings.NewReader("glpat-consent-check\n"))

	err := runAuthGitLab(cmd, nil)
	if err == nil {
		t.Fatal("expected an error when the keyring is unavailable and --insecure-storage was not given")
	}
	msg := err.Error()
	for _, want := range []string{"not saved", "keyring is unavailable", "--insecure-storage"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error should mention %q, got: %v", want, err)
		}
	}
	if strings.Contains(msg, "glpat-consent-check") {
		t.Error("error message must not include the token")
	}
	if strings.Contains(out.String(), "✓") {
		t.Errorf("must not report success, got:\n%s", out.String())
	}
	if strings.Contains(hostsYAML(t, home), "glpat-consent-check") {
		t.Error("token was written to plaintext hosts.yml without --insecure-storage")
	}
}

// A keyring timeout may still store the token later, so the command must not
// claim the token was not saved; it must tell the user how to recover.
func TestSaveCredential_KeyringTimeoutIsIndeterminate(t *testing.T) {
	home := freshKeyring(t)
	zkeyring.MockInitWithError(&keyring.TimeoutError{})

	cmd, _, _ := newCmd()
	tok := credentials.Token{Type: credentials.TokenTypeOAuth, AccessToken: "gho-timeout-check", Username: "account-b"}
	_, err := saveCredential(cmd, credentials.ProviderGitHub, "github.com", tok, false)
	if err == nil {
		t.Fatal("expected an error when the keyring write times out")
	}
	msg := err.Error()
	if strings.Contains(msg, "not saved") {
		t.Errorf("a timed-out write is indeterminate and must not be reported as not saved: %v", err)
	}
	for _, want := range []string{"did not respond in time", "may still be written", "sting auth logout github --hostname github.com", "--insecure-storage"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error should mention %q, got: %v", want, err)
		}
	}
	if strings.Contains(msg, "gho-timeout-check") {
		t.Error("error message must not include the token")
	}
	if strings.Contains(hostsYAML(t, home), "gho-timeout-check") {
		t.Error("token was written to plaintext hosts.yml without --insecure-storage")
	}
}

// The init wizards must surface a failed login (here: the keyring is
// unavailable, so the token was not saved) instead of printing "All set!".
func TestInitWizard_SurfacesAuthFailure(t *testing.T) {
	cases := []struct {
		name     string
		provider credentials.Provider
		target   *func(*cobra.Command, []string) error
		run      func(*cobra.Command, []string) error
	}{
		{"github", credentials.ProviderGitHub, &wizardAuthGitHub, runInitGitHub},
		{"gitlab", credentials.ProviderGitLab, &wizardAuthGitLab, runInitGitLab},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			freshKeyring(t)
			zkeyring.MockInitWithError(errors.New("no secret service"))
			origAuth, origYes := *tc.target, initYes
			t.Cleanup(func() { *tc.target, initYes = origAuth, origYes })
			initYes = false
			// Stand in for the device flow: obtain a token, then save it as the
			// real command does.
			*tc.target = func(cmd *cobra.Command, _ []string) error {
				tok := credentials.Token{Type: credentials.TokenTypeOAuth, AccessToken: "wizard-token-check"}
				_, err := saveCredential(cmd, tc.provider, "example.test", tok, false)
				return err
			}

			cmd, out, _ := newCmd()
			cmd.SetIn(strings.NewReader("y\n"))
			err := tc.run(cmd, nil)
			if err == nil {
				t.Fatal("expected init to report the failed login")
			}
			if !strings.Contains(err.Error(), "--insecure-storage") || strings.Contains(err.Error(), "wizard-token-check") {
				t.Errorf("expected the storage hint without the token, got: %v", err)
			}
			if strings.Contains(out.String(), "All set!") {
				t.Errorf("init must not claim success after a failed login, got:\n%s", out.String())
			}
		})
	}
}

func TestRunAuthGitLab_WithToken_StoresInKeyring(t *testing.T) {
	home := freshKeyring(t)
	setGitLabWithToken(t, false)

	cmd, out, _ := newCmd()
	cmd.SetIn(strings.NewReader("glpat-keyring-check\n"))
	if err := runAuthGitLab(cmd, nil); err != nil {
		t.Fatalf("runAuthGitLab: %v", err)
	}
	if !strings.Contains(out.String(), "stored in system keyring") {
		t.Errorf("expected keyring message, got:\n%s", out.String())
	}
	if strings.Contains(hostsYAML(t, home), "glpat-keyring-check") {
		t.Error("token must not be written to hosts.yml when the keyring works")
	}
	tok, src := loadEffective(t, credentials.ProviderGitLab, "gitlab.com")
	if tok.AccessToken != "glpat-keyring-check" || src != credentials.SourceKeyring {
		t.Errorf("expected the PAT from the keyring, got type=%s src=%s", tok.Type, src)
	}
}

// Reproduction (b): `auth gitlab --with-token` after an OAuth login must make
// the PAT the effective credential and drop the OAuth token.
func TestRunAuthGitLab_WithTokenReplacesOAuthLogin(t *testing.T) {
	freshKeyring(t)
	store, err := credentials.New()
	if err != nil {
		t.Fatalf("credentials.New: %v", err)
	}
	oauth := credentials.Token{Type: credentials.TokenTypeOAuth, AccessToken: "gl-oauth-old", Username: "alice"}
	if _, err := store.Save(context.Background(), credentials.ProviderGitLab, "gitlab.com", oauth, true); err != nil {
		t.Fatalf("seed OAuth login: %v", err)
	}

	setGitLabWithToken(t, false)
	cmd, _, errBuf := newCmd()
	cmd.SetIn(strings.NewReader("glpat-newer\n"))
	if err := runAuthGitLab(cmd, nil); err != nil {
		t.Fatalf("runAuthGitLab: %v", err)
	}
	if errBuf.Len() != 0 {
		t.Errorf("unexpected stderr output:\n%s", errBuf.String())
	}

	tok, src := loadEffective(t, credentials.ProviderGitLab, "gitlab.com")
	if tok.Type != credentials.TokenTypePAT || tok.AccessToken != "glpat-newer" || src != credentials.SourceKeyring {
		t.Errorf("expected the new PAT to be effective, got type=%s src=%s", tok.Type, src)
	}
	if _, err := zkeyring.Get("sting:gitlab:gitlab.com", "oauth"); !errors.Is(err, zkeyring.ErrNotFound) {
		t.Errorf("expected the old OAuth token to be removed from the keyring, got err=%v", err)
	}
}

// Reproduction (a): a keyring login as one account followed by an
// --insecure-storage login as another must leave only the newer one, and
// status and queries must agree on it.
func TestSaveCredential_InsecureReplacesKeyringLogin(t *testing.T) {
	home := freshKeyring(t)
	cmd, _, errBuf := newCmd()

	first := credentials.Token{Type: credentials.TokenTypeOAuth, AccessToken: "gho-account-a", Username: "account-a"}
	if used, err := saveCredential(cmd, credentials.ProviderGitHub, "github.com", first, false); err != nil || used {
		t.Fatalf("keyring login: used=%v err=%v", used, err)
	}
	second := credentials.Token{Type: credentials.TokenTypeOAuth, AccessToken: "gho-account-b", Username: "account-b"}
	if used, err := saveCredential(cmd, credentials.ProviderGitHub, "github.com", second, true); err != nil || !used {
		t.Fatalf("insecure login: used=%v err=%v", used, err)
	}
	if errBuf.Len() != 0 {
		t.Errorf("unexpected stderr output:\n%s", errBuf.String())
	}

	tok, src := loadEffective(t, credentials.ProviderGitHub, "github.com")
	if tok.AccessToken != "gho-account-b" || src != credentials.SourceFile {
		t.Errorf("expected account-b's token from the file, got user=%q src=%s", tok.Username, src)
	}
	if _, err := zkeyring.Get("sting:github:github.com", "oauth"); !errors.Is(err, zkeyring.ErrNotFound) {
		t.Errorf("expected account-a's token to be removed from the keyring, got err=%v", err)
	}
	if strings.Contains(hostsYAML(t, home), "gho-account-a") {
		t.Error("account-a's token must not appear in hosts.yml")
	}

	status, out, _ := newCmd()
	if err := runAuthStatus(status, nil); err != nil {
		t.Fatalf("runAuthStatus: %v", err)
	}
	if !strings.Contains(out.String(), "as account-b (source: file)") {
		t.Errorf("status should report account-b from the file, got:\n%s", out.String())
	}
}

// When the old keyring credential cannot be removed, the new login still
// succeeds (it is the one in effect) but the user is warned.
func TestSaveCredential_WarnsWhenOldKeyringCredentialRemains(t *testing.T) {
	home := freshKeyring(t)
	stingDir := filepath.Join(home, ".config", "sting")
	if err := os.MkdirAll(stingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := "hosts:\n  \"github:github.com\":\n    token_type: oauth\n    user: account-a\n"
	if err := os.WriteFile(filepath.Join(stingDir, "hosts.yml"), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	zkeyring.MockInitWithError(errors.New("keyring is locked"))

	cmd, _, errBuf := newCmd()
	tok := credentials.Token{Type: credentials.TokenTypeOAuth, AccessToken: "gho-account-b", Username: "account-b"}
	used, err := saveCredential(cmd, credentials.ProviderGitHub, "github.com", tok, true)
	if err != nil || !used {
		t.Fatalf("saveCredential: used=%v err=%v", used, err)
	}
	warning := errBuf.String()
	if !strings.Contains(warning, "Warning:") || !strings.Contains(warning, "remains in the system keyring") {
		t.Errorf("expected a stale-credential warning, got:\n%s", warning)
	}
	if strings.Contains(warning, "gho-account-b") {
		t.Error("warning must not include the token")
	}

	// The file now names account-b, so even with the keyring unreadable the new
	// credential is the effective one.
	got, src := loadEffective(t, credentials.ProviderGitHub, "github.com")
	if got.AccessToken != "gho-account-b" || src != credentials.SourceFile {
		t.Errorf("expected account-b's token from the file, got user=%q src=%s", got.Username, src)
	}
}

// Logout after an ordinary OAuth-only keyring login must succeed: the empty
// PAT slot is a keyring miss, not a failure.
func TestRunAuthLogout_AfterOAuthKeyringLogin(t *testing.T) {
	freshKeyring(t)
	origHost := authLogoutHostname
	t.Cleanup(func() { authLogoutHostname = origHost })
	authLogoutHostname = ""

	cmd, _, _ := newCmd()
	tok := credentials.Token{Type: credentials.TokenTypeOAuth, AccessToken: "gho-logout", Username: "octocat"}
	if _, err := saveCredential(cmd, credentials.ProviderGitHub, "github.com", tok, false); err != nil {
		t.Fatalf("login: %v", err)
	}

	logout, out, _ := newCmd()
	if err := runAuthLogout(logout, []string{"github"}); err != nil {
		t.Fatalf("logout after OAuth-only login should succeed: %v", err)
	}
	if !strings.Contains(out.String(), "Logged out of github on github.com") {
		t.Errorf("unexpected logout output:\n%s", out.String())
	}
	if _, err := zkeyring.Get("sting:github:github.com", "oauth"); !errors.Is(err, zkeyring.ErrNotFound) {
		t.Errorf("expected the OAuth token to be removed from the keyring, got err=%v", err)
	}
}
