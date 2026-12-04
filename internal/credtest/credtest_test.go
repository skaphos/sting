// SPDX-License-Identifier: MIT

package credtest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	zkeyring "github.com/zalando/go-keyring"
)

func TestMain(m *testing.M) { os.Exit(Main(m)) }

func checkEnv(t *testing.T, home string) {
	t.Helper()
	for _, k := range []string{"HOME", "USERPROFILE"} {
		if got := os.Getenv(k); got != home {
			t.Errorf("%s = %q, want %q", k, got, home)
		}
	}
	if got, want := os.Getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"); got != want {
		t.Errorf("XDG_CONFIG_HOME = %q, want %q", got, want)
	}
	if got, want := os.Getenv("GH_CONFIG_DIR"), filepath.Join(home, ".config", "gh"); got != want {
		t.Errorf("GH_CONFIG_DIR = %q, want %q", got, want)
	}
}

// Main has already pointed every lookup at its own temporary directory.
func TestMainIsolatesEnvironment(t *testing.T) {
	home := os.Getenv("HOME")
	if !filepath.IsAbs(home) {
		t.Fatalf("unexpected HOME %q", home)
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("Main's directory should exist: %v", err)
	}
	checkEnv(t, home)
}

// Main refuses to run tests at all when it cannot create its directory.
func TestMainFailsWithoutTempDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(k, missing)
	}
	if got := Main(nil); got != 1 {
		t.Errorf("Main = %d, want 1", got)
	}
}

func TestIsolate(t *testing.T) {
	if err := zkeyring.Set("svc", "user", "leftover"); err != nil {
		t.Fatalf("mock Set: %v", err)
	}
	home := Isolate(t)
	checkEnv(t, home)
	if _, err := zkeyring.Get("svc", "user"); !errors.Is(err, zkeyring.ErrNotFound) {
		t.Errorf("expected a fresh mock keyring, got err=%v", err)
	}
}
