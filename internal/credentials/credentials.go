// SPDX-License-Identifier: MIT

// Package credentials provides secure (keyring) + plaintext (explicit opt-in)
// storage for Sting authentication material.
//
// Each (provider, host) has at most one effective credential: the one written
// by the most recent Save. hosts.yml always records which one that is (the
// token itself for file storage, a token-less marker naming the token type for
// keyring storage), and Load follows that record, so an older login left in the
// other tier or under the other token type can never shadow a newer one.
//
// # Isolation Guarantee
//
// This package is deliberately isolated from the user's real GitHub CLI (gh)
// configuration:
//
//   - We never mutate the GH_CONFIG_DIR environment variable.
//   - We never use github.com/cli/go-gh/v2/pkg/config for writing credentials.
//     (That package only supports configuration via GH_CONFIG_DIR, which
//     creates too much risk of accidental leakage or corruption of
//     ~/.config/gh during development, testing, or error conditions.)
//   - All insecure (plaintext) credential storage is written exclusively
//     to Sting's own hosts.yml using our own minimal implementation.
//   - We never shell out to `gh auth token`, and we never silently adopt an
//     ambient GitHub token (GH_TOKEN / GITHUB_TOKEN or the gh CLI config
//     file). Consulting those ambient sources is strictly opt-in via
//     STING_ALLOW_AMBIENT_GITHUB_TOKEN, so a stored Sting credential is never
//     transparently replaced by whatever identity happens to live in the
//     surrounding shell.
//
// The design follows the same logical "hosts.<composite>" structure that gh
// uses for familiarity, but everything under Sting's own directory.
//
// This package is intentionally internal. The public config package remains
// focused on query defaults and does not grow auth token concerns.
package credentials

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	ghauth "github.com/cli/go-gh/v2/pkg/auth"
	"gopkg.in/yaml.v3"

	"github.com/skaphos/sting/internal/keyring"
)

// errKeyringDisabled is the synthetic error used when the keyring must not be
// written (file-only mode). Save treats it like an ordinary keyring failure so
// that it writes the plaintext file (or errors when secureOnly is set).
var errKeyringDisabled = errors.New("keyring backend disabled")

// ErrSecureStorageUnavailable marks a secureOnly Save that could not write the
// system keyring (no secret service, locked keyring, timeout). Nothing was
// stored: the caller must not fall back to plaintext without the user's consent.
var ErrSecureStorageUnavailable = errors.New("secure credential storage unavailable")

// ErrKeyringWriteIndeterminate accompanies ErrSecureStorageUnavailable when the
// keyring write timed out. The keyring backend cannot be cancelled, so the write
// may still complete after Save returns and overwrite the keyring slot of the
// same token type, while hosts.yml still describes the previous login. Callers
// must not tell the user the token was not saved; they should advise logging
// out and in again once the keyring responds.
var ErrKeyringWriteIndeterminate = errors.New("the keyring write timed out and may still complete")

// ErrStaleCredential marks a Save that stored the new credential, which is now
// the one Load returns for that host, but could not remove a credential an
// earlier login left in the system keyring. The old secret is no longer used,
// yet it still sits in the keyring, so callers should tell the user.
var ErrStaleCredential = errors.New("a previously stored credential could not be removed from the system keyring")

// ErrKeyringRollbackFailed marks a Save whose hosts.yml marker write failed
// after the keyring had already been written, and whose keyring slot could not
// be put back as it was. The keyring then holds the new token while hosts.yml
// still describes the previous login, so the user should log out and in again.
var ErrKeyringRollbackFailed = errors.New("the keyring could not be restored to its previous state")

// ErrNotFound marks a Load that found no credential at all. Callers branch on it
// with errors.Is to tell a genuine absence apart from a stored credential that
// exists but could not be read (locked keyring, unreadable file) — the case
// worth surfacing rather than quietly treating as anonymous.
var ErrNotFound = errors.New("no credential found")

// Provider identifies a source control system.
type Provider string

const (
	ProviderGitHub Provider = "github"
	ProviderGitLab Provider = "gitlab"
)

// TokenType distinguishes the kind of credential.
type TokenType string

const (
	TokenTypeOAuth TokenType = "oauth"
	TokenTypePAT   TokenType = "pat"
)

