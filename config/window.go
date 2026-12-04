// SPDX-License-Identifier: MIT
package config

import (
	"fmt"
	"strings"
	"time"
)

// resolveWindow applies shared precedence and normalizes successful windows to
// UTC. Validate before normalization to preserve input offsets in error messages.
func resolveWindow(sinceInput, untilInput, window, defaultWindow string, now time.Time) (time.Time, time.Time, error) {
	until := now
	if untilInput != "" {
		t, err := parseUntil(untilInput)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("until: %w", err)
		}
		until = t
	}
	var since time.Time
	if sinceInput != "" {
		t, err := ParseTime(sinceInput)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("since: %w", err)
		}
		since = t
	} else {
		if window == "" {
			window = defaultWindow
		}
		d, err := ParseWindow(window)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("window: %w", err)
		}
		since = until.Add(-d)
	}
	if since.After(until) {
		return time.Time{}, time.Time{}, fmt.Errorf("since (%s) is after until (%s)",
			since.Format(time.RFC3339), until.Format(time.RFC3339))
	}
	return since.UTC(), until.UTC(), nil
}

// parseUntil parses an upper window bound. Every downstream consumer treats
// Until as inclusive (comparisons use After, and the GitHub, GitLab and search
// qualifiers are inclusive), so a date-only value, which names a whole UTC day,
// resolves to the last instant of that day rather than its midnight start. A
// value with an explicit time is returned exactly as given.
func parseUntil(s string) (time.Time, error) {
	t, err := ParseTime(s)
	if err != nil {
		return t, err
	}
	if _, derr := time.Parse("2006-01-02", strings.TrimSpace(s)); derr == nil {
		return t.AddDate(0, 0, 1).Add(-time.Nanosecond), nil
	}
	return t, nil
}
