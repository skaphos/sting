// SPDX-License-Identifier: MIT
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/internal/commitclient"
	"github.com/skaphos/sting/model"
)

// stubCollectors replaces every collector for one test. Each stub calls before
// (which lets a test make all four tools panic), then returns a one-entry
// partial result alongside err.
func stubCollectors(t *testing.T, before func(), err error) {
	t.Helper()
	commits, activity, prs, inbox := collectCommits, collectActivity, collectPRs, collectPRInbox
	t.Cleanup(func() {
		collectCommits, collectActivity, collectPRs, collectPRInbox = commits, activity, prs, inbox
	})
	collectCommits = func(context.Context, config.Config, model.Query, ...commitclient.Option) (model.Result, error) {
		before()
		return model.Result{SchemaVersion: model.SchemaVersion, Count: 1, Commits: []model.Commit{{SHA: "kept"}}}, err
	}
	collectActivity = func(context.Context, config.Config, model.ActivityQuery, ...commitclient.Option) (model.ActivityResult, error) {
		before()
		return model.ActivityResult{SchemaVersion: model.ActivitySchemaVersion, Count: 1, Commits: []model.ActivityCommit{{SHA: "kept"}}}, err
	}
	collectPRs = func(context.Context, config.Config, model.PRQuery, ...commitclient.Option) (model.PRResult, error) {
		before()
		return model.PRResult{SchemaVersion: model.PRSchemaVersion, Count: 1, PRs: []model.PRActivityEntry{{}}}, err
	}
	collectPRInbox = func(context.Context, config.Config, model.PRInboxQuery, ...commitclient.Option) (model.PRInboxResult, error) {
		before()
		return model.PRInboxResult{SchemaVersion: model.PRInboxSchemaVersion, Count: 1, PRs: []model.PRInboxEntry{{}}}, err
	}
}

// TestFailedCallsTransmitStructuredEvidence goes through a real client session
// because the go-sdk decides what reaches the wire: since v1.9 it drops a
// handler's typed output when IsError is set, which calling the handlers
// directly cannot show.
func TestFailedCallsTransmitStructuredEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"success", nil},
		{"partial failure", errors.New("provider HTTP 500")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := connect(t, diagnosticsConfig(t))
			stubCollectors(t, func() {}, tc.err)
			for _, call := range diagnosticCalls {
				res, err := cs.CallTool(context.Background(), call)
				if err != nil {
					t.Fatalf("%s: %v", call.Name, err)
				}
				if res.IsError != (tc.err != nil) {
					t.Errorf("%s: IsError = %v", call.Name, res.IsError)
				}
				raw, err := json.Marshal(res.StructuredContent)
				if err != nil {
					t.Fatalf("%s: %v", call.Name, err)
				}
				var got struct {
					SchemaVersion string `json:"schema_version"`
					Count         int    `json:"count"`
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("%s: %v", call.Name, err)
				}
				if got.SchemaVersion == "" || got.Count != 1 {
					t.Errorf("%s: structured evidence lost: %s", call.Name, raw)
				}
				if firstText(res) == "" {
					t.Errorf("%s: text content lost", call.Name)
				}
			}
		})
	}
}

// TestPanicTransmitsNoStructuredContent: a recovered panic has no evidence, and
// a schema-shaped empty result would read as a query that found nothing.
func TestPanicTransmitsNoStructuredContent(t *testing.T) {
	cs := connect(t, diagnosticsConfig(t))
	stubCollectors(t, func() { panic("fixture panic") }, nil)
	for _, call := range diagnosticCalls {
		res, err := cs.CallTool(context.Background(), call)
		if err != nil {
			t.Fatalf("%s: %v", call.Name, err)
		}
		if !res.IsError || res.StructuredContent != nil {
			t.Errorf("%s: IsError=%v structured=%v, want an error with no structured content", call.Name, res.IsError, res.StructuredContent)
		}
	}
}