// Token represents a stored credential.
// For PATs, only AccessToken is populated.
// For OAuth, the full set may be present.
type Token struct {
	Type        TokenType
	AccessToken string
	Username    string // best-effort; populated after successful auth
}

// Source describes where a token came from (for status + messaging).
type Source string

const (
	SourceKeyring Source = "keyring"
	SourceFile    Source = "file"
	SourceEnv     Source = "environment" // legacy PATs from STING_TOKEN etc.
	SourceConfig  Source = "config"      // legacy PATs from config file (viper)
)

// Store is the main abstraction for credential lifecycle.
type Store interface {
	// Save persists a credential for the given provider + host, replacing any
	// credential stored earlier for it (either token type, either tier).
	// secureOnly=true forces an error wrapping ErrSecureStorageUnavailable
	// instead of falling back to plaintext (also wrapping
	// ErrKeyringWriteIndeterminate when the keyring write timed out and may yet
	// land). An error wrapping ErrStaleCredential
	// means the new credential was saved and is in effect, but an older one
	// could not be removed from the keyring.
	Save(ctx context.Context, provider Provider, host string, tok Token, secureOnly bool) (usedInsecure bool, err error)

	// Load returns the credential saved by the most recent Save for
	// (provider, host), and the Source so callers (e.g. auth status) can
	// produce appropriate messaging.
	Load(ctx context.Context, provider Provider, host string) (tok Token, src Source, err error)

	// Delete removes credentials for the given provider + host.
	// It attempts to clean both secure and insecure locations.
	Delete(ctx context.Context, provider Provider, host string) error

	// List returns known (provider, host) combinations that have stored credentials.
	// Useful for `auth status --all` or similar.
	List(ctx context.Context) ([]CredentialRef, error)
}

// CredentialRef is a lightweight reference returned by List.
type CredentialRef struct {
	Provider Provider
	Host     string
	Username string // may be empty
	Source   Source
}

// store implements Store using keyring (secure) + our own file-based
// hosts.yml (insecure fallback) under Sting's config directory.
type store struct {
	mu sync.RWMutex

	// keyringSvc returns the service name used in the keyring for a (provider, host).
	// It must incorporate both so that credentials for github.com and gitlab.com
	// (or multiple GHES instances) never collide in the system keyring.
	keyringSvc func(provider Provider, host string) string

	// kr is the backend used for secure storage. It is normally the real
	// (timeout-wrapped) keyring, but can be replaced for tests.
	kr KeyringBackend

	// fileOnly makes Save write the plaintext file and never the keyring. kr is
	// still used to remove a credential an earlier keyring login left behind,
	// so switching to file storage cannot leave an older secret in place.
	fileOnly bool

	// insecurePath is the directory we use for plaintext fallback storage.
	// We use hosts.yml with the same logical structure as gh.
	insecurePath string

	// hosts holds the in-memory representation of the hosts section
	// loaded from (or to be written to) hosts.yml.
	hosts map[string]map[string]string // composite -> {oauth_token, pat_token, user, ...}

	// loadErr records a failure to parse an existing hosts.yml at construction
	// time. When set, the store refuses to write (Save/Delete) so a corrupt or
	// unreadable file is never atomically replaced with a fresh (empty) map,
	// which would silently wipe every other stored credential.
	loadErr error
}

// defaultKeyringSvc returns the keyring service name for a (provider, host).
// It incorporates both so that credentials for different providers/hosts
// (e.g. github.com vs gitlab.com, or multiple GHES instances) never collide.
func defaultKeyringSvc(p Provider, h string) string { return "sting:" + compositeHost(p, h) }

// defaultStingDir returns Sting's config directory, creating it if necessary.
func defaultStingDir() (string, error) {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		stingDir := filepath.Join(xdg, "sting")
		if err := os.MkdirAll(stingDir, 0700); err != nil {
			return "", fmt.Errorf("cannot create sting config directory: %w", err)
		}
		return stingDir, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	stingDir := filepath.Join(home, ".config", "sting")
	if err := os.MkdirAll(stingDir, 0700); err != nil {
		return "", fmt.Errorf("cannot create sting config directory: %w", err)
	}
	return stingDir, nil
}

