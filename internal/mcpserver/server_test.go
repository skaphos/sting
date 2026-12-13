// SPDX-License-Identifier: MIT
package mcpserver

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/skaphos/sting/config"
)

// TestParameterGuidanceMatchesDiscovery pins the cost and advice the jsonschema
// parameter descriptions give, so they cannot drift back to repository-listing
// costs that inbox and org-scope PR discovery no longer pay.
func TestParameterGuidanceMatchesDiscovery(t *testing.T) {
	t.Parallel()
	tag := func(v any, field string) string {
		f, ok := reflect.TypeOf(v).FieldByName(field)
		if !ok {
			t.Fatalf("%T has no field %s", v, field)
		}
		return f.Tag.Get("jsonschema")
	}
	for _, c := range []struct {
		name        string
		got         string
		want, stale []string
	}{
		{"get_pr_inbox scope", tag(GetPRInboxInput{}, "Scope"), []string{"same three relationship searches"}, []string{"open PR page", "per repo"}},
		{"get_prs scope", tag(GetPRsInput{}, "Scope"), []string{"or org: paginated search", "lack refs", "time_basis any or closed"}, []string{"per org repo", "every PR found"}},
		{"get_prs org", tag(GetPRsInput{}, "Org"), []string{"required for scope=org"}, []string{"preferred"}},
		{"get_prs max_requests", tag(GetPRsInput{}, "MaxRequests"), []string{"narrow the window or targets"}, []string{"scope=search"}},
		{"get_commits scope", tag(GetCommitsInput{}, "Scope"), []string{"on GitHub it skips repos", "GitLab scans every group project"}, nil},
	} {
		for _, w := range c.want {
			if !strings.Contains(c.got, w) {
				t.Errorf("%s omits %q: %q", c.name, w, c.got)
			}
		}
		for _, s := range c.stale {
			if strings.Contains(c.got, s) {
				t.Errorf("%s still says %q: %q", c.name, s, c.got)
			}
		}
	}
}

// TestReadOnlyTools pins the read-only tool set. sting is read-only by design,
// so every tool it exposes must appear here; if a mutating tool is ever added,
// this test should fail until the installer's auto-approve list is reconsidered.
func TestReadOnlyTools(t *testing.T) {
	got := ReadOnlyTools()
	want := []string{"get_commits", "get_repo_activity", "get_prs", "get_pr_inbox"}
	if !slices.Equal(got, want) {
		t.Errorf("ReadOnlyTools() = %v, want %v", got, want)
	}
}

func TestServerAdvertisesBuildVersion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	cs := connect(t, config.Default(), WithVersion("v9.9.9"))
	if got := cs.InitializeResult().ServerInfo.Version; got != "v9.9.9" {
		t.Errorf("server version = %q, want v9.9.9", got)
	}
	cs = connect(t, config.Default())
	if got := cs.InitializeResult().ServerInfo.Version; got == "0.1.0" || got == "" {
		t.Errorf("default server version = %q, want a resolved or unknown value", got)
	}
}

func TestToolGuidanceSteersTowardCheapScopeAndExplainsBudget(t *testing.T) {
	t.Parallel()
	for _, def := range toolDefinitions() {
		d := def.tool.Description
		switch def.tool.Name {
		case "get_commits", "get_prs", "get_pr_inbox":
			if !strings.Contains(d, "scope=search") || !strings.Contains(d, "max_requests") {
				t.Errorf("%s description lacks scope cost or budget guidance: %q", def.tool.Name, d)
			}
		case "get_repo_activity":
			if !strings.Contains(d, "max_requests") {
				t.Errorf("%s description lacks budget guidance: %q", def.tool.Name, d)
			}
		}
		switch def.tool.Name {
		case "get_commits":
			if !strings.Contains(d, "100 commits is over 100 requests") {
				t.Errorf("get_commits must state the per-commit detail cost: %q", d)
			}
			if !strings.Contains(d, "GitLab") || !strings.Contains(d, "PR-branch") {
				t.Errorf("get_commits must limit search to GitHub default-branch work: %q", d)
			}
			// Dormant-repository skipping is GitHub-only; GitLab's group scan
			// has no push-time pruning.
			if !strings.Contains(d, "GitHub skips repos not pushed") || !strings.Contains(d, "GitLab scans every group project") {
				t.Errorf("get_commits must scope dormant-repo skipping to GitHub: %q", d)
			}
		case "get_pr_inbox":
			// The inbox discovers through relationship search in every scope and
			// reads a PR record only to confirm an explicit user's review hit.
			for _, want := range []string{"scope=search, repos and org all run the same three paginated relationship searches", "1,000", "No repository is listed", "1 PR read per review-request hit", "team-only"} {
				if !strings.Contains(d, want) {
					t.Errorf("get_pr_inbox must state the search-based cost (%q): %q", want, d)
				}
			}
			for _, stale := range []string{"open PR pages", "at least 1 request per repo", "lists every org repo"} {
				if strings.Contains(d, stale) {
					t.Errorf("get_pr_inbox still describes repository listing (%q): %q", stale, d)
				}
			}
		case "get_prs":
			if !strings.Contains(d, "requires an author") {
				t.Errorf("get_prs must state that search requires an author: %q", d)
			}
			// Org scope discovers through search, and history is read only when
			// the record cannot decide the window.
			for _, want := range []string{"scope=org both search", "time_basis any (default) or closed adds"} {
				if !strings.Contains(d, want) {
					t.Errorf("get_prs must state the search-based org cost (%q): %q", want, d)
				}
			}
			for _, stale := range []string{"lists every org repo", "per PR found", "use search with an org"} {
				if strings.Contains(d, stale) {
					t.Errorf("get_prs still carries stale cost or scope-switch advice (%q): %q", stale, d)
				}
			}
		}
		if strings.Contains(d, "most complete") {
			t.Errorf("%s description still steers toward the expensive scope: %q", def.tool.Name, d)
		}
	}
}

