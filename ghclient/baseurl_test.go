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

// TestNewTrimsBaseURL: baseurl.Check trims its input, so New must hand the
// same trimmed value to go-github. Otherwise a leading space passes the check
// and then fails go-github's parse with an error that quotes the raw URL,
// userinfo password included. A whitespace-only value selects the default.
func TestNewTrimsBaseURL(t *testing.T) {
	c, err := New("secret", " https://user:hunter2@ghe.example.com/api/v3/ ", 100)
	if err != nil {
		if strings.Contains(err.Error(), "hunter2") {
			t.Fatal("New error echoes the base URL password")
		}
		t.Fatalf("New(leading-space URL) = %v, want accepted after trimming", err)
	}
	if got := c.gh.BaseURL(); !strings.HasSuffix(got, "@ghe.example.com/api/v3/") {
		t.Error("BaseURL does not target the trimmed enterprise URL")
	}

	c, err = New("secret", "   ", 100)
	if err != nil {
		t.Fatalf("New(whitespace) = %v, want the public default", err)
	}
	if got := c.gh.BaseURL(); got != "https://api.github.com/" {
		t.Errorf("BaseURL = %q, want the public default", got)
	}
}
