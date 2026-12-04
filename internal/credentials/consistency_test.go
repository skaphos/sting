// SPDX-License-Identifier: MIT

package credentials

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	zkeyring "github.com/zalando/go-keyring"

	"github.com/skaphos/sting/internal/keyring"
)

// mapKeyring is an in-memory KeyringBackend whose misses wrap keyring.ErrNotFound
// like the real wrapper. setErr / deleteErr force failures on those operations.
// setErrs, when non-empty, supplies the result of successive Set calls (a nil
// entry lets that call succeed); getErr forces Get failures.
type mapKeyring struct {
	secrets   map[string]string
	setErr    error
	setErrs   []error
	getErr    error
	deleteErr error
}

func newMapKeyring() *mapKeyring { return &mapKeyring{secrets: map[string]string{}} }

func (m *mapKeyring) Set(service, user, secret string) error {
	if m.setErr != nil {
		return m.setErr
	}
	if len(m.setErrs) > 0 {
		err := m.setErrs[0]
		m.setErrs = m.setErrs[1:]
		if err != nil {
			return err
		}
	}
	m.secrets[service+"/"+user] = secret
	return nil
}

func (m *mapKeyring) Get(service, user string) (string, error) {
	if m.getErr != nil {
		return "", m.getErr
	}
	if v, ok := m.secrets[service+"/"+user]; ok {
		return v, nil
	}
	return "", keyring.ErrNotFound
}

func (m *mapKeyring) Delete(service, user string) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	if _, ok := m.secrets[service+"/"+user]; !ok {
		return keyring.ErrNotFound
	}
	delete(m.secrets, service+"/"+user)
	return nil
}

func (m *mapKeyring) has(service, user string) bool {
	_, ok := m.secrets[service+"/"+user]
	return ok
}

const ghSvc = "sting:github:github.com"

func mustSave(t *testing.T, s Store, tok Token, secureOnly bool) bool {
	t.Helper()
	used, err := s.Save(context.Background(), ProviderGitHub, "github.com", tok, secureOnly)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	return used
}

func mustLoad(t *testing.T, s Store) (Token, Source) {
	t.Helper()
	tok, src, err := s.Load(context.Background(), ProviderGitHub, "github.com")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return tok, src
}

func readHosts(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "hosts.yml"))
	if err != nil {
		t.Fatalf("read hosts.yml: %v", err)
	}
	return string(data)
}

// Keyring login as account A, then an --insecure-storage login as account B:
// B must be the credential Load returns, and A must be gone from the keyring.
func TestSaveFileOnlyReplacesKeyringCredential(t *testing.T) {
	dir := t.TempDir()
	kr := newMapKeyring()

	mustSave(t, WithKeyringForTest(kr, dir), Token{Type: TokenTypeOAuth, AccessToken: "tok-a", Username: "account-a"}, true)

	insecure := WithFileOnlyKeyringForTest(kr, dir)
	if used := mustSave(t, insecure, Token{Type: TokenTypeOAuth, AccessToken: "tok-b", Username: "account-b"}, false); !used {
		t.Error("expected file-only Save to report plaintext storage")
	}
	if kr.has(ghSvc, "oauth") || kr.has(ghSvc, "pat") {
		t.Error("expected the keyring credential to be removed")
	}

	// A fresh store, as a later query would open.
	tok, src := mustLoad(t, WithKeyringForTest(kr, dir))
	if tok.AccessToken != "tok-b" || src != SourceFile || tok.Username != "account-b" {
		t.Errorf("expected account-b from the file, got user=%q src=%s", tok.Username, src)
	}
}

// A file-only Save never writes the keyring, and never touches it when no
// keyring credential is recorded (headless users without a secret service).
func TestSaveFileOnlyLeavesKeyringAloneWithoutKeyringRecord(t *testing.T) {
	dir := t.TempDir()
	kr := newMapKeyring()
	kr.deleteErr = errors.New("no secret service")

	s := WithFileOnlyKeyringForTest(kr, dir)
	mustSave(t, s, Token{Type: TokenTypeOAuth, AccessToken: "tok-1"}, false)
	mustSave(t, s, Token{Type: TokenTypePAT, AccessToken: "tok-2"}, false)
	if len(kr.secrets) != 0 {
		t.Error("file-only Save must not write to the keyring")
	}
	if _, err := s.Save(context.Background(), ProviderGitHub, "github.com", Token{AccessToken: "tok-3"}, true); !errors.Is(err, ErrSecureStorageUnavailable) {
		t.Errorf("expected ErrSecureStorageUnavailable for secureOnly in file-only mode, got %v", err)
	}
}

