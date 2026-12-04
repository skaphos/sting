// SPDX-License-Identifier: MIT
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/internal/credtest"
	"github.com/skaphos/sting/internal/mcpinstall"
	"github.com/skaphos/sting/model"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// isolateHome points HOME/USERPROFILE at a fresh temp dir, resets the mock
// keyring (credtest.Isolate), and clears the env vars that influence runtime
// auto-detection, so detection finds nothing unless the test creates marker
// files itself.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := credtest.Isolate(t)
	// Empty means "unset": config lookups fall back to the isolated home.
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GROK_CONFIG_DIR", "")
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	return home
}

// newCmd builds a bare cobra command wired with in/out/err buffers for direct
// RunE invocation, free of the global command tree's persistent state.
func newCmd() (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	cmd := &cobra.Command{Use: "test"}
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	return cmd, &out, &errBuf
}

func TestPick(t *testing.T) {
	if got := pick("value", "fb"); got != "value" {
		t.Errorf("pick(value) = %q, want value", got)
	}
	if got := pick("", "fb"); got != "fb" {
		t.Errorf("pick(empty) = %q, want fb", got)
	}
	if got := pick("   ", "fb"); got != "fb" {
		t.Errorf("pick(spaces) = %q, want fb", got)
	}
}

func TestDash(t *testing.T) {
	if got := dash(""); got != "-" {
		t.Errorf("dash(empty) = %q, want -", got)
	}
	if got := dash("x"); got != "x" {
		t.Errorf("dash(x) = %q, want x", got)
	}
}