// newStore builds a store rooted at dir using the given keyring backend.
// A nil backend means file-only mode: the secure keyring is never consulted,
// which keeps behavior deterministic (used by NewInsecure and hermetic tests).
func newStore(dir string, kr KeyringBackend) *store {
	s := &store{
		keyringSvc:   defaultKeyringSvc,
		kr:           kr,
		insecurePath: dir,
	}
	// Load existing insecure hosts. A parse/read failure is remembered in
	// loadErr (not swallowed): the store then refuses to write so we never
	// clobber a file we could not fully read. Callers that surface errors
	// (New / NewInsecure) propagate loadErr to the user.
	if err := s.loadInsecureHosts(); err != nil {
		s.loadErr = err
		// Do not keep a partial/empty map around: it must never be written
		// over the on-disk file.
		s.hosts = nil
	}
	return s
}

// New creates a Store using the default discovery order:
// 1. Try secure keyring via our internal/keyring wrapper.
// 2. Fall back to our own hosts.yml (no env var mutation, no risk to gh config).
// The returned Store is safe for concurrent use.
func New() (Store, error) {
	dir, err := defaultStingDir()
	if err != nil {
		return nil, err
	}
	s := newStore(dir, defaultKeyring{})
	if s.loadErr != nil {
		return nil, fmt.Errorf("cannot use credentials file %s: %w", s.insecureHostsPath(), s.loadErr)
	}
	return s, nil
}

// NewInsecure creates a Store rooted at Sting's config directory that never writes
// to the system keyring: credentials are always written to the plaintext hosts.yml.
// This backs the `--insecure-storage` flag so it deterministically forces file
// storage instead of merely permitting fallback. The keyring is only touched to
// remove a credential that an earlier keyring login stored for the same host.
func NewInsecure() (Store, error) {
	dir, err := defaultStingDir()
	if err != nil {
		return nil, err
	}
	s := newStore(dir, defaultKeyring{})
	s.fileOnly = true
	if s.loadErr != nil {
		return nil, fmt.Errorf("cannot use credentials file %s: %w", s.insecureHostsPath(), s.loadErr)
	}
	return s, nil
}

// KeyringBackend is the minimal interface we need from a keyring implementation.
// This allows tests to inject a mock.
type KeyringBackend interface {
	Set(service, user, secret string) error
	Get(service, user string) (string, error)
	Delete(service, user string) error
}

// defaultKeyring is the production implementation that delegates to our
// timeout-wrapped internal/keyring package.
type defaultKeyring struct{}

func (defaultKeyring) Set(service, user, secret string) error {
	return keyring.Set(service, user, secret)
}

func (defaultKeyring) Get(service, user string) (string, error) {
	return keyring.Get(service, user)
}

func (defaultKeyring) Delete(service, user string) error {
	return keyring.Delete(service, user)
}

func normalizedTokenType(tok Token) TokenType {
	if tok.Type == TokenTypePAT {
		return TokenTypePAT
	}
	return TokenTypeOAuth
}

func tokenKey(tokType TokenType) string {
	if tokType == TokenTypePAT {
		return "pat_token"
	}
	return "oauth_token"
}

func tokenKeyringUser(tokType TokenType) string {
	if tokType == TokenTypePAT {
		return "pat"
	}
	return "oauth"
}

// compositeHost returns the key we use inside the ghconfig "hosts" map.
// Using "provider:host" keeps GitHub and GitLab (and multiple GHES instances) cleanly separated
// while still living inside the standard hosts structure that go-gh expects.
func compositeHost(provider Provider, host string) string {
	return string(provider) + ":" + host
}

// isKeyringMiss reports whether err is a benign "secret not present" result from
// the keyring (as opposed to a locked/unavailable backend or a timeout). A miss
// is expected and safe to fall through on; anything else means the credential
// may exist but is currently unreadable.
func isKeyringMiss(err error) bool {
	return err == nil || errors.Is(err, keyring.ErrNotFound)
}