// Keyring OAuth login, then a keyring PAT login: the PAT must win and the
// OAuth token must be removed.
func TestSaveKeyringRemovesSiblingTokenType(t *testing.T) {
	dir := t.TempDir()
	kr := newMapKeyring()
	s := WithKeyringForTest(kr, dir)

	mustSave(t, s, Token{Type: TokenTypeOAuth, AccessToken: "oauth-old"}, true)
	mustSave(t, s, Token{Type: TokenTypePAT, AccessToken: "pat-new"}, true)

	if kr.has(ghSvc, "oauth") {
		t.Error("expected the OAuth token to be removed from the keyring")
	}
	tok, src := mustLoad(t, WithKeyringForTest(kr, dir))
	if tok.Type != TokenTypePAT || tok.AccessToken != "pat-new" || src != SourceKeyring {
		t.Errorf("expected the PAT from the keyring, got type=%s src=%s", tok.Type, src)
	}
}

// File OAuth login, then a file PAT login: the PAT must win and the OAuth
// token must not stay in hosts.yml.
func TestSaveFileRemovesSiblingTokenType(t *testing.T) {
	dir := t.TempDir()
	s := WithFilePath(dir)

	mustSave(t, s, Token{Type: TokenTypeOAuth, AccessToken: "oauth-old"}, false)
	mustSave(t, s, Token{Type: TokenTypePAT, AccessToken: "pat-new"}, false)

	if strings.Contains(readHosts(t, dir), "oauth-old") {
		t.Error("expected the OAuth token to be removed from hosts.yml")
	}
	tok, src := mustLoad(t, WithFilePath(dir))
	if tok.Type != TokenTypePAT || tok.AccessToken != "pat-new" || src != SourceFile {
		t.Errorf("expected the PAT from the file, got type=%s src=%s", tok.Type, src)
	}
}

// File login, then keyring login: the keyring credential wins and the file no
// longer holds a token.
func TestSaveKeyringReplacesFileCredential(t *testing.T) {
	dir := t.TempDir()
	kr := newMapKeyring()

	mustSave(t, WithFilePath(dir), Token{Type: TokenTypePAT, AccessToken: "file-old"}, false)
	mustSave(t, WithKeyringForTest(kr, dir), Token{Type: TokenTypeOAuth, AccessToken: "keyring-new"}, true)

	if strings.Contains(readHosts(t, dir), "file-old") {
		t.Error("expected the file token to be removed")
	}
	tok, src := mustLoad(t, WithKeyringForTest(kr, dir))
	if tok.AccessToken != "keyring-new" || src != SourceKeyring {
		t.Errorf("expected the keyring token, got type=%s src=%s", tok.Type, src)
	}
}

// A cleanup failure is reported as ErrStaleCredential, but the new credential
// is still the one Load returns.
func TestSaveReportsStaleCredentialCleanupFailure(t *testing.T) {
	t.Run("file-only over keyring", func(t *testing.T) {
		dir := t.TempDir()
		kr := newMapKeyring()
		mustSave(t, WithKeyringForTest(kr, dir), Token{Type: TokenTypeOAuth, AccessToken: "old"}, true)
		kr.deleteErr = errors.New("keyring is locked")

		used, err := WithFileOnlyKeyringForTest(kr, dir).Save(context.Background(), ProviderGitHub, "github.com", Token{Type: TokenTypeOAuth, AccessToken: "new"}, false)
		if !errors.Is(err, ErrStaleCredential) || !used {
			t.Fatalf("expected ErrStaleCredential with plaintext storage, got used=%v err=%v", used, err)
		}
		if tok, src := mustLoad(t, WithKeyringForTest(kr, dir)); tok.AccessToken != "new" || src != SourceFile {
			t.Errorf("expected the new file credential to be in effect, got src=%s", src)
		}
	})

	t.Run("keyring sibling", func(t *testing.T) {
		dir := t.TempDir()
		kr := newMapKeyring()
		mustSave(t, WithKeyringForTest(kr, dir), Token{Type: TokenTypeOAuth, AccessToken: "old"}, true)
		kr.deleteErr = errors.New("keyring is locked")

		used, err := WithKeyringForTest(kr, dir).Save(context.Background(), ProviderGitHub, "github.com", Token{Type: TokenTypePAT, AccessToken: "new"}, true)
		if !errors.Is(err, ErrStaleCredential) || used {
			t.Fatalf("expected ErrStaleCredential with keyring storage, got used=%v err=%v", used, err)
		}
		if tok, src := mustLoad(t, WithKeyringForTest(kr, dir)); tok.Type != TokenTypePAT || tok.AccessToken != "new" || src != SourceKeyring {
			t.Errorf("expected the new PAT to be in effect, got type=%s src=%s", tok.Type, src)
		}
	})
}

