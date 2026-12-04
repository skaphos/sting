// SPDX-License-Identifier: MIT

// Package credtest keeps tests away from the developer's real credentials.
// It is imported only by _test.go files, so it never ships in a binary.
//
// sting finds its credentials under XDG_CONFIG_HOME, or else the home
// directory (HOME, or USERPROFILE on Windows), and in the system keyring. A
// test that leaves any of those pointing at the real environment can read, or
// overwrite and delete, the developer's stored login. Every package whose
// tests can reach a credentials store should run them through Main, and tests
// that need their own empty state call Isolate.
package credtest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	zkeyring "github.com/zalando/go-keyring"
)

// homeEnv lists the variables sting uses to locate its config directory.
var homeEnv = []string{"HOME", "USERPROFILE"}

// Main runs the package's tests with HOME, USERPROFILE and XDG_CONFIG_HOME
// pointing at a throwaway directory, GH_CONFIG_DIR isolated, and the system
// keyring replaced by go-keyring's in-memory mock. Use it from TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(credtest.Main(m)) }
func Main(m *testing.M) int {
	dir, err := os.MkdirTemp("", "sting-credtest-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "credtest:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()

	for _, kv := range envFor(dir) {
		if err := os.Setenv(kv[0], kv[1]); err != nil {
			fmt.Fprintln(os.Stderr, "credtest:", err)
			return 1
		}
	}
	zkeyring.MockInit()
	return m.Run()
}

// Isolate gives one test its own empty home and config directories and a fresh
// mock keyring, restored when the test ends. It returns the home directory;
// sting's config directory is <home>/.config/sting.
func Isolate(t testing.TB) string {
	t.Helper()
	home := t.TempDir()
	for _, kv := range envFor(home) {
		t.Setenv(kv[0], kv[1])
	}
	zkeyring.MockInit()
	t.Cleanup(zkeyring.MockInit)
	return home
}

// envFor returns the environment that confines config lookups to home.
func envFor(home string) [][2]string {
	env := make([][2]string, 0, len(homeEnv)+2)
	for _, k := range homeEnv {
		env = append(env, [2]string{k, home})
	}
	return append(env,
		[2]string{"XDG_CONFIG_HOME", filepath.Join(home, ".config")},
		[2]string{"GH_CONFIG_DIR", filepath.Join(home, ".config", "gh")},
	)
}
