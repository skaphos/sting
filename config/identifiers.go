// SPDX-License-Identifier: MIT
package config

import (
	"fmt"
	"regexp"
	"strings"
)

// glPathSegmentRe is the charset of one GitLab namespace or project path
// segment. GitLab paths are limited to letters, digits, '-', '_' and '.', and
// numeric project IDs are also accepted. Anything else (whitespace, '?', '#',
// '%', backslash, control characters) is rejected so a value can never alter
// the request path or query it is interpolated into.
var glPathSegmentRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// dotSegment reports whether s is a "." or ".." path segment. Both satisfy the
// GitHub repository-name charset but are resolved by URL path cleaning, which
// would steer a request to a different API path on the same host.
func dotSegment(s string) bool {
	return s == "." || s == ".."
}

// validateGitLabPath validates a GitLab project path or group path supplied as
// the named parameter. Nested groups legitimately contain '/', so the value is
// checked per segment: no empty segment (which also rules out leading,
// trailing and doubled slashes), no "." or ".." segment, and only the GitLab
// path charset within a segment.
func validateGitLabPath(param, value string) error {
	for _, seg := range strings.Split(value, "/") {
		switch {
		case seg == "":
			return fmt.Errorf("invalid gitlab %s %q: path segments must not be empty (no leading, trailing or doubled slash)", param, value)
		case dotSegment(seg):
			return fmt.Errorf("invalid gitlab %s %q: path segment %q is not allowed", param, value, seg)
		case !glPathSegmentRe.MatchString(seg):
			return fmt.Errorf("invalid gitlab %s %q: segment %q must match [A-Za-z0-9._-]", param, value, seg)
		}
	}
	return nil
}

// validateGitLabIdentifiers validates the GitLab group (org) and project
// (repos) values that reach the GitLab client's URL paths.
func validateGitLabIdentifiers(org string, repos []string) error {
	if org != "" {
		if err := validateGitLabPath("org", strings.TrimSpace(org)); err != nil {
			return err
		}
	}
	for _, repo := range repos {
		// Empty and whitespace-only entries are rejected here (the empty
		// segment rule) rather than later by the client, which could already
		// have fetched earlier repositories.
		if err := validateGitLabPath("repos", strings.TrimSpace(repo)); err != nil {
			return err
		}
	}
	return nil
}
