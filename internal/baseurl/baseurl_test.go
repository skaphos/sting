// SPDX-License-Identifier: MIT
package baseurl

import (
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	tests := []struct {
		raw    string
		wantOK bool
	}{
		{"", true},
		{"   ", true},
		{"https://ghe.example.com/api/v3/", true},
		{"HTTPS://ghe.example.com/api/v3/", true},
		{"http://127.0.0.1:8080/", true},
		{"http://127.5.6.7/", true},
		{"http://localhost:9000/api/v4", true},
		{"http://LOCALHOST/", true},
		{"http://[::1]:8080/", true},
		{"http://ghe.example.com/api/v3/", false},
		{"http://10.0.0.1/", false},
		{"http://localhost.example.com/", false},
		{"http://128.0.0.1/", false},
		{"ftp://ghe.example.com/", false},
		{"ghe.example.com/api/v3", false},
		{"://bad", false},
		{"http://\x7f/", false},
	}
	for _, tt := range tests {
		err := Check("base_url", tt.raw)
		if (err == nil) != tt.wantOK {
			t.Errorf("Check(%q) = %v, wantOK %v", tt.raw, err, tt.wantOK)
		}
		if err != nil && !strings.Contains(err.Error(), "base_url") {
			t.Errorf("Check(%q) error %q does not name the setting", tt.raw, err)
		}
	}
}

func TestCheckNeverEchoesURL(t *testing.T) {
	for _, raw := range []string{
		"http://user:private-password@ghe.example.com/",
		"https://user:private-password@example.com:invalid/",
		"ftp://user:private-password@example.com/",
	} {
		err := Check("gitlab_base_url", raw)
		if err == nil {
			t.Fatalf("Check(%q) = nil, want error", raw)
		}
		if strings.Contains(err.Error(), "private-password") {
			t.Errorf("Check error exposed userinfo: %v", err)
		}
	}
}