func TestParseInstallScope(t *testing.T) {
	cases := []struct {
		in      string
		want    mcpinstall.Scope
		wantErr bool
	}{
		{"user", mcpinstall.ScopeUser, false},
		{"", mcpinstall.ScopeUser, false},
		{"project", mcpinstall.ScopeProject, false},
		{"PROJECT", mcpinstall.ScopeProject, false},
		{"bogus", 0, true},
	}
	for _, c := range cases {
		got, err := parseInstallScope(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseInstallScope(%q): expected error", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseInstallScope(%q): unexpected error %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("parseInstallScope(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestConfigMissing(t *testing.T) {
	if !configMissing(viper.ConfigFileNotFoundError{}) {
		t.Error("configMissing(ConfigFileNotFoundError) = false, want true")
	}
	notExist := &fs.PathError{Op: "open", Path: "/nope", Err: fs.ErrNotExist}
	if !configMissing(notExist) {
		t.Error("configMissing(PathError ErrNotExist) = false, want true")
	}
	if configMissing(errors.New("some parse error")) {
		t.Error("configMissing(unrelated) = true, want false")
	}
}

func TestConfigSearchDirs(t *testing.T) {
	home := isolateHome(t)
	dirs := configSearchDirs()
	// Without XDG_CONFIG_HOME, expect the two HOME-based dirs plus ".".
	wantHome1 := filepath.Join(home, ".config", "sting")
	wantHome2 := filepath.Join(home, ".sting")
	if !contains(dirs, wantHome1) || !contains(dirs, wantHome2) {
		t.Errorf("configSearchDirs() = %v, missing HOME dirs", dirs)
	}
	if dirs[len(dirs)-1] != "." {
		t.Errorf("configSearchDirs() last = %q, want .", dirs[len(dirs)-1])
	}

	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dirs = configSearchDirs()
	wantXDG := filepath.Join(xdg, "sting")
	if dirs[0] != wantXDG {
		t.Errorf("configSearchDirs() first = %q, want %q", dirs[0], wantXDG)
	}
}

func contains(s []string, want string) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}

func TestDesiredInstallEntry(t *testing.T) {
	// Empty override resolves to os.Executable().
	entry, err := desiredInstallEntry("")
	if err != nil {
		t.Fatalf("desiredInstallEntry(empty): %v", err)
	}
	if entry.Command == "" {
		t.Error("desiredInstallEntry(empty): empty command")
	}
	if len(entry.Args) != 1 || entry.Args[0] != "mcp" {
		t.Errorf("desiredInstallEntry args = %v, want [mcp]", entry.Args)
	}
	if !entry.Enabled {
		t.Error("desiredInstallEntry: not enabled")
	}

	// Explicit override is used verbatim (after trimming).
	entry, err = desiredInstallEntry("  /tmp/sting  ")
	if err != nil {
		t.Fatalf("desiredInstallEntry(override): %v", err)
	}
	if entry.Command != "/tmp/sting" {
		t.Errorf("desiredInstallEntry override = %q, want /tmp/sting", entry.Command)
	}
}

func TestRuntimeSelection(t *testing.T) {
	cmd, _, _ := newCmd()
	addRuntimeFlags(cmd)
	if err := cmd.Flags().Set("claude", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("grok", "true"); err != nil {
		t.Fatal(err)
	}
	sel := runtimeSelection(cmd)
	if len(sel.Explicit) != 2 {
		t.Fatalf("Explicit = %v, want 2 entries", sel.Explicit)
	}
	if sel.Explicit[0] != "claude" || sel.Explicit[1] != "grok" {
		t.Errorf("Explicit = %v, want [claude grok]", sel.Explicit)
	}

	// No flags set: empty Explicit (auto-detect).
	cmd2, _, _ := newCmd()
	addRuntimeFlags(cmd2)
	if sel := runtimeSelection(cmd2); len(sel.Explicit) != 0 {
		t.Errorf("Explicit = %v, want empty", sel.Explicit)
	}
}

func TestWriteInstallListTable(t *testing.T) {
	var buf bytes.Buffer
	rows := []listRow{
		{Name: "claude", Scope: "user", Path: "/home/x/.claude.json", State: "registered", Command: "/bin/sting"},
		{Name: "codex", Scope: "user", Path: "", State: "not registered"},
	}
	if err := writeInstallListTable(&buf, rows); err != nil {
		t.Fatalf("writeInstallListTable: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"NAME", "SCOPE", "PATH", "STATE", "COMMAND", "claude", "registered", "not registered"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}
	// Empty path/command rendered as dash.
	if !strings.Contains(out, "-") {
		t.Errorf("table output missing dash for empty fields:\n%s", out)
	}
}

func TestPrintClaudePermissionsBlock(t *testing.T) {
	var buf bytes.Buffer
	if err := printClaudePermissionsBlock(&buf); err != nil {
		t.Fatalf("printClaudePermissionsBlock: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "mcp__sting__get_commits") {
		t.Errorf("permissions block missing tool name:\n%s", out)
	}
}

func TestPrintManualSnippets(t *testing.T) {
	desired := mcpinstall.Entry{Command: "/bin/sting", Args: []string{"mcp"}, Enabled: true}

	// target "all": all runtimes plus the claude permissions block.
	var all bytes.Buffer
	if err := printManualSnippets(&all, "all", desired); err != nil {
		t.Fatalf("printManualSnippets(all): %v", err)
	}
	for _, name := range []string{"claude", "codex", "opencode", "grok"} {
		if !strings.Contains(all.String(), "# "+name) {
			t.Errorf("manual(all) missing # %s:\n%s", name, all.String())
		}
	}
	if !strings.Contains(all.String(), "mcp__sting__get_commits") {
		t.Error("manual(all) missing claude permissions block")
	}

	// Single runtime.
	var one bytes.Buffer
	if err := printManualSnippets(&one, "codex", desired); err != nil {
		t.Fatalf("printManualSnippets(codex): %v", err)
	}
	if !strings.Contains(one.String(), "# codex") {
		t.Errorf("manual(codex) missing snippet:\n%s", one.String())
	}
	if strings.Contains(one.String(), "# claude") {
		t.Error("manual(codex) should not include claude")
	}

	// Empty target defaults to all.
	var empty bytes.Buffer
	if err := printManualSnippets(&empty, "", desired); err != nil {
		t.Fatalf("printManualSnippets(empty): %v", err)
	}
	if !strings.Contains(empty.String(), "# claude") {
		t.Error("manual(empty) should default to all")
	}

	// Invalid target errors.
	var bad bytes.Buffer
	if err := printManualSnippets(&bad, "bogus", desired); err == nil {
		t.Error("printManualSnippets(bogus): expected error")
	}
}

// --- runInstall ---

func registerInstallFlags(cmd *cobra.Command) {
	addRuntimeFlags(cmd)
	cmd.Flags().String("scope", "user", "")
	cmd.Flags().String("command", "", "")
	cmd.Flags().String("manual", "", "")
	cmd.Flags().Lookup("manual").NoOptDefVal = "all"
}

func TestRunInstallNoRuntimeDetected(t *testing.T) {
	isolateHome(t)
	cmd, _, _ := newCmd()
	registerInstallFlags(cmd)
	err := runInstall(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "no MCP-capable runtime detected") {
		t.Fatalf("runInstall: got %v, want no-runtime error", err)
	}
}

func TestRunInstallManual(t *testing.T) {
	isolateHome(t)
	cmd, out, _ := newCmd()
	registerInstallFlags(cmd)
	if err := cmd.Flags().Set("manual", "all"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("command", "/tmp/x"); err != nil {
		t.Fatal(err)
	}
	if err := runInstall(cmd, nil); err != nil {
		t.Fatalf("runInstall(manual): %v", err)
	}
	if !strings.Contains(out.String(), "# claude") {
		t.Errorf("manual install missing snippets:\n%s", out.String())
	}
}

func TestRunInstallClaudeLifecycle(t *testing.T) {
	home := isolateHome(t)
	cfgPath := filepath.Join(home, ".claude.json")

	run := func() string {
		cmd, out, _ := newCmd()
		registerInstallFlags(cmd)
		if err := cmd.Flags().Set("claude", "true"); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Flags().Set("command", "/tmp/x"); err != nil {
			t.Fatal(err)
		}
		if err := runInstall(cmd, nil); err != nil {
			t.Fatalf("runInstall(claude): %v", err)
		}
		return out.String()
	}

	if got := run(); !strings.Contains(got, "registered") {
		t.Errorf("first install: got %q, want registered", got)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected %s written: %v", cfgPath, err)
	}
	if got := run(); !strings.Contains(got, "unchanged") {
		t.Errorf("second install: got %q, want unchanged", got)
	}

	// Change command -> updated.
	cmd, out, _ := newCmd()
	registerInstallFlags(cmd)
	if err := cmd.Flags().Set("claude", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("command", "/tmp/y"); err != nil {
		t.Fatal(err)
	}
	if err := runInstall(cmd, nil); err != nil {
		t.Fatalf("runInstall(updated): %v", err)
	}
	if !strings.Contains(out.String(), "updated") {
		t.Errorf("third install: got %q, want updated", out.String())
	}
}

func TestRunInstallInvalidScope(t *testing.T) {
	isolateHome(t)
	cmd, _, _ := newCmd()
	registerInstallFlags(cmd)
	if err := cmd.Flags().Set("scope", "bogus"); err != nil {
		t.Fatal(err)
	}
	if err := runInstall(cmd, nil); err == nil {
		t.Fatal("runInstall(bogus scope): expected error")
	}
}

// --- runInstallList ---

func TestRunInstallListTable(t *testing.T) {
	isolateHome(t)
	cmd, out, _ := newCmd()
	cmd.Flags().String("scope", "user", "")
	cmd.Flags().Bool("json", false, "")
	if err := runInstallList(cmd, nil); err != nil {
		t.Fatalf("runInstallList(table): %v", err)
	}
	for _, want := range []string{"NAME", "SCOPE", "PATH", "STATE"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list table missing %q:\n%s", want, out.String())
		}
	}
}

func TestRunInstallListJSON(t *testing.T) {
	isolateHome(t)
	cmd, out, _ := newCmd()
	cmd.Flags().String("scope", "user", "")
	cmd.Flags().Bool("json", false, "")
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}
	if err := runInstallList(cmd, nil); err != nil {
		t.Fatalf("runInstallList(json): %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, out.String())
	}
	if _, ok := doc["runtimes"]; !ok {
		t.Errorf("JSON output missing runtimes key: %v", doc)
	}
}

func TestRunInstallListStale(t *testing.T) {
	isolateHome(t)
	installClaude(t) // writes command "/tmp/x", which differs from os.Executable()

	cmd, out, _ := newCmd()
	cmd.Flags().String("scope", "user", "")
	cmd.Flags().Bool("json", false, "")
	if err := runInstallList(cmd, nil); err != nil {
		t.Fatalf("runInstallList(stale): %v", err)
	}
	if !strings.Contains(out.String(), "registered (stale)") {
		t.Errorf("list should report stale registration:\n%s", out.String())
	}
}

func TestRunInstallListProjectScope(t *testing.T) {
	isolateHome(t)
	cmd, out, _ := newCmd()
	cmd.Flags().String("scope", "project", "")
	cmd.Flags().Bool("json", false, "")
	if err := runInstallList(cmd, nil); err != nil {
		t.Fatalf("runInstallList(project): %v", err)
	}
	// Codex has no project scope, so it reports unsupported.
	if !strings.Contains(out.String(), "unsupported") {
		t.Errorf("project list should mark codex unsupported:\n%s", out.String())
	}
}

func TestRunInstallListInvalidScope(t *testing.T) {
	isolateHome(t)
	cmd, _, _ := newCmd()
	cmd.Flags().String("scope", "bogus", "")
	cmd.Flags().Bool("json", false, "")
	if err := runInstallList(cmd, nil); err == nil {
		t.Fatal("runInstallList(bogus scope): expected error")
	}
}

// --- runUninstall ---

func registerUninstallFlags(cmd *cobra.Command) {
	addRuntimeFlags(cmd)
	cmd.Flags().String("scope", "user", "")
	cmd.Flags().Bool("yes", false, "")
}

// installClaude writes a sting entry into the isolated HOME's claude config so
// uninstall has something to remove.
func installClaude(t *testing.T) {
	t.Helper()
	cmd, _, _ := newCmd()
	registerInstallFlags(cmd)
	if err := cmd.Flags().Set("claude", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("command", "/tmp/x"); err != nil {
		t.Fatal(err)
	}
	if err := runInstall(cmd, nil); err != nil {
		t.Fatalf("install setup: %v", err)
	}
}

func TestRunUninstallYes(t *testing.T) {
	isolateHome(t)
	installClaude(t)

	cmd, out, _ := newCmd()
	registerUninstallFlags(cmd)
	if err := cmd.Flags().Set("claude", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("yes", "true"); err != nil {
		t.Fatal(err)
	}
	if err := runUninstall(cmd, nil); err != nil {
		t.Fatalf("runUninstall(yes): %v", err)
	}
	if !strings.Contains(out.String(), "removed") {
		t.Errorf("uninstall(yes): got %q, want removed", out.String())
	}
}

func TestRunUninstallConfirmYes(t *testing.T) {
	isolateHome(t)
	installClaude(t)

	cmd, out, _ := newCmd()
	registerUninstallFlags(cmd)
	cmd.SetIn(strings.NewReader("y\n"))
	if err := cmd.Flags().Set("claude", "true"); err != nil {
		t.Fatal(err)
	}
	if err := runUninstall(cmd, nil); err != nil {
		t.Fatalf("runUninstall(confirm y): %v", err)
	}
	if !strings.Contains(out.String(), "removed") {
		t.Errorf("uninstall(confirm y): got %q, want removed", out.String())
	}
}

func TestRunUninstallConfirmNo(t *testing.T) {
	isolateHome(t)
	installClaude(t)

	cmd, out, _ := newCmd()
	registerUninstallFlags(cmd)
	cmd.SetIn(strings.NewReader("n\n"))
	if err := cmd.Flags().Set("claude", "true"); err != nil {
		t.Fatal(err)
	}
	if err := runUninstall(cmd, nil); err != nil {
		t.Fatalf("runUninstall(confirm n): %v", err)
	}
	if !strings.Contains(out.String(), "uninstall cancelled") {
		t.Errorf("uninstall(confirm n): got %q, want cancelled", out.String())
	}
}

func TestRunUninstallNothingPresent(t *testing.T) {
	isolateHome(t)
	cmd, _, _ := newCmd()
	registerUninstallFlags(cmd)
	if err := cmd.Flags().Set("claude", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("yes", "true"); err != nil {
		t.Fatal(err)
	}
	// No entry present -> no targets -> nil, no output.
	if err := runUninstall(cmd, nil); err != nil {
		t.Fatalf("runUninstall(nothing): %v", err)
	}
}

func TestRunUninstallNoRuntime(t *testing.T) {
	isolateHome(t)
	cmd, _, _ := newCmd()
	registerUninstallFlags(cmd)
	if err := runUninstall(cmd, nil); err == nil || !strings.Contains(err.Error(), "no MCP-capable runtime detected") {
		t.Fatalf("runUninstall: got %v, want no-runtime error", err)
	}
}

func TestRunUninstallInvalidScope(t *testing.T) {
	isolateHome(t)
	cmd, _, _ := newCmd()
	registerUninstallFlags(cmd)
	if err := cmd.Flags().Set("scope", "bogus"); err != nil {
		t.Fatal(err)
	}
	if err := runUninstall(cmd, nil); err == nil {
		t.Fatal("runUninstall(bogus scope): expected error")
	}
}

func TestRunUninstallUnsupportedScopeExplicit(t *testing.T) {
	isolateHome(t)
	cmd, _, _ := newCmd()
	registerUninstallFlags(cmd)
	if err := cmd.Flags().Set("codex", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("scope", "project"); err != nil {
		t.Fatal(err)
	}
	err := runUninstall(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("runUninstall(codex project): got %v, want unsupported-scope error", err)
	}
}

func TestRunInstallUnsupportedScopeExplicit(t *testing.T) {
	isolateHome(t)
	cmd, _, _ := newCmd()
	registerInstallFlags(cmd)
	if err := cmd.Flags().Set("codex", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("scope", "project"); err != nil {
		t.Fatal(err)
	}
	err := runInstall(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("runInstall(codex project): got %v, want unsupported-scope error", err)
	}
}

func TestConfirm(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"yes\n", true},
		{"y\n", true},
		{"n\n", false},
		{"", false},
		{"garbage\n", false},
	}
	for _, c := range cases {
		cmd, _, _ := newCmd()
		cmd.SetIn(strings.NewReader(c.in))
		got, err := confirm(cmd, "prompt: ")
		if err != nil {
			t.Errorf("confirm(%q): unexpected error %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("confirm(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// --- runQuery ---

// seedValidConfig replaces the package viper with one carrying a minimally
// valid config so loadConfig() succeeds, letting runQuery reach its later
// branches. It restores the original after the test.
func seedValidConfig(t *testing.T) {
	t.Helper()
	orig := v
	t.Cleanup(func() { v = orig })
	nv := viper.New()
	for k, val := range config.Defaults() {
		nv.SetDefault(k, val)
	}
	v = nv
}

func TestAuthStatusOutput_NoCredentials(t *testing.T) {
	isolateHome(t) // hermetic: don't read/write the developer's real ~/.config/sting
	cmd, out, _ := newCmd()

	// Force a clean credential store for this test
	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	err := runAuthStatus(cmd, nil)
	if err != nil {
		t.Fatalf("runAuthStatus returned error: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "Authentication status") {
		t.Errorf("expected status header in output, got:\n%s", output)
	}
}

func TestAuthStatusOutput_VariousStates(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(*testing.T)
		wantSubstr []string
	}{
		{
			name: "legacy github only",
			setup: func(t *testing.T) {
				t.Setenv("GH_CONFIG_DIR", t.TempDir())
				// Simulate legacy token via viper (the global v in root.go)
				v.Set("token", "legacy-gh-pat")
			},
			wantSubstr: []string{"Legacy token set via STING_TOKEN", "OVERRIDES"},
		},
		{
			name: "legacy gitlab only",
			setup: func(t *testing.T) {
				t.Setenv("GH_CONFIG_DIR", t.TempDir())
				v.Set("gitlab_token", "legacy-gl-pat")
			},
			wantSubstr: []string{"Legacy token set via STING_GITLAB_TOKEN", "OVERRIDES"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateHome(t)
			cmd, out, _ := newCmd()
			tc.setup(t)
			defer func() {
				v.Set("token", "")
				v.Set("gitlab_token", "")
			}()

			_ = runAuthStatus(cmd, nil)
			output := out.String()
			for _, want := range tc.wantSubstr {
				if !strings.Contains(output, want) {
					t.Errorf("output missing %q:\n%s", want, output)
				}
			}
		})
	}
}

// TestAuthLoginVerboseFormWired guards the verbose `sting auth login <provider>`
// spelling (SKA-467 / issue #43). Both `auth login github` and `auth login gitlab`
// must resolve, reuse the same RunE as the short `auth <provider>` form, and
// expose an identical flag surface.
func TestAuthLoginVerboseFormWired(t *testing.T) {
	cases := []struct {
		args      []string
		want      *cobra.Command
		shortForm *cobra.Command
		wantFlags []string
	}{
		{
			args:      []string{"auth", "login", "github"},
			want:      authLoginGitHubCmd,
			shortForm: authGitHubCmd,
			wantFlags: []string{"hostname", "web", "insecure-storage", "clipboard", "client-id", "client-secret"},
		},
		{
			args:      []string{"auth", "login", "gitlab"},
			want:      authLoginGitLabCmd,
			shortForm: authGitLabCmd,
			wantFlags: []string{"hostname", "with-token", "client-id", "client-secret", "clipboard", "web", "insecure-storage"},
		},
	}

	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			sub, _, err := rootCmd.Find(tc.args)
			if err != nil {
				t.Fatalf("rootCmd.Find(%v): %v", tc.args, err)
			}
			if sub != tc.want {
				t.Fatalf("%v resolved to %q, want the verbose login subcommand", tc.args, sub.Name())
			}
			// The verbose form must share the exact handler with the short form so
			// the two spellings cannot drift apart. Guard against a nil RunE first so
			// a missing handler produces a clear failure rather than relying on the
			// pointer comparison.
			if sub.RunE == nil || tc.shortForm.RunE == nil {
				t.Fatalf("%v: RunE is nil (verbose=%v, short=%v); both must be wired",
					tc.args, sub.RunE == nil, tc.shortForm.RunE == nil)
			}
			if reflect.ValueOf(sub.RunE).Pointer() != reflect.ValueOf(tc.shortForm.RunE).Pointer() {
				t.Errorf("%v RunE differs from the short `auth %s` form", tc.args, tc.want.Name())
			}
			for _, name := range tc.wantFlags {
				if sub.Flags().Lookup(name) == nil {
					t.Errorf("%v missing --%s flag", tc.args, name)
				}
			}
		})
	}
}

func TestRunQueryNoAuthorShowsHelp(t *testing.T) {
	isolateHome(t)
	cmd, out, _ := newCmd()
	cmd.Short = "test command"
	registerQueryFlags(cmd)
	if err := runQuery(cmd, nil); err != nil {
		t.Fatalf("runQuery(no author): %v", err)
	}
	if out.Len() == 0 {
		t.Error("runQuery(no author): expected help output")
	}
}

// TestQuerySubcommandWiredWithFlags guards the `sting query` subcommand: it must
// stay reachable from the root command and expose the full query flag surface,
// so the subcommand or any of its flags cannot be silently removed or renamed.
func TestQuerySubcommandWiredWithFlags(t *testing.T) {
	// queryCmd is wired into rootCmd (and its flags registered) by init().
	sub, _, err := rootCmd.Find([]string{"query"})
	if err != nil {
		t.Fatalf("rootCmd.Find([query]): %v", err)
	}
	if sub != queryCmd {
		t.Fatalf("`query` resolved to %q, want the query subcommand", sub.Name())
	}

	wantFlags := []string{
		"provider", "author", "since", "until", "window", "scope",
		"repos", "org", "format", "stats", "files", "diffs", "max-diff-bytes", "prs",
	}
	for _, name := range wantFlags {
		if sub.Flags().Lookup(name) == nil {
			t.Errorf("query subcommand missing --%s flag", name)
		}
	}

	// Help output renders the flag surface, so `sting query --help` shows the
	// documented flags to a user or agent.
	var out bytes.Buffer
	queryCmd.SetOut(&out)
	t.Cleanup(func() { queryCmd.SetOut(nil) })
	if err := queryCmd.Help(); err != nil {
		t.Fatalf("query help: %v", err)
	}
	help := out.String()
	for _, want := range []string{"--author", "--scope", "--format"} {
		if !strings.Contains(help, want) {
			t.Errorf("query help missing %q; got:\n%s", want, help)
		}
	}
}

func TestRunQueryInvalidFormat(t *testing.T) {
	isolateHome(t)
	seedValidConfig(t)
	cmd, _, _ := newCmd()
	registerQueryFlags(cmd)
	if err := cmd.Flags().Set("author", "octocat"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("format", "bogus"); err != nil {
		t.Fatal(err)
	}
	if err := runQuery(cmd, nil); err == nil {
		t.Fatal("runQuery(bogus format): expected error")
	}
}

func TestRunQueryInvalidScope(t *testing.T) {
	isolateHome(t)
	seedValidConfig(t)
	cmd, _, _ := newCmd()
	registerQueryFlags(cmd)
	if err := cmd.Flags().Set("author", "octocat"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("scope", "bogus"); err != nil {
		t.Fatal(err)
	}
	if err := runQuery(cmd, nil); err == nil {
		t.Fatal("runQuery(bogus scope): expected error")
	}
}

func TestRunQueryLoadConfigError(t *testing.T) {
	isolateHome(t)
	// Default package viper v has no defaults seeded here, so per_page is 0 and
	// Validate() fails inside loadConfig.
	orig := v
	t.Cleanup(func() { v = orig })
	v = viper.New()
	cmd, _, _ := newCmd()
	registerQueryFlags(cmd)
	if err := cmd.Flags().Set("author", "octocat"); err != nil {
		t.Fatal(err)
	}
	if err := runQuery(cmd, nil); err == nil {
		t.Fatal("runQuery(bad config): expected error")
	}
}

func TestRunQueryBudgetStopPrintsPartialCommits(t *testing.T) {
	isolateHome(t)
	seedValidConfig(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", "<"+srv.URL+r.URL.Path+"?page=2>; rel=\"next\"")
		_, _ = w.Write([]byte(`[{"sha":"collected","commit":{"author":{"date":"2026-07-20T00:00:00Z"},"message":"retained evidence"}}]`))
	}))
	defer srv.Close()
	v.Set("base_url", srv.URL+"/")
	v.Set("token", "fixture")

	cmd, out, _ := newCmd()
	cmd.SetContext(context.Background())
	registerQueryFlags(cmd)
	for name, value := range map[string]string{
		"author": "alice", "scope": "repos", "repos": "a/b",
		"max-requests": "1", "format": "json",
	} {
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatal(err)
		}
	}

	if err := runQuery(cmd, nil); err != nil {
		t.Fatalf("a bounded query must exit successfully: %v", err)
	}
	if !strings.Contains(out.String(), "collected") {
		t.Fatalf("CLI discarded collected evidence: %s", out.String())
	}
	if !strings.Contains(out.String(), model.DisclosureBudgetBounded) {
		t.Fatalf("CLI omitted the budget disclosure: %s", out.String())
	}
}

func TestRunQueryProviderFailurePrintsPartialCommits(t *testing.T) {
	isolateHome(t)
	seedValidConfig(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			http.Error(w, "outage", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", "<"+srv.URL+r.URL.Path+"?page=2>; rel=\"next\"")
		_, _ = w.Write([]byte(`[{"sha":"collected","commit":{"author":{"date":"2026-07-20T00:00:00Z"},"message":"retained evidence"}}]`))
	}))
	defer srv.Close()
	v.Set("base_url", srv.URL+"/")
	v.Set("token", "fixture")

	cmd, out, _ := newCmd()
	cmd.SetContext(context.Background())
	registerQueryFlags(cmd)
	for name, value := range map[string]string{
		"author": "alice", "scope": "repos", "repos": "a/b", "format": "json",
	} {
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatal(err)
		}
	}

	err := runQuery(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("provider failure = %v, want the later-page error", err)
	}
	if !strings.Contains(out.String(), "collected") {
		t.Fatalf("CLI discarded evidence gathered before the error: %s", out.String())
	}
}

func TestLoadConfigValid(t *testing.T) {
	seedValidConfig(t)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.PerPage != 100 {
		t.Errorf("PerPage = %d, want 100", cfg.PerPage)
	}
	if cfg.MaxCommits != config.DefaultMaxCommits {
		t.Errorf("MaxCommits = %d, want %d", cfg.MaxCommits, config.DefaultMaxCommits)
	}
}

// --- Execute / initConfig / must ---

func TestExecuteVersion(t *testing.T) {
	isolateHome(t)
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })
	os.Args = []string{"sting", "version"}
	// version's Run returns no error and does not call os.Exit, so Execute
	// returns cleanly.
	Execute()
}

func TestMustPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("must(err): expected panic")
		}
	}()
	must(errors.New("boom"))
}

func TestMustNoPanic(t *testing.T) {
	must(nil) // should not panic
}

func TestRunInit(t *testing.T) {
	isolateHome(t) // hermetic: no real HOME, no real keyring/config

	// Provide answers to any prompts (auth? no; install? no) so we never
	// attempt real OAuth flows or touch external state.
	cmd, out, _ := newCmd()
	cmd.SetIn(strings.NewReader("n\nn\n"))

	err := runInit(cmd, nil)
	if err != nil {
		t.Fatalf("runInit: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "Welcome to Sting") {
		t.Errorf("expected welcome message from init, got:\n%s", output)
	}
}

func TestRunInit_AlreadyHasGitHub(t *testing.T) {
	home := isolateHome(t) // hermetic

	// Seed a GitHub credential directly into the isolated sting hosts.yml
	// so the "already authenticated" branch is taken deterministically
	// without any prompts or network.
	stingDir := filepath.Join(home, ".config", "sting")
	_ = os.MkdirAll(stingDir, 0700)
	hostsPath := filepath.Join(stingDir, "hosts.yml")
	hosts := `hosts:
  "github:github.com":
    oauth_token: "gho_seeded123"
    user: "octocat"
`
	_ = os.WriteFile(hostsPath, []byte(hosts), 0600)

	cmd, out, _ := newCmd()
	// Answer "n" to the (optional) install prompt that offerInstall may ask
	// even on the "already has creds" path.
	cmd.SetIn(strings.NewReader("n\n"))

	err := runInit(cmd, nil)
	if err != nil {
		t.Fatalf("runInit: %v", err)
	}
	if !strings.Contains(out.String(), "Welcome to Sting") {
		t.Errorf("expected welcome message")
	}
	if !strings.Contains(out.String(), "GitHub credentials found") {
		t.Errorf("expected 'already has GitHub' path, got:\n%s", out.String())
	}
}

// TestEnsureDefaultProviderNoTokenLeak covers the P1 finding: WriteConfig
// serializes viper's entire merged state, so a token sourced only from
// STING_TOKEN would leak into the plaintext config file. ensureDefaultProvider
// must persist only the provider key (and, for gitlab, default_scope) and
// never write token/gitlab_token to disk.
func TestEnsureDefaultProviderNoTokenLeak(t *testing.T) {
	home := isolateHome(t)
	t.Setenv("STING_TOKEN", "super-secret-pat")
	t.Setenv("STING_GITLAB_TOKEN", "super-secret-gitlab-pat")

	orig := v
	t.Cleanup(func() { v = orig })
	v = viper.New()
	origConfigFile := configFile
	t.Cleanup(func() { configFile = origConfigFile })
	configFile = ""
	initConfig() // mirrors real startup: seeds defaults and binds STING_* env vars

	if got := v.GetString("token"); got != "super-secret-pat" {
		t.Fatalf("test setup: viper token = %q, want env value (sanity check)", got)
	}

	ensureDefaultProvider("github")

	configPath := filepath.Join(home, ".config", "sting", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("expected config file written: %v", err)
	}
	content := string(data)
	if strings.Contains(content, "super-secret-pat") || strings.Contains(content, "super-secret-gitlab-pat") {
		t.Errorf("config file must never contain the token value, got:\n%s", content)
	}
	if strings.Contains(content, "token:") {
		t.Errorf("config file must never contain a token key, got:\n%s", content)
	}
	if !strings.Contains(content, "provider: github") {
		t.Errorf("config file missing provider key, got:\n%s", content)
	}
}

// TestEnsureDefaultProviderPreservesExistingConfig covers the P1 finding that
// WriteConfig rewrites the whole file, destroying comments and layout.
// ensureDefaultProvider must do a targeted update that leaves an existing
// comment (and unrelated keys) intact.
func TestEnsureDefaultProviderPreservesExistingConfig(t *testing.T) {
	home := isolateHome(t)
	dir := filepath.Join(home, ".config", "sting")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	original := "# hand-written note: do not remove\ndefault_org: acme\nprovider: github\n"
	if err := os.WriteFile(configPath, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}

	orig := v
	t.Cleanup(func() { v = orig })
	v = viper.New()

	ensureDefaultProvider("gitlab")

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "# hand-written note: do not remove") {
		t.Errorf("expected existing comment preserved, got:\n%s", content)
	}
	if !strings.Contains(content, "default_org: acme") {
		t.Errorf("expected unrelated key preserved, got:\n%s", content)
	}
	if !strings.Contains(content, "provider: gitlab") {
		t.Errorf("expected provider updated to gitlab, got:\n%s", content)
	}
}

// TestEnsureDefaultProviderGitLabSetsCompatibleScope covers the P1 finding
// that defaulting to gitlab without also changing default_scope leaves the
// built-in default_scope of "search", which config.Config.Validate now
// rejects for provider=gitlab, breaking every bare query. Setting gitlab as
// the provider must also pin a scope gitlab supports.
func TestEnsureDefaultProviderGitLabSetsCompatibleScope(t *testing.T) {
	home := isolateHome(t)

	orig := v
	t.Cleanup(func() { v = orig })
	v = viper.New()

	ensureDefaultProvider("gitlab")

	if got := v.GetString("default_scope"); got != "repos" {
		t.Errorf("v default_scope = %q, want repos", got)
	}

	configPath := filepath.Join(home, ".config", "sting", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("expected config file written: %v", err)
	}
	if !strings.Contains(string(data), "default_scope: repos") {
		t.Errorf("expected default_scope: repos written, got:\n%s", data)
	}
}

func TestEnsureDefaultProviderUpdatesExplicitConfig(t *testing.T) {
	home := isolateHome(t)
	origV, origConfigFile := v, configFile
	t.Cleanup(func() { v, configFile = origV, origConfigFile })
	v = viper.New()
	configFile = filepath.Join(t.TempDir(), "custom.yaml")
	original := "provider: github\ndefault_window: 14d\n"
	if err := os.WriteFile(configFile, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	v.SetConfigFile(configFile)
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}

	ensureDefaultProvider("gitlab")

	raw, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	for _, want := range []string{"provider: gitlab", "default_window: 14d", "default_scope: repos"} {
		if !strings.Contains(content, want) {
			t.Errorf("explicit config missing %q:\n%s", want, content)
		}
	}
	unexpected := filepath.Join(home, ".config", "sting", "config.yaml")
	if _, err := os.Stat(unexpected); !os.IsNotExist(err) {
		t.Errorf("init wrote unrelated default config %s: %v", unexpected, err)
	}
}

func TestEnsureDefaultProviderUpdatesLoadedFallbackConfig(t *testing.T) {
	home := isolateHome(t)
	origV, origConfigFile := v, configFile
	t.Cleanup(func() { v, configFile = origV, origConfigFile })
	v = viper.New()
	configFile = ""
	loadedPath := filepath.Join(home, ".sting", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(loadedPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loadedPath, []byte("provider: github\ndefault_org: acme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v.SetConfigFile(loadedPath)
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}

	ensureDefaultProvider("gitlab")

	raw, err := os.ReadFile(loadedPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	for _, want := range []string{"provider: gitlab", "default_org: acme", "default_scope: repos"} {
		if !strings.Contains(content, want) {
			t.Errorf("loaded config missing %q:\n%s", want, content)
		}
	}
	unexpected := filepath.Join(home, ".config", "sting", "config.yaml")
	if _, err := os.Stat(unexpected); !os.IsNotExist(err) {
		t.Errorf("init shadowed the loaded config with %s: %v", unexpected, err)
	}
}

func TestEnsureDefaultProviderCreatesExplicitMissingConfig(t *testing.T) {
	isolateHome(t)
	origV, origConfigFile := v, configFile
	t.Cleanup(func() { v, configFile = origV, origConfigFile })
	v = viper.New()
	configFile = filepath.Join(t.TempDir(), "nested", "custom.yaml")

	ensureDefaultProvider("github")

	raw, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatalf("explicit config was not created: %v", err)
	}
	if !strings.Contains(string(raw), "provider: github") {
		t.Fatalf("explicit config missing provider:\n%s", raw)
	}
}

// TestConfigMissingExplicitConfigFile covers the P2 finding: an explicit
// --config PATH that does not exist must be surfaced, not silently treated
// like ordinary auto-discovery "no config file found."
func TestConfigMissingExplicitConfigFile(t *testing.T) {
	origConfigFile := configFile
	t.Cleanup(func() { configFile = origConfigFile })

	notExist := &fs.PathError{Op: "open", Path: "/explicit/path.yaml", Err: fs.ErrNotExist}

	configFile = "/explicit/path.yaml"
	if configMissing(notExist) {
		t.Error("configMissing with explicit --config set: want false (must surface), got true")
	}
	if configMissing(viper.ConfigFileNotFoundError{}) {
		t.Error("configMissing with explicit --config set: want false even for ConfigFileNotFoundError")
	}

	configFile = ""
	if !configMissing(notExist) {
		t.Error("configMissing with auto-discovery (no --config): want true for a missing file")
	}
}

func TestInitSubcommandsExist(t *testing.T) {
	// init.go's init() already registers these subcommands; re-adding them here
	// would mutate global command state and risk duplicate registration under
	// -shuffle. Just verify the expected structure.
	if initGitHubCmd.Use != "github" || initGitLabCmd.Use != "gitlab" {
		t.Error("expected github and gitlab subcommands under init")
	}
}

func TestRunInitGitLab_NoCreds(t *testing.T) {
	isolateHome(t) // full hermetic isolation for sting's own config + keyring

	// GH_CONFIG_DIR is for gh library internals; isolate it too.
	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	// Answer "n" to any auth prompt + "n" to install prompt so we never
	// launch real device flows.
	cmd, out, _ := newCmd()
	cmd.SetIn(strings.NewReader("n\nn\n"))

	err := runInitGitLab(cmd, nil)
	if err != nil {
		t.Fatalf("runInitGitLab: %v", err)
	}
	if !strings.Contains(out.String(), "Welcome to Sting") {
		t.Errorf("expected init output for gitlab path")
	}
}

// --- GitLab auth command tests ---

func TestRunAuthGitLab_SelfHostedRequiresOwnApp(t *testing.T) {
	isolateHome(t)
	// Ensure clean globals for this test
	origID := authGitLabClientID
	origHost := authGitLabHostname
	origWithToken := authGitLabWithToken
	t.Cleanup(func() {
		authGitLabClientID = origID
		authGitLabHostname = origHost
		authGitLabWithToken = origWithToken
	})

	authGitLabClientID = ""
	authGitLabHostname = "gitlab.example.com"
	authGitLabWithToken = false

	cmd, out, _ := newCmd()

	err := runAuthGitLab(cmd, nil)
	if err == nil {
		t.Fatal("expected error when using default creds on self-hosted GitLab")
	}

	msg := err.Error()
	if !strings.Contains(msg, "Self-hosted GitLab detected") {
		t.Errorf("error should mention self-hosted detection, got: %v", err)
	}
	if !strings.Contains(msg, "gitlab.example.com") {
		t.Errorf("error should mention the hostname, got: %v", err)
	}
	if !strings.Contains(msg, "register an OAuth Application") {
		t.Errorf("error should instruct user to register their own app, got: %v", err)
	}
	if !strings.Contains(msg, "Device authorization grant flow") {
		t.Errorf("error should mention enabling device flow, got: %v", err)
	}

	// Output should be empty for error path (message is in the returned error)
	_ = out
}

func TestRunAuthStatus_WithStoredCredentials(t *testing.T) {
	home := isolateHome(t)

	// Seed directly into the isolated hosts.yml (hermetic, no keyring involvement,
	// matches what List() and status expect after our marker/keyring fixes).
	stingDir := filepath.Join(home, ".config", "sting")
	_ = os.MkdirAll(stingDir, 0700)
	hostsPath := filepath.Join(stingDir, "hosts.yml")
	hosts := `hosts:
  "github:github.com":
    oauth_token: "gho_test123"
    user: "octocat"
`
	_ = os.WriteFile(hostsPath, []byte(hosts), 0600)

	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	cmd, out, _ := newCmd()
	err := runAuthStatus(cmd, nil)
	if err != nil {
		t.Fatalf("runAuthStatus: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "github.com") && !strings.Contains(output, "Logged in") {
		t.Errorf("expected to see stored credential in status output, got:\n%s", output)
	}
}

func TestRunAuthGitLab_WithToken(t *testing.T) {
	// Isolate storage. Use --insecure-storage so the token is deterministically
	// written to the file backend (via NewInsecure) regardless of whether a real
	// keyring is available on the host (e.g. macOS/Windows CI).
	isolateHome(t)
	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	origWithToken := authGitLabWithToken
	origInsecure := authGitLabInsecure
	t.Cleanup(func() {
		authGitLabWithToken = origWithToken
		authGitLabInsecure = origInsecure
	})

	authGitLabWithToken = true
	authGitLabInsecure = true
	authGitLabHostname = "" // defaults to gitlab.com inside func

	cmd, out, _ := newCmd()
	cmd.SetIn(strings.NewReader("glpat-test-token-123\n"))

	err := runAuthGitLab(cmd, nil)
	if err != nil {
		t.Fatalf("runAuthGitLab --with-token failed: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "GitLab token stored in plaintext hosts.yml (insecure)") {
		t.Errorf("expected insecure storage message, got:\n%s", output)
	}
	if !strings.Contains(output, "Host: gitlab.com") {
		t.Errorf("expected host in output, got:\n%s", output)
	}
	if !strings.Contains(output, "sting auth status") {
		t.Errorf("expected status hint in output, got:\n%s", output)
	}
}

func TestRunAuthLogout_Idempotent(t *testing.T) {
	isolateHome(t) // hermetic: New() must not read a leaked real ~/.config/sting store
	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	origHost := authLogoutHostname
	t.Cleanup(func() {
		authLogoutHostname = origHost
	})

	authLogoutHostname = ""

	cmd, out, _ := newCmd()

	err := runAuthLogout(cmd, nil)
	if err != nil {
		t.Fatalf("runAuthLogout with no credentials should be idempotent: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "No credentials") && !strings.Contains(output, "Logged out") {
		t.Logf("logout no-op output: %s", output)
	}
}

func TestRunAuthLogout_SpecificProvider(t *testing.T) {
	isolateHome(t) // hermetic: New() must not read a leaked real ~/.config/sting store
	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	origHost := authLogoutHostname
	t.Cleanup(func() {
		authLogoutHostname = origHost
	})

	authLogoutHostname = ""

	cmd, out, _ := newCmd()

	err := runAuthLogout(cmd, []string{"github"})
	if err != nil {
		t.Fatalf("runAuthLogout github: %v", err)
	}
	_ = out
}

func TestRunAuthGitLab_WithToken_EmptyInput(t *testing.T) {
	isolateHome(t)
	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	orig := authGitLabWithToken
	t.Cleanup(func() { authGitLabWithToken = orig })
	authGitLabWithToken = true

	cmd, _, _ := newCmd()
	cmd.SetIn(strings.NewReader("\n\n")) // only whitespace

	err := runAuthGitLab(cmd, nil)
	if err == nil {
		t.Fatal("expected error for empty token on stdin")
	}
	if !strings.Contains(err.Error(), "no token provided on stdin") {
		t.Errorf("expected 'no token provided' error, got: %v", err)
	}
}

func TestRunAuthStatus_MultipleHosts(t *testing.T) {
	home := isolateHome(t)
	t.Setenv("GH_CONFIG_DIR", t.TempDir())

	// Seed the isolated hosts.yml directly so the test is fully hermetic and
	// never touches the system keyring (which is global, not HOME-scoped) — this
	// matches what List()/status read after the keyring-isolation fixes.
	stingDir := filepath.Join(home, ".config", "sting")
	_ = os.MkdirAll(stingDir, 0700)
	hosts := `hosts:
  "github:github.com":
    oauth_token: "main"
  "github:ghe.example.com":
    oauth_token: "enterprise"
`
	_ = os.WriteFile(filepath.Join(stingDir, "hosts.yml"), []byte(hosts), 0600)

	cmd, out, _ := newCmd()
	_ = runAuthStatus(cmd, nil)
	output := out.String()
	if !strings.Contains(output, "github.com") || !strings.Contains(output, "ghe.example.com") {
		t.Errorf("expected multiple hosts in status output, got:\n%s", output)
	}
}

func TestFetchGitLabUsername(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{
			name: "happy path",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer testtok" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"username": "alice"})
			},
			want: "alice",
		},
		{
			name: "non-200",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			want: "",
		},
		{
			name: "bad json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`not json`))
			},
			want: "",
		},
		{
			name: "missing username field",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "123"})
			},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(tc.handler)
			defer ts.Close()

			got := fetchGitLabUsername(ts.URL, "testtok")
			if got != tc.want {
				t.Errorf("fetchGitLabUsername() = %q, want %q", got, tc.want)
			}
		})
	}
}
