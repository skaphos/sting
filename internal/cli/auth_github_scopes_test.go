// SPDX-License-Identifier: MIT
package cli

import (
	"slices"
	"strings"
	"testing"
)

func TestGitHubOAuthScopesAreMinimal(t *testing.T) {
	if !slices.Equal(githubOAuthScopes, []string{"repo"}) {
		t.Fatalf("githubOAuthScopes = %v, want [repo]", githubOAuthScopes)
	}
	for _, s := range githubOAuthScopes {
		if s == "gist" || s == "read:org" {
			t.Errorf("scope %q is unused by sting and must not be requested", s)
		}
	}
}

func TestAuthGitHubHelpDisclosesRepoScope(t *testing.T) {
	long := authGitHubCmd.Long
	for _, want := range []string{"write access", "fine-grained personal access token", "read-only"} {
		if !strings.Contains(long, want) {
			t.Errorf("auth github help should mention %q:\n%s", want, long)
		}
	}
}
