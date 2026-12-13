// SPDX-License-Identifier: MIT
package mcpserver

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/internal/commitclient"
	"github.com/skaphos/sting/internal/render"
	"github.com/skaphos/sting/model"
)

// GetPRsInput is the windowed PR tool input; omitted pointer fields inherit defaults.
type GetPRsInput struct {
	Provider    string   `json:"provider,omitempty" jsonschema:"github only"`
	Scope       string   `json:"scope,omitempty" jsonschema:"search (requires an author, an org, or repos) or org: paginated search, one request per results page, at most 1,000 PRs per query, records lack refs and requested reviewers; repos: lists each repo's PRs most recently updated first, at least 1 request per repo. time_basis any or closed adds at least 1 history request per candidate PR"`
	Author      string   `json:"author,omitempty" jsonschema:"PR author login; required for search unless an org or repos bound it"`
	Repos       []string `json:"repos,omitempty"`
	Org         string   `json:"org,omitempty" jsonschema:"organization; required for scope=org, and narrows scope=search to that org"`
	Since       string   `json:"since,omitempty" jsonschema:"start of window, RFC3339 or YYYY-MM-DD (UTC start of day); if omitted, window is used"`
	Until       string   `json:"until,omitempty" jsonschema:"end of window, RFC3339 or YYYY-MM-DD (a date covers the whole UTC day); defaults to now"`
	Window      string   `json:"window,omitempty"`
	State       string   `json:"state,omitempty" jsonschema:"current open, merged, closed-unmerged, or all (default)"`
	TimeBasis   string   `json:"time_basis,omitempty" jsonschema:"created, updated, merged, closed, or any (default); updated uses latest update only"`
	Role        string   `json:"role,omitempty" jsonschema:"author only"`
	Draft       *bool    `json:"draft,omitempty"`
	MaxPRs      *int     `json:"max_prs,omitempty"`
	MaxRequests *int     `json:"max_requests,omitempty" jsonschema:"cap provider requests for this call; defaults to 500, 0 is uncapped. A stop returns partial results with a request-budget disclosure: narrow the window or targets, or raise it"`
}

var collectPRs = func(ctx context.Context, cfg config.Config, q model.PRQuery, opts ...commitclient.Option) (model.PRResult, error) {
	c, err := commitclient.NewPR(cfg, opts...)
	if err != nil {
		return model.PRResult{}, err
	}
	return c.CollectPRs(ctx, q)
}

func (h *handler) getPRs(ctx context.Context, call *mcp.CallToolRequest, in GetPRsInput) (res *mcp.CallToolResult, out model.PRResult, err error) {
	defer func() {
		if recover() != nil {
			res = errorResult(fmt.Errorf("get_prs: internal error"))
			out = model.PRResult{}
			err = nil
		}
	}()
	q, err := h.cfg.ResolvePRs(config.PRRequest{Provider: in.Provider, Scope: in.Scope, Author: in.Author, Repos: in.Repos, Org: in.Org, Since: in.Since, Until: in.Until, Window: in.Window, State: in.State, TimeBasis: in.TimeBasis, Role: in.Role, Draft: in.Draft, MaxPRs: in.MaxPRs, MaxRequests: in.MaxRequests}, time.Now())
	if err != nil {
		return nil, model.PRResult{}, err
	}
	cctx, end := h.begin(ctx, call)
	defer end()
	out, err = collectPRs(cctx, h.cfg, q, h.report())
	if out.SchemaVersion != "" && deadlineHit(cctx, err) {
		out.Truncated = true
		out.Disclosures = append(withoutTimeoutFailures(out.Disclosures), h.deadlinePRDisclosure())
		err = nil
	}
	err = deadlineCause(cctx, err)
	if out.SchemaVersion == "" {
		return nil, out, err
	}
	return &mcp.CallToolResult{IsError: err != nil, Content: []mcp.Content{&mcp.TextContent{Text: render.PRsMarkdown(out)}}}, out, nil
}
