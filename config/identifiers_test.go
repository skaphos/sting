// SPDX-License-Identifier: MIT
package config

import (
	"strings"
	"testing"
	"time"
)

// resolveCase drives one identifier through a tool's resolve function. wantErr
// is a substring that must appear (naming the parameter); empty means valid.
type resolveCase struct {
	name    string
	run     func() error
	wantErr string
}

func TestIdentifierValidationAcrossTools(t *testing.T) {
	now := time.Now()
	cfg := Default()

	commits := func(provider, scope, org string, repos ...string) func() error {
		return func() error {
			_, err := cfg.Resolve(Request{Provider: provider, Author: "alice", Scope: scope, Org: org, Repos: repos}, now)
			return err
		}
	}
	activity := func(repo string) func() error {
		return func() error {
			_, err := cfg.ResolveActivity(ActivityRequest{Repo: repo}, now)
			return err
		}
	}
	prs := func(scope, org string, repos ...string) func() error {
		return func() error {
			_, err := cfg.ResolvePRs(PRRequest{Scope: scope, Org: org, Repos: repos}, now)
			return err
		}
	}
	inbox := func(scope, org string, repos ...string) func() error {
		return func() error {
			_, err := cfg.ResolvePRInbox(PRInboxRequest{Scope: scope, Org: org, Repos: repos})
			return err
		}
	}

	tests := []resolveCase{
		// GitHub commits: repo.
		{"commits github dotdot repo", commits("github", "repos", "", "owner/.."), `invalid github repo "owner/.."`},
		{"commits github dot repo", commits("github", "repos", "", "owner/."), `invalid github repo "owner/."`},
		{"commits github dot owner", commits("github", "repos", "", "./repo"), `invalid github repo "./repo"`},
		{"commits github dotdot owner", commits("github", "repos", "", "../repo"), `invalid github repo "../repo"`},
		{"commits github dotted repo ok", commits("github", "repos", "", "owner/my.repo"), ""},
		{"commits github dotgithub ok", commits("github", "repos", "", "owner/.github"), ""},
		{"commits github dotdot-prefixed ok", commits("github", "repos", "", "owner/..foo"), ""},
		{"commits github query char", commits("github", "repos", "", "owner/repo?x=1"), "invalid github repo"},
		{"commits github hash", commits("github", "repos", "", "owner/repo#frag"), "invalid github repo"},
		{"commits github percent", commits("github", "repos", "", "owner/%2e%2e"), "invalid github repo"},
		{"commits github backslash", commits("github", "repos", "", `owner\repo`), "invalid github repo"},
		{"commits github control char", commits("github", "repos", "", "owner/re\npo"), "invalid github repo"},
		{"commits github org dotdot", commits("github", "org", ".."), `invalid github org ".."`},
		{"commits github org ok", commits("github", "org", "acme"), ""},

		// GitHub repo activity.
		{"activity dotdot repo", activity("owner/.."), `invalid github repo "owner/.."`},
		{"activity dot repo", activity("owner/."), `invalid github repo "owner/."`},
		{"activity dot owner", activity("./repo"), `invalid github repo "./repo"`},
		{"activity dotted repo ok", activity("owner/my.repo"), ""},
		{"activity dotgithub ok", activity("owner/.github"), ""},
		{"activity query char", activity("owner/repo?x"), "invalid github repo"},

		// GitHub PRs and inbox share one resolver.
		{"prs dotdot repo", prs("repos", "", "owner/.."), `"owner/.."`},
		{"prs dot owner", prs("repos", "", "./repo"), `"./repo"`},
		{"prs dotdot org", prs("org", ".."), `organization ".."`},
		{"prs dotted repo ok", prs("repos", "", "owner/my.repo"), ""},
		{"prs dotgithub ok", prs("repos", "", "owner/.github"), ""},
		{"inbox dotdot repo", inbox("repos", "", "owner/.."), `"owner/.."`},
		{"inbox dotdot org", inbox("org", ".."), `".."`},
		{"inbox dotgithub ok", inbox("repos", "", "owner/.github"), ""},

		// GitLab projects and groups (nested paths contain '/').
		{"gitlab dotdot project", commits("gitlab", "repos", "", ".."), `invalid gitlab repos ".."`},
		{"gitlab dot project", commits("gitlab", "repos", "", "."), `invalid gitlab repos "."`},
		{"gitlab nested dotdot", commits("gitlab", "repos", "", "group/../proj"), `invalid gitlab repos "group/../proj"`},
		{"gitlab nested dot", commits("gitlab", "repos", "", "group/./proj"), `invalid gitlab repos "group/./proj"`},
		{"gitlab trailing dotdot", commits("gitlab", "repos", "", "group/.."), "not allowed"},
		{"gitlab empty repo", commits("gitlab", "repos", "", ""), "must not be empty"},
		{"gitlab whitespace repo", commits("gitlab", "repos", "", "   "), "must not be empty"},
		{"gitlab empty after valid repo", commits("gitlab", "repos", "", "group/proj", ""), "must not be empty"},
		{"commits github empty repo", commits("github", "repos", "", ""), "invalid github repo"},
		{"commits github whitespace repo", commits("github", "repos", "", "  "), "invalid github repo"},
		{"commits github empty after valid repo", commits("github", "repos", "", "owner/repo", ""), "invalid github repo"},
		{"gitlab leading slash", commits("gitlab", "repos", "", "/group/proj"), "must not be empty"},
		{"gitlab trailing slash", commits("gitlab", "repos", "", "group/proj/"), "must not be empty"},
		{"gitlab doubled slash", commits("gitlab", "repos", "", "group//proj"), "must not be empty"},
		{"gitlab query char", commits("gitlab", "repos", "", "group/proj?x=1"), "invalid gitlab repos"},
		{"gitlab hash", commits("gitlab", "repos", "", "group/proj#x"), "invalid gitlab repos"},
		{"gitlab percent", commits("gitlab", "repos", "", "group/%2e%2e"), "invalid gitlab repos"},
		{"gitlab backslash", commits("gitlab", "repos", "", `group\proj`), "invalid gitlab repos"},
		{"gitlab space", commits("gitlab", "repos", "", "group/sub group/proj"), "invalid gitlab repos"},
		{"gitlab control char", commits("gitlab", "repos", "", "group/pro\x00j"), "invalid gitlab repos"},
		{"gitlab group dotdot", commits("gitlab", "org", ".."), `invalid gitlab org ".."`},
		{"gitlab group nested dotdot", commits("gitlab", "org", "a/../b"), `invalid gitlab org "a/../b"`},
		{"gitlab group trailing slash", commits("gitlab", "org", "a/b/"), "must not be empty"},
		{"gitlab group query", commits("gitlab", "org", "a?b"), "invalid gitlab org"},
		{"gitlab nested project ok", commits("gitlab", "repos", "", "group/sub-group/my.proj"), ""},
		{"gitlab dot-prefixed project ok", commits("gitlab", "repos", "", "group/.github"), ""},
		{"gitlab numeric id ok", commits("gitlab", "repos", "", "12345"), ""},
		{"gitlab nested group ok", commits("gitlab", "org", "group/sub_group"), ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestResolveRejectsUnsafeRepoIdentifiers documents that a rejected repo value
// is named in the error together with the parameter it came from.
func TestResolveRejectsUnsafeRepoIdentifiers(t *testing.T) {
	_, err := Default().Resolve(Request{Provider: "gitlab", Author: "a", Scope: "repos", Repos: []string{"g/../p"}}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "repos") || !strings.Contains(err.Error(), "g/../p") {
		t.Fatalf("error should name parameter and value, got %v", err)
	}
}
