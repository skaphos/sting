// SPDX-License-Identifier: MIT
package config

import (
	"strings"
	"testing"
)

// TestValidateBaseURLRequiresHTTPS: both provider base URLs carry a bearer
// token, so cleartext http is accepted only for loopback hosts.
func TestValidateBaseURLRequiresHTTPS(t *testing.T) {
	tests := []struct {
		setting, url string
		wantOK       bool
	}{
		{"base_url", "https://ghe.example.com/api/v3/", true},
		{"base_url", "http://127.0.0.1:8080/", true},
		{"base_url", "http://localhost/", true},
		{"base_url", "http://[::1]:8080/", true},
		{"base_url", "http://ghe.example.com/api/v3/", false},
		{"base_url", "ftp://ghe.example.com/", false},
		{"gitlab_base_url", "https://gitlab.example.com/api/v4/", true},
		{"gitlab_base_url", "http://127.0.0.1:9000/api/v4/", true},
		{"gitlab_base_url", "http://gitlab.example.com/api/v4/", false},
	}
	for _, tt := range tests {
		cfg := Default()
		if tt.setting == "base_url" {
			cfg.BaseURL = tt.url
		} else {
			cfg.GitLabBaseURL = tt.url
		}
		err := cfg.Validate()
		if (err == nil) != tt.wantOK {
			t.Errorf("Validate(%s=%q) = %v, wantOK %v", tt.setting, tt.url, err, tt.wantOK)
		}
		if err != nil && !strings.Contains(err.Error(), tt.setting) {
			t.Errorf("Validate(%s=%q) error %q does not name the setting", tt.setting, tt.url, err)
		}
	}
}