// secureOnly must fail without touching hosts.yml when the keyring is broken.
func TestSaveSecureOnlyLeavesFileUntouched(t *testing.T) {
	dir := t.TempDir()
	kr := newMapKeyring()
	kr.setErr = errors.New("no secret service")

	_, err := WithKeyringForTest(kr, dir).Save(context.Background(), ProviderGitHub, "github.com", Token{AccessToken: "secret"}, true)
	if !errors.Is(err, ErrSecureStorageUnavailable) {
		t.Fatalf("expected ErrSecureStorageUnavailable, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "hosts.yml")); !os.IsNotExist(statErr) {
		t.Errorf("expected no hosts.yml to be written, stat err=%v", statErr)
	}
}

// Stores left inconsistent by older releases resolve to the most recent login
// recorded in hosts.yml.
func TestLoadFollowsHostsRecordForLegacyState(t *testing.T) {
	t.Run("file token wins over leftover keyring token", func(t *testing.T) {
		dir := t.TempDir()
		kr := newMapKeyring()
		kr.secrets[ghSvc+"/oauth"] = "keyring-old"
		writeHosts(t, dir, "hosts:\n  \"github:github.com\":\n    oauth_token: file-new\n    token_type: oauth\n")

		if tok, src := mustLoad(t, WithKeyringForTest(kr, dir)); tok.AccessToken != "file-new" || src != SourceFile {
			t.Errorf("expected the file token, got src=%s", src)
		}
	})

	t.Run("token_type picks between two file tokens", func(t *testing.T) {
		dir := t.TempDir()
		writeHosts(t, dir, "hosts:\n  \"github:github.com\":\n    oauth_token: oauth-old\n    pat_token: pat-new\n    token_type: pat\n")

		if tok, _ := mustLoad(t, WithFilePath(dir)); tok.Type != TokenTypePAT || tok.AccessToken != "pat-new" {
			t.Errorf("expected the PAT named by token_type, got type=%s", tok.Type)
		}
	})

	t.Run("marker selects the keyring slot", func(t *testing.T) {
		dir := t.TempDir()
		kr := newMapKeyring()
		kr.secrets[ghSvc+"/oauth"] = "oauth-old"
		kr.secrets[ghSvc+"/pat"] = "pat-new"
		writeHosts(t, dir, "hosts:\n  \"github:github.com\":\n    token_type: pat\n")

		if tok, src := mustLoad(t, WithKeyringForTest(kr, dir)); tok.Type != TokenTypePAT || tok.AccessToken != "pat-new" || src != SourceKeyring {
			t.Errorf("expected the PAT named by the marker, got type=%s src=%s", tok.Type, src)
		}
	})

	t.Run("missing marked slot is not replaced by the other type", func(t *testing.T) {
		dir := t.TempDir()
		kr := newMapKeyring()
		kr.secrets[ghSvc+"/oauth"] = "oauth-old"
		writeHosts(t, dir, "hosts:\n  \"github:github.com\":\n    token_type: pat\n")

		_, _, err := WithKeyringForTest(kr, dir).Load(context.Background(), ProviderGitHub, "github.com")
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("expected ErrNotFound rather than the stale OAuth token, got %v", err)
		}
	})
}

