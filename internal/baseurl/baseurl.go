// SPDX-License-Identifier: MIT
// Package baseurl checks provider API base URLs before a credential is sent to
// them. It is shared by config validation and both provider clients so every
// path that attaches a token applies the same rule.
package baseurl

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// Check reports whether raw is an acceptable provider API base URL for the
// named setting (for example "base_url"). An empty value is accepted: it means
// the provider's public default. Otherwise the URL must be absolute and use
// https, because sting attaches a bearer token to every request; plain http is
// allowed only for loopback hosts so local development and httptest servers
// keep working without putting a token on the network in cleartext.
//
// Errors name the setting but never echo the URL itself, which may carry
// userinfo credentials.
func Check(setting, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL", setting)
	}
	if u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s must be an absolute https URL (missing scheme or host)", setting)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopback(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("%s must use https: http is allowed only for loopback hosts (localhost, 127.0.0.0/8, ::1)", setting)
	default:
		return fmt.Errorf("%s must use https, got scheme %q", setting, u.Scheme)
	}
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
