// SPDX-License-Identifier: MIT
package ghclient

import (
	"strings"
	"testing"
)

// TestNewRejectsCleartextRemoteBaseURL: the token is attached to every request,
// so http is refused unless the host is loopback.
func TestNewRejectsCleartextRemoteBaseURL(t *testing.T) {
	_, err := New("secret", "http://ghe.example.com/api/v3/", 100)
	if err == nil || !strings.Contains(err.Error(), "base_url must use https") {
		t.Fatalf("New(http remote) error = %v, want https requirement naming base_url", err)
	}
	for _, ok := range []string{
		"",
		"https://ghe.example.com/api/v3/",
		"http://127.0.0.1:9/",
		"http://localhost:9/",
		"http://[::1]:9/",
	} {
		if _, err := New("secret", ok, 100); err != nil {
			t.Errorf("New(%q) = %v, want accepted", ok, err)
		}
	}
}