// A timed-out keyring write may still land, so secureOnly Save must flag the
// outcome as indeterminate (and still not touch hosts.yml).
func TestSaveSecureOnlyTimeoutIsIndeterminate(t *testing.T) {
	dir := t.TempDir()
	kr := newMapKeyring()
	kr.setErr = &keyring.TimeoutError{}

	_, err := WithKeyringForTest(kr, dir).Save(context.Background(), ProviderGitHub, "github.com", Token{AccessToken: "secret"}, true)
	if !errors.Is(err, ErrSecureStorageUnavailable) || !errors.Is(err, ErrKeyringWriteIndeterminate) {
		t.Fatalf("expected an indeterminate ErrSecureStorageUnavailable, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "hosts.yml")); !os.IsNotExist(statErr) {
		t.Errorf("expected no hosts.yml to be written, stat err=%v", statErr)
	}

	kr.setErr = errors.New("no secret service")
	_, err = WithKeyringForTest(kr, dir).Save(context.Background(), ProviderGitHub, "github.com", Token{AccessToken: "secret"}, true)
	if errors.Is(err, ErrKeyringWriteIndeterminate) {
		t.Errorf("an ordinary keyring failure must not be reported as indeterminate: %v", err)
	}
}

// breakHostsWrites makes every later hosts.yml write of s fail by pointing it
// below a regular file (portable: MkdirAll fails on every OS).
func breakHostsWrites(t *testing.T, s Store, dir string) {
	t.Helper()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.(*store).insecurePath = filepath.Join(blocker, "sub")
}

// A failed hosts.yml write must not leave the unsaved credential in the
// store's memory: Load keeps returning the saved one, and a later successful
// Save for another host must not persist it.
func TestSaveWriteFailureRestoresPreviousEntry(t *testing.T) {
	t.Run("file replacement", func(t *testing.T) {
		dir := t.TempDir()
		s := WithFilePath(dir)
		mustSave(t, s, Token{Type: TokenTypeOAuth, AccessToken: "oauth-saved", Username: "account-a"}, false)

		breakHostsWrites(t, s, dir)
		if _, err := s.Save(context.Background(), ProviderGitHub, "github.com", Token{Type: TokenTypePAT, AccessToken: "pat-unsaved"}, false); err == nil {
			t.Fatal("expected the hosts.yml write to fail")
		}
		if tok, src := mustLoad(t, s); tok.AccessToken != "oauth-saved" || tok.Type != TokenTypeOAuth || tok.Username != "account-a" || src != SourceFile {
			t.Errorf("expected the saved OAuth token after a failed Save, got type=%s user=%q src=%s", tok.Type, tok.Username, src)
		}

		s.(*store).insecurePath = dir
		if _, err := s.Save(context.Background(), ProviderGitLab, "gitlab.com", Token{Type: TokenTypePAT, AccessToken: "other-host"}, false); err != nil {
			t.Fatalf("Save for another host: %v", err)
		}
		if strings.Contains(readHosts(t, dir), "pat-unsaved") {
			t.Error("the unsaved PAT must not be persisted by a later Save")
		}
		if tok, _ := mustLoad(t, WithFilePath(dir)); tok.AccessToken != "oauth-saved" {
			t.Errorf("expected the saved OAuth token on disk, got type=%s", tok.Type)
		}
	})

	t.Run("first login", func(t *testing.T) {
		dir := t.TempDir()
		s := WithFilePath(dir)
		breakHostsWrites(t, s, dir)
		if _, err := s.Save(context.Background(), ProviderGitHub, "github.com", Token{AccessToken: "unsaved"}, false); err == nil {
			t.Fatal("expected the hosts.yml write to fail")
		}
		if _, _, err := s.Load(context.Background(), ProviderGitHub, "github.com"); !errors.Is(err, ErrNotFound) {
			t.Errorf("expected ErrNotFound after a failed first Save, got %v", err)
		}
	})

	t.Run("keyring marker", func(t *testing.T) {
		dir := t.TempDir()
		kr := newMapKeyring()
		mustSave(t, WithFilePath(dir), Token{Type: TokenTypePAT, AccessToken: "file-saved", Username: "account-a"}, false)

		s := WithKeyringForTest(kr, dir)
		breakHostsWrites(t, s, dir)
		if _, err := s.Save(context.Background(), ProviderGitHub, "github.com", Token{Type: TokenTypeOAuth, AccessToken: "keyring-new", Username: "account-b"}, true); err == nil {
			t.Fatal("expected the hosts.yml marker write to fail")
		}
		// In memory the record again matches hosts.yml on disk.
		if tok, src := mustLoad(t, s); tok.AccessToken != "file-saved" || tok.Username != "account-a" || src != SourceFile {
			t.Errorf("expected the on-disk file credential, got type=%s user=%q src=%s", tok.Type, tok.Username, src)
		}
		// The slot was empty before, so the new token must not linger in it.
		if kr.has(ghSvc, "oauth") {
			t.Error("expected the new keyring token to be removed after the marker write failed")
		}
	})

	t.Run("same-type keyring replacement is rolled back", func(t *testing.T) {
		dir := t.TempDir()
		kr := newMapKeyring()
		s := WithKeyringForTest(kr, dir)
		mustSave(t, s, Token{Type: TokenTypeOAuth, AccessToken: "tok-a", Username: "account-a"}, true)

		breakHostsWrites(t, s, dir)
		_, err := s.Save(context.Background(), ProviderGitHub, "github.com", Token{Type: TokenTypeOAuth, AccessToken: "tok-b", Username: "account-b"}, true)
		if err == nil || errors.Is(err, ErrKeyringRollbackFailed) {
			t.Fatalf("expected a marker write failure with a clean rollback, got %v", err)
		}
		if got := kr.secrets[ghSvc+"/oauth"]; got != "tok-a" {
			t.Error("expected account-a's token to be back in the keyring")
		}
		for _, st := range []Store{s, WithKeyringForTest(kr, dir)} {
			if tok, src := mustLoad(t, st); tok.AccessToken != "tok-a" || src != SourceKeyring {
				t.Errorf("expected account-a's token, got src=%s", src)
			}
		}
	})

	rollbackFails := []struct {
		name  string
		setup func(kr *mapKeyring)
	}{
		{"restore write fails", func(kr *mapKeyring) { kr.setErrs = []error{nil, errors.New("keyring is locked")} }},
		{"previous value unreadable", func(kr *mapKeyring) { kr.getErr = errors.New("keyring is locked") }},
	}
	for _, tc := range rollbackFails {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			kr := newMapKeyring()
			s := WithKeyringForTest(kr, dir)
			mustSave(t, s, Token{Type: TokenTypeOAuth, AccessToken: "tok-a", Username: "account-a"}, true)

			breakHostsWrites(t, s, dir)
			tc.setup(kr)
			_, err := s.Save(context.Background(), ProviderGitHub, "github.com", Token{Type: TokenTypeOAuth, AccessToken: "tok-b", Username: "account-b"}, true)
			if !errors.Is(err, ErrKeyringRollbackFailed) {
				t.Fatalf("expected ErrKeyringRollbackFailed, got %v", err)
			}
			if msg := err.Error(); strings.Contains(msg, "tok-a") || strings.Contains(msg, "tok-b") || !strings.Contains(msg, "logout") {
				t.Errorf("error must advise logging out and must not include tokens, got: %v", err)
			}
		})
	}

	t.Run("removing the new token fails", func(t *testing.T) {
		dir := t.TempDir()
		kr := newMapKeyring()
		s := WithKeyringForTest(kr, dir)
		breakHostsWrites(t, s, dir)
		kr.deleteErr = errors.New("keyring is locked")
		if _, err := s.Save(context.Background(), ProviderGitHub, "github.com", Token{AccessToken: "tok-new"}, true); !errors.Is(err, ErrKeyringRollbackFailed) {
			t.Fatalf("expected ErrKeyringRollbackFailed, got %v", err)
		}
	})
}

func writeHosts(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "hosts.yml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Logout after an OAuth-only login, through the real keyring wrapper backed by
// go-keyring's mock: the empty PAT slot is a miss, so Delete must succeed.
func TestDeleteAfterOAuthOnlyLoginWithRealWrapper(t *testing.T) {
	zkeyring.MockInit()
	t.Cleanup(zkeyring.MockInit)
	dir := t.TempDir()
	s := WithKeyringForTest(defaultKeyring{}, dir)

	mustSave(t, s, Token{Type: TokenTypeOAuth, AccessToken: "oauth-only", Username: "octocat"}, true)
	if err := s.Delete(context.Background(), ProviderGitHub, "github.com"); err != nil {
		t.Fatalf("Delete after an OAuth-only login should succeed: %v", err)
	}
	if _, err := zkeyring.Get(ghSvc, "oauth"); !errors.Is(err, zkeyring.ErrNotFound) {
		t.Errorf("expected the OAuth token to be removed, got err=%v", err)
	}
	if _, _, err := s.Load(context.Background(), ProviderGitHub, "github.com"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected no credential after logout, got %v", err)
	}
}