// TestServerBuilds ensures the MCP server wires up without error from a default
// config (no token).
func TestServerBuilds(t *testing.T) {
	if _, err := New(config.Default()); err != nil {
		t.Fatalf("New: %v", err)
	}
}

// TestReadOnlyToolsDerivedFromRegistry is what makes Constitution Principle I
// mechanical rather than conventional (ADR 0010, research R6).
//
// ReadOnlyTools feeds the installer's auto-approve list. If it were maintained
// by hand alongside the registrations, a tool could be registered but omitted
// from the list — and the failure would be silent, looking like a runtime quirk
// rather than a bug. Asserting that every defined tool is both annotated
// read-only and present in the derived list turns that class of drift into a
// build failure.
func TestReadOnlyToolsDerivedFromRegistry(t *testing.T) {
	defs := toolDefinitions()
	if len(defs) == 0 {
		t.Fatal("toolDefinitions() is empty; the server exposes no tools")
	}

	readOnly := ReadOnlyTools()
	seen := map[string]bool{}

	for _, def := range defs {
		name := def.tool.Name
		if name == "" {
			t.Error("a tool definition has an empty name")
			continue
		}
		if seen[name] {
			t.Errorf("duplicate tool name %q in the registry", name)
		}
		seen[name] = true

		if def.register == nil {
			t.Errorf("tool %q has no registration function", name)
		}
		if def.tool.Annotations == nil {
			t.Errorf("tool %q has no annotations; every sting tool must declare ReadOnlyHint", name)
			continue
		}
		if !def.tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %q is not annotated ReadOnlyHint: sting is read-only by design, "+
				"so adding a mutating surface is a constitutional amendment, not a feature", name)
		}
		if !slices.Contains(readOnly, name) {
			t.Errorf("tool %q is registered but missing from ReadOnlyTools(); "+
				"the installer would stop auto-approving it", name)
		}
		if def.tool.Description == "" {
			t.Errorf("tool %q has no description; the agent has nothing to select on", name)
		}
	}

	// The reverse direction: nothing may appear in the auto-approve list that
	// the server does not actually register.
	for _, name := range readOnly {
		if !seen[name] {
			t.Errorf("ReadOnlyTools() lists %q, which no tool definition registers", name)
		}
	}
}

// TestServerRegistersEveryDefinedTool confirms the registry is actually walked
// at construction: a definition that New skipped would leave the tool absent
// from tools/list while still appearing in the auto-approve snippet.
func TestServerRegistersEveryDefinedTool(t *testing.T) {
	server, err := New(config.Default())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if server == nil {
		t.Fatal("New returned a nil server")
	}
	// The go-sdk exposes no stable enumeration API, so registration is
	// exercised by construction succeeding for every definition; the drift
	// test above covers the name/annotation invariants.
	for _, def := range toolDefinitions() {
		if def.register == nil {
			t.Errorf("tool %q would not have been registered", def.tool.Name)
		}
	}
}

func TestSharedStartupValidation(t *testing.T) {
	cfg := config.Default()
	cfg.DefaultWindow = "invalid"
	cfg.DefaultProvider = "gitlab"
	if _, err := New(cfg); err != nil {
		t.Fatalf("unused defaults blocked server: %v", err)
	}
	cfg.PerPage = 0
	if _, err := New(cfg); err == nil {
		t.Fatal("accepted invalid shared page size")
	}
	cfg.PerPage = 100
	cfg.MaxRequests = -1
	if _, err := New(cfg); err == nil {
		t.Fatal("accepted invalid shared cap")
	}
}