// ambientGitHubTokenAllowed reports whether the caller has explicitly opted in
// to letting Sting consult ambient GitHub tokens (environment variables or the
// gh CLI config file). It is off by default to honor the isolation guarantee.
func ambientGitHubTokenAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("STING_ALLOW_AMBIENT_GITHUB_TOKEN"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ambientSource maps a go-gh token source string to our Source enum. Tokens read
// from environment variables (GH_TOKEN / GITHUB_TOKEN and the enterprise
// variants) map to SourceEnv; tokens read from the gh config file map to
// SourceConfig.
func ambientSource(source string) Source {
	if source == "oauth_token" {
		return SourceConfig
	}
	return SourceEnv
}

// otherTokenType returns the token type that is not t.
func otherTokenType(t TokenType) TokenType {
	if t == TokenTypePAT {
		return TokenTypeOAuth
	}
	return TokenTypePAT
}

// isKeyringMarker reports whether a hosts.yml entry is the token-less marker
// written by a keyring Save, i.e. the effective credential lives in the keyring.
func isKeyringMarker(entry map[string]string) bool {
	return entry != nil && entry["oauth_token"] == "" && entry["pat_token"] == "" && entry["token_type"] != ""
}

// fileToken returns the token stored in a hosts.yml entry, if any. The entry's
// token_type names the most recently saved type, so it wins when (from an older
// release) both token keys are present.
func fileToken(entry map[string]string) (Token, bool) {
	if entry == nil {
		return Token{}, false
	}
	first := TokenTypeOAuth
	if TokenType(entry["token_type"]) == TokenTypePAT {
		first = TokenTypePAT
	}
	for _, t := range []TokenType{first, otherTokenType(first)} {
		if tokStr := entry[tokenKey(t)]; tokStr != "" {
			return Token{Type: t, AccessToken: tokStr, Username: entry["user"]}, true
		}
	}
	return Token{}, false
}

// keyringLookupOrder returns the keyring slots Load may read for a host. A
// marker names the one type the last Save stored, and only that slot is read so
// a leftover credential of the other type can never stand in for it. Without a
// marker (no record at all) both slots are tried, OAuth first.
func keyringLookupOrder(entry map[string]string) []TokenType {
	if isKeyringMarker(entry) {
		return []TokenType{TokenType(entry["token_type"])}
	}
	return []TokenType{TokenTypeOAuth, TokenTypePAT}
}

// setEntry updates the hosts.yml entry for composite to describe tok as the
// host's only credential. With inFile the token itself is stored; otherwise
// the entry becomes a token-less keyring marker.
func (s *store) setEntry(composite string, tok Token, tokType TokenType, inFile bool) {
	if s.hosts == nil {
		s.hosts = make(map[string]map[string]string)
	}
	if s.hosts[composite] == nil {
		s.hosts[composite] = make(map[string]string)
	}
	entry := s.hosts[composite]
	delete(entry, "oauth_token")
	delete(entry, "pat_token")
	if inFile {
		entry[tokenKey(tokType)] = tok.AccessToken
	}
	entry["token_type"] = string(tokType)
	// Always reconcile the stored username to the new credential's owner.
	// Overwriting (or clearing) it prevents `auth status` from reporting a
	// stale account after re-authenticating as a different user.
	if tok.Username != "" {
		entry["user"] = tok.Username
	} else {
		delete(entry, "user")
	}
}

// snapshotEntry returns a copy of the hosts.yml entry for composite, or nil
// when there is none, for restoreEntry.
func (s *store) snapshotEntry(composite string) map[string]string {
	entry, ok := s.hosts[composite]
	if !ok {
		return nil
	}
	cp := make(map[string]string, len(entry))
	for k, v := range entry {
		cp[k] = v
	}
	return cp
}

// restoreEntry puts back an entry captured by snapshotEntry (nil removes it),
// so the in-memory record again matches what hosts.yml holds on disk.
func (s *store) restoreEntry(composite string, prev map[string]string) {
	if prev == nil {
		delete(s.hosts, composite)
		return
	}
	s.hosts[composite] = prev
}

// keyringSlot is what one keyring slot held before Save overwrote it.
type keyringSlot struct {
	secret  string
	present bool
	readErr error // non-nil: the previous contents are unknown
}

// readKeyringSlot reads the slot Save is about to overwrite.
func (s *store) readKeyringSlot(provider Provider, host string, t TokenType) keyringSlot {
	secret, err := s.kr.Get(s.keyringSvc(provider, host), tokenKeyringUser(t))
	switch {
	case err == nil:
		return keyringSlot{secret: secret, present: true}
	case isKeyringMiss(err):
		return keyringSlot{}
	default:
		return keyringSlot{readErr: err}
	}
}

// restoreKeyringSlot undoes Save's keyring write after the marker could not be
// written: it writes the previous secret back, or removes the slot if it was
// empty. It returns an error when that is not possible, including when the
// previous contents could not be read in the first place.
func (s *store) restoreKeyringSlot(provider Provider, host string, t TokenType, prev keyringSlot) error {
	svc, user := s.keyringSvc(provider, host), tokenKeyringUser(t)
	switch {
	case prev.readErr != nil:
		return fmt.Errorf("previous keyring value could not be read: %w", prev.readErr)
	case prev.present:
		if err := s.kr.Set(svc, user, prev.secret); err != nil {
			return fmt.Errorf("keyring restore (%s): %w", t, err)
		}
	default:
		if err := s.kr.Delete(svc, user); !isKeyringMiss(err) {
			return fmt.Errorf("keyring delete (%s): %w", t, err)
		}
	}
	return nil
}

// removeKeyringTokens deletes the given token types from the keyring for a
// host. A miss counts as success; any other failure is reported wrapped in
// ErrStaleCredential so the caller can tell the user an old secret remains.
func (s *store) removeKeyringTokens(provider Provider, host string, types ...TokenType) error {
	var errs []error
	for _, t := range types {
		if err := s.kr.Delete(s.keyringSvc(provider, host), tokenKeyringUser(t)); !isKeyringMiss(err) {
			errs = append(errs, fmt.Errorf("keyring delete (%s): %w", t, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w for %s/%s: %w", ErrStaleCredential, provider, host, errors.Join(errs...))
	}
	return nil
}

// Save implements Store.
//
// The hosts.yml record is written before any old credential is removed, so a
// failed write never loses the previous login, and once the record is written
// Load already returns the new credential even if the cleanup then fails.
func (s *store) Save(ctx context.Context, provider Provider, host string, tok Token, secureOnly bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	composite := compositeHost(provider, host)
	tokType := normalizedTokenType(tok)
	// Whether a credential is being replaced, and whether it lives in the
	// keyring; read before the entry is overwritten below. Cleanup is driven by
	// this record (as in Delete) so a host that never had a credential, or a
	// file-only user without a working keyring, never sees spurious failures.
	_, hadRecord := s.hosts[composite]
	hadKeyringCred := isKeyringMarker(s.hosts[composite])
	// setEntry edits the live in-memory record before hosts.yml is written; keep
	// a copy so a failed write can put it back and the unsaved credential is
	// neither returned by Load nor persisted by a later Save for another host.
	prevEntry := s.snapshotEntry(composite)

	// 1. Try secure storage first (keyring). File-only mode (no backend, or
	//    NewInsecure) is treated as a keyring failure so the file / secureOnly
	//    logic applies.
	err := errKeyringDisabled
	var prevSlot keyringSlot
	if s.kr != nil && !s.fileOnly {
		// Remember what the slot held so a failed marker write can put it back:
		// Set overwrites it, and Load reads it whenever the record names this type.
		prevSlot = s.readKeyringSlot(provider, host, tokType)
		err = s.kr.Set(s.keyringSvc(provider, host), tokenKeyringUser(tokType), tok.AccessToken)
	}
	if err != nil {
		if secureOnly {
			var timeout *keyring.TimeoutError
			if errors.As(err, &timeout) {
				return false, fmt.Errorf("%w: %w: %w", ErrSecureStorageUnavailable, ErrKeyringWriteIndeterminate, err)
			}
			return false, fmt.Errorf("%w: %w", ErrSecureStorageUnavailable, err)
		}

		// 2. Plaintext hosts.yml (strictly under sting dir).
		s.setEntry(composite, tok, tokType, true)
		if writeErr := s.saveInsecureHosts(); writeErr != nil {
			s.restoreEntry(composite, prevEntry)
			return false, fmt.Errorf("failed to write insecure hosts file: %w", writeErr)
		}
		// The file now holds the effective credential. Remove the one an earlier
		// keyring login stored so no older secret lingers in the keyring.
		if hadKeyringCred && s.kr != nil {
			return true, s.removeKeyringTokens(provider, host, TokenTypeOAuth, TokenTypePAT)
		}
		return true, nil
	}

	// Secure succeeded. Record a token-less marker in hosts.yml so List() can
	// report it and Load knows which keyring slot is current. We deliberately do
	// NOT store the token in the plaintext file, and drop any token an earlier
	// file login left there.
	s.setEntry(composite, tok, tokType, false)
	if writeErr := s.saveInsecureHosts(); writeErr != nil {
		s.restoreEntry(composite, prevEntry)
		if rbErr := s.restoreKeyringSlot(provider, host, tokType, prevSlot); rbErr != nil {
			return false, fmt.Errorf("failed to write hosts.yml marker: %w; %w for %s/%s: %w (the keyring holds the new token while hosts.yml still describes the previous login; run `sting auth logout` for this host and log in again)", writeErr, ErrKeyringRollbackFailed, provider, host, rbErr)
		}
		return false, fmt.Errorf("failed to write hosts.yml marker; the keyring was restored to its previous state: %w", writeErr)
	}

	// Remove the other token type's keyring slot so an older login of the other
	// kind (e.g. OAuth before a --with-token PAT) does not linger.
	if hadRecord {
		return false, s.removeKeyringTokens(provider, host, otherTokenType(tokType))
	}
	return false, nil
}

// Load implements Store. It follows the hosts.yml record written by the most
// recent Save: a token stored in the file wins outright; a keyring marker
// selects the one keyring slot it names.
func (s *store) Load(ctx context.Context, provider Provider, host string) (Token, Source, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry, hasEntry := s.hosts[compositeHost(provider, host)]

	// 1. A token in Sting's own hosts.yml was written by the latest Save (a
	//    keyring Save removes it), so it is the effective credential.
	if tok, ok := fileToken(entry); ok {
		return tok, SourceFile, nil
	}

	// 2. Keyring (secure). Skipped entirely without a backend.
	//    A genuine miss (ErrNotFound) is fine and we fall through; any other error
	//    means the keyring is present but unusable (locked, backend unavailable,
	//    timeout). We remember that so we can refuse to silently substitute an
	//    ambient identity for a Sting credential we know exists (see below).
	var keyringErr error
	if s.kr != nil {
		for _, t := range keyringLookupOrder(entry) {
			tokStr, err := s.kr.Get(s.keyringSvc(provider, host), tokenKeyringUser(t))
			if err == nil && tokStr != "" {
				return Token{
					Type:        t,
					AccessToken: tokStr,
				}, SourceKeyring, nil
			}
			if !isKeyringMiss(err) {
				keyringErr = err
			}
		}
	}

	// A marker entry with no in-file token means the real secret lives in the
	// keyring. If the keyring read failed above, the credential exists but we
	// cannot read it: fail loudly rather than falling through to an ambient
	// token, which would silently switch the caller's identity.
	if hasEntry && keyringErr != nil {
		return Token{}, "", fmt.Errorf("a stored credential for %s/%s exists but the keyring is unavailable: %w", provider, host, keyringErr)
	}

	// 3. Ambient GitHub tokens (GH_TOKEN / GITHUB_TOKEN or the gh CLI config
	//    file) are consulted ONLY when explicitly opted in. This preserves the
	//    isolation guarantee (ADR 0002): by default Sting uses only its own
	//    managed credential and never adopts the surrounding shell's identity.
	//    We deliberately use TokenFromEnvOrConfig (never TokenForHost) so we do
	//    not shell out to `gh auth token`.
	if provider == ProviderGitHub && ambientGitHubTokenAllowed() {
		if token, source := ghauth.TokenFromEnvOrConfig(host); token != "" {
			return Token{
				Type:        TokenTypeOAuth,
				AccessToken: token,
			}, ambientSource(source), nil
		}
	}

	// If the keyring was unusable and we had no on-disk entry either, surface the
	// keyring error rather than a bare "not found" so operators can tell a locked
	// keyring apart from a genuinely absent credential.
	if keyringErr != nil {
		return Token{}, "", fmt.Errorf("no readable credential for %s/%s (keyring unavailable): %w", provider, host, keyringErr)
	}

	return Token{}, "", fmt.Errorf("%w for %s/%s", ErrNotFound, provider, host)
}

// Delete implements Store.
func (s *store) Delete(ctx context.Context, provider Provider, host string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	composite := compositeHost(provider, host)

	// A Sting credential always leaves a record in hosts.yml: either the token
	// itself (file storage) or a token-less marker (keyring storage). If there is
	// no such record we have nothing to remove, so a broken or absent keyring
	// backend must not make logout spuriously fail.
	_, hasRecord := s.hosts[composite]

	// Delete from both secure and insecure locations, collecting real failures so
	// logout reports success only when the credential is actually gone. A keyring
	// miss (nothing stored under that user) counts as success. Keyring failures
	// are only fatal when a record exists (i.e. the token may still be present).
	var errs []error
	if s.kr != nil {
		errOAuth := s.kr.Delete(s.keyringSvc(provider, host), tokenKeyringUser(TokenTypeOAuth))
		errPAT := s.kr.Delete(s.keyringSvc(provider, host), tokenKeyringUser(TokenTypePAT))
		if hasRecord {
			if errOAuth != nil && !isKeyringMiss(errOAuth) {
				errs = append(errs, fmt.Errorf("keyring delete (oauth): %w", errOAuth))
			}
			if errPAT != nil && !isKeyringMiss(errPAT) {
				errs = append(errs, fmt.Errorf("keyring delete (pat): %w", errPAT))
			}
		}
	}

	if s.hosts != nil {
		if entry, ok := s.hosts[composite]; ok {
			delete(entry, "oauth_token")
			delete(entry, "pat_token")
			delete(entry, "token_type")
			delete(entry, "user")
			if len(entry) == 0 {
				delete(s.hosts, composite)
			}
			if err := s.saveInsecureHosts(); err != nil {
				errs = append(errs, fmt.Errorf("update hosts.yml: %w", err))
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("failed to fully remove credentials for %s/%s: %w", provider, host, errors.Join(errs...))
	}
	return nil
}

// List implements Store.
func (s *store) List(ctx context.Context) ([]CredentialRef, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var refs []CredentialRef

	if s.hosts == nil {
		return nil, nil
	}

	for composite, entry := range s.hosts {
		prov, h := ProviderGitHub, composite
		if idx := len("github:"); len(composite) > idx && composite[:idx] == "github:" {
			prov, h = ProviderGitHub, composite[idx:]
		} else if idx := len("gitlab:"); len(composite) > idx && composite[:idx] == "gitlab:" {
			prov, h = ProviderGitLab, composite[idx:]
		}

		src := SourceFile
		if entry["oauth_token"] == "" && entry["pat_token"] == "" {
			// Marker entry with no token in the file → the real credential is in the keyring.
			src = SourceKeyring
		}

		refs = append(refs, CredentialRef{
			Provider: prov,
			Host:     h,
			Username: entry["user"],
			Source:   src,
		})
	}

	return refs, nil
}

// --- Insecure hosts.yml handling (strictly scoped to Sting) ---

type hostsFile struct {
	Hosts map[string]map[string]string `yaml:"hosts,omitempty"`
}

func (s *store) insecureHostsPath() string {
	return filepath.Join(s.insecurePath, "hosts.yml")
}

func (s *store) loadInsecureHosts() error {
	path := s.insecureHostsPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.hosts = make(map[string]map[string]string)
			return nil
		}
		return err
	}

	var hf hostsFile
	if err := yaml.Unmarshal(data, &hf); err != nil {
		return err
	}

	if hf.Hosts == nil {
		s.hosts = make(map[string]map[string]string)
	} else {
		s.hosts = hf.Hosts
	}
	return nil
}

func (s *store) saveInsecureHosts() error {
	if s.insecurePath == "" {
		return nil
	}

	// Never overwrite a file we failed to parse at load time: the atomic rename
	// below would replace all existing credentials/markers with our fresh map,
	// silently destroying anything we could not read. Refuse instead.
	if s.loadErr != nil {
		return fmt.Errorf("refusing to overwrite credentials file that failed to load: %w", s.loadErr)
	}

	path := s.insecureHostsPath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	hf := hostsFile{Hosts: s.hosts}
	if hf.Hosts == nil {
		hf.Hosts = make(map[string]map[string]string)
	}

	data, err := yaml.Marshal(hf)
	if err != nil {
		return err
	}

	// Write atomically: a temp file in the same directory followed by a rename,
	// so a crash or a concurrent writer can never observe a half-written
	// (security-sensitive) credentials file.
	tmp, err := os.CreateTemp(dir, "hosts-*.yml.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op once the rename succeeds

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmpName, path)
}
