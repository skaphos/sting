// SPDX-License-Identifier: MIT
package ghclient

import (
	"strings"
	"testing"
)

// The request-budget recovery text is emitted for windowed PR activity and for
// the inbox. The inbox has no window to narrow, so the text must qualify it.
func TestRequestBudgetNextActionQualifiesWindowAndSearch(t *testing.T) {
	t.Parallel()
	got := prNextAction("request-budget")
	for _, want := range []string{"max_requests", "narrow the targets", "windowed PR activity"} {
		if !strings.Contains(got, want) {
			t.Errorf("next action omits %q: %q", want, got)
		}
	}
	if strings.Contains(got, "narrow the window or") {
		t.Errorf("next action points inbox callers at a window: %q", got)
	}
	// Org scope already discovers through org-qualified search, and search
	// scope applies the same window bounds, so switching scope saves nothing.
	if strings.Contains(got, "search scope") || strings.Contains(got, "scope=search") {
		t.Errorf("next action still advises a scope switch: %q", got)
	}
}
