// SPDX-License-Identifier: MIT
package gitlabclient

import (
	"strings"
	"testing"
)

// TestNewRejectsCleartextRemoteBaseURL: the token is attached to every request,
// so http is refused unless the host is loopback.
func TestNewRejectsCleartextRemoteBaseURL(t *testing.T) {
	_, err := New("secret", "http://gitlab.example.com/api/v4/", 10)
	if err == nil || !strings.Contains(err.Error(), "gitlab_base_url must use https") {
		t.Fatalf("New(http remote) error = %v, want https requirement naming gitlab_base_url", err)
	}
	for _, ok := range []string{
		"https://gitlab.example.com/api/v4/",
		"http://127.0.0.1:9/api/v4/",
		"http://localhost:9/api/v4/",
		"http://[::1]:9/api/v4/",
	} {
		if _, err := New("secret", ok, 10); err != nil {
			t.Errorf("New(%q) = %v, want accepted", ok, err)
		}
	}
}
