// SPDX-License-Identifier: MIT
// Package mcpserver exposes read-only commit, repository-activity, PR-activity,
// and personal-inbox tools over MCP, with shared registration and validation.
package mcpserver

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/internal/buildinfo"
	"github.com/skaphos/sting/internal/commitclient"
	"github.com/skaphos/sting/internal/render"
	"github.com/skaphos/sting/model"
)

// GetCommitsInput is the argument schema for the get_commits tool. The
// jsonschema descriptions are surfaced to the calling agent.
//
// The Include* flags are *bool (rather than bool) so that an explicit "false"
// from the client is distinguishable from an omitted field. Most omitted flags
// inherit server config; IncludeDiffs is the deliberate exception and defaults
// to false for MCP calls because of its API and output cost.
type GetCommitsInput struct {
	Provider     string   `json:"provider,omitempty" jsonschema:"source control provider: github (default) or gitlab"`
	Author       string   `json:"author" jsonschema:"provider username or author string whose commits to retrieve"`
	Since        string   `json:"since,omitempty" jsonschema:"start of window, RFC3339 or YYYY-MM-DD (UTC start of day); if omitted, window is used"`
	Until        string   `json:"until,omitempty" jsonschema:"end of window, RFC3339 or YYYY-MM-DD (a date covers the whole UTC day); defaults to now"`
	Window       string   `json:"window,omitempty" jsonschema:"look-back window when since is omitted, e.g. 7d, 2w, 48h; defaults to the server default"`
	Scope        string   `json:"scope,omitempty" jsonschema:"discovery scope: search (author search; global/public-only unless scoped by org or repos), repos (explicit repo list), or org (enumerate an org's repos). On GitHub, prefer search with org for \"my work in this org\": about 1-10 requests, but it finds only default-branch commits (up to 1000 matches, one request per page of results) and never unmerged PR-branch work. GitLab does not support search; use repos or org. repos costs at least 1 request per repo and every commit page is fetched; org costs at least 1 request per scanned repo: on GitHub it skips repos not pushed since a day before the window (disclosed as dormant-repos-skipped; not applied with include_prs), while GitLab scans every group project; use them for GitLab, when include_prs is needed, or when search reports incomplete or capped results"`
	Repos        []string `json:"repos,omitempty" jsonschema:"repository/project targets; required for scope=repos, and narrows GitHub scope=search to those repos (incl. private with access)"`
	Org          string   `json:"org,omitempty" jsonschema:"organization or GitLab group; required for scope=org, and scopes GitHub scope=search into that org (reaches private repos the token can access)"`
	IncludeStats *bool    `json:"include_stats,omitempty" jsonschema:"fetch per-commit line additions/deletions; GitHub uses extra API calls, GitLab uses commit-list stats"`
	IncludeFiles *bool    `json:"include_files,omitempty" jsonschema:"fetch per-file change summaries; uses extra commit-detail API calls"`
	IncludeDiffs *bool    `json:"include_diffs,omitempty" jsonschema:"opt in to bounded patch text for changed files; defaults to false, implies include_files, and uses extra API calls and tokens"`
	MaxDiffBytes int      `json:"max_diff_bytes,omitempty" jsonschema:"per-commit patch byte cap when include_diffs is true; defaults to server config"`
	MaxCommits   *int     `json:"max_commits,omitempty" jsonschema:"cap returned commits for this call; defaults to server config, set 0 only for an intentional exhaustive scan"`
	MaxRequests  *int     `json:"max_requests,omitempty" jsonschema:"cap provider requests for this call; defaults to the server default of 500; set 0 only for an intentional uncapped run. Reaching the cap stops gathering and returns what was collected, marked incomplete: narrow the window, raise max_requests, or on GitHub without include_prs switch to scope=search with org"`
	IncludePRs   *bool    `json:"include_prs,omitempty" jsonschema:"also discover commits on open pull-request branches (scope=repos or org, GitHub only); finds unmerged work that commit search and branch listing miss, at the cost of at least 1 extra request per repo plus 1 per open PR"`
}

// handler holds the dependencies shared across tool calls.
type handler struct {
	cfg config.Config
	// diag receives per-call credential reports; nil keeps the server silent.
	diag io.Writer
	// deadline is the soft per-call deadline (mcp_tool_timeout); 0 disables it.
	deadline time.Duration

	// serverVersion is the version advertised in the MCP initialize response.
	serverVersion string
}

// report returns the option that sends one tool call's credential report to
// the server's diagnostics writer.
func (h *handler) report() commitclient.Option {
	return commitclient.WithCredentialReport(h.diag)
}

// Option configures New.
type Option func(*handler)

// WithVersion sets the server version reported to MCP clients. When unset the
// version is resolved from the Go toolchain's build metadata.
func WithVersion(v string) Option {
	return func(h *handler) { h.serverVersion = v }
}

// version returns the configured server version, falling back to build
// metadata, and finally to "unknown" so the field is never empty.
func (h *handler) version() string {
	if h.serverVersion != "" {
		return h.serverVersion
	}
	if v := buildinfo.Resolve("", "", "").Version; v != "" {
		return v
	}
	return "unknown"
}

// WithDiagnostics sends one credential report line per tool call to w. It must
// be stderr (or a test buffer), never stdout: stdout is the protocol stream.
func WithDiagnostics(w io.Writer) Option {
	return func(h *handler) { h.diag = w }
}

// toolDefinition pairs a tool's declaration with the call that registers it.
// The registration is a closure because mcp.AddTool is generic over each tool's
// input and output types, which a single slice cannot express directly.
type toolDefinition struct {
	tool     *mcp.Tool
	register func(server *mcp.Server, tool *mcp.Tool, h *handler)
}

// toolDefinitions is the one place sting's MCP tools are declared. Both New
// (registration) and ReadOnlyTools (the installer auto-approve list) derive
// from it, so the two cannot drift: a tool cannot be registered without
// appearing in the auto-approve list, and the failure mode where a registered
// tool silently stops being auto-approved is structurally impossible.
//
// See ADR 0010. A drift test asserts every entry here carries ReadOnlyHint,
// which is what makes Constitution Principle I mechanical rather than
// conventional.
func toolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			tool: &mcp.Tool{
				Name: "get_commits",
				Description: "Retrieve a GitHub or GitLab user's commits over a time window. " +
					"Returns the commits as structured data plus a Markdown summary so " +
					"you can describe what the person has been working on. " +
					"On GitHub, for one person's default-branch work in an org, scope=search with org needs one request per page of matches (at most 10) but cannot see unmerged PR-branch work; " +
					"GitLab has no search scope. scope=org costs at least one request per repo scanned and more with include_prs; GitHub skips repos not pushed since a day before the window (disclosed; not with include_prs), GitLab scans every group project. " +
					"include_stats, include_files and include_diffs add at least one request per commit on GitHub (100 commits is over 100 requests), so size max_requests accordingly. " +
					"max_requests (default 500) caps provider requests; a stop returns partial results marked incomplete.",
				// The tool only reads from provider APIs; it never mutates anything.
				// OpenWorldHint is true because it reaches an external service.
				Annotations: &mcp.ToolAnnotations{
					ReadOnlyHint:  true,
					OpenWorldHint: boolPtr(true),
				},
			},
			register: func(server *mcp.Server, tool *mcp.Tool, h *handler) {
				mcp.AddTool(server, tool, h.getCommits)
			},
		},
		{
			tool: &mcp.Tool{
				Name: "get_repo_activity",
				Description: "Summarize what happened in a GitHub repository over a time window. " +
					"Returns the window's commits with full messages, the aggregate per-file change " +
					"set derived from comparing the window's boundary states, and a cost report. " +
					"Designed to stay cheap: the request count does not grow per commit. Use this " +
					"instead of get_commits with include_diffs when you want a repository's story " +
					"rather than one person's commits. Cost is a handful of requests; max_requests " +
					"(default 500) caps provider requests, and a stop returns partial results marked incomplete.",
				Annotations: &mcp.ToolAnnotations{
					ReadOnlyHint:  true,
					OpenWorldHint: boolPtr(true),
				},
			},
			register: func(server *mcp.Server, tool *mcp.Tool, h *handler) {
				mcp.AddTool(server, tool, h.getRepoActivity)
			},
		},
		{
			tool:     &mcp.Tool{Name: "get_prs", Description: "Report GitHub PR opening, merging, and unmerged-closure actions within an inclusive window. Search requires an author, an org, or repos to bound it; repos/org may omit the author. Defaults to all current states and all drafts. Uses budgeted lifecycle history and discloses coverage gaps. Unrestricted search is public-only. Cost: scope=search (requires an author, an org, or repos) and scope=org both search, one request per results page and at most 1,000 PRs per query; scope=repos lists each repo's PRs, at least 1 request per repo. time_basis any (default) or closed adds at least 1 lifecycle-history request per candidate PR; created, updated and merged read history only when a record leaves the PR's state or merge time unknown. max_requests (default 500) caps requests; a stop returns partial results with a request-budget disclosure: narrow the window or targets, or raise max_requests. Use get_pr_inbox for current work without a date cutoff. No optional detail enrichment or mutations.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(true)}},
			register: func(server *mcp.Server, tool *mcp.Tool, h *handler) { mcp.AddTool(server, tool, h.getPRs) },
		},
		{
			tool:     &mcp.Tool{Name: "get_pr_inbox", Description: "Find current open GitHub PRs authored by, assigned to, or directly requesting review from one user, without an age cutoff. Defaults to sting's authenticated user; drafts included. Team-only requests do not qualify. Search/repos/org scopes, bounded discovery and explicit incomplete evidence. Unrestricted search is public-only. Cost: scope=search, repos and org all run the same three paginated relationship searches (authored, assigned, review-requested), one request per results page and at most 1,000 PRs each; org adds an org: qualifier and a long repos list splits into more searches. No repository is listed. The default user costs 1 identity request and its review search matches direct requests only; an explicit user costs 1 PR read per review-request hit to rule out team-only requests. max_requests (default 500) caps requests; a stop returns partial results marked incomplete. No date/state/author/role inputs: use get_prs for activity during a window. Read-only summary; no provider actions.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(true)}},
			register: func(server *mcp.Server, tool *mcp.Tool, h *handler) { mcp.AddTool(server, tool, h.getPRInbox) },
		},
	}
}

// New builds an MCP server exposing sting's read-only tools, configured from
// cfg.
func New(cfg config.Config, opts ...Option) (*mcp.Server, error) {
	if cfg.PerPage < 1 || cfg.PerPage > 100 {
		return nil, fmt.Errorf("per_page must be 1-100")
	}
	if cfg.MaxRequests < 0 {
		return nil, fmt.Errorf("max_requests must be >= 0")
	}
	deadline, err := cfg.MCPToolDeadline()
	if err != nil {
		return nil, err
	}
	h := &handler{cfg: cfg, deadline: deadline}
	for _, opt := range opts {
		opt(h)
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:    "sting",
		Version: h.version(),
	}, nil)

	for _, def := range toolDefinitions() {
		def.register(server, def.tool, h)
	}

	return server, nil
}

// ReadOnlyTools lists the names of tools whose ReadOnlyHint is true. It is the
// single source of truth for which tools an installer may safely auto-approve,
// so the install permissions snippet cannot drift from what the server marks
// read-only. Every tool sting exposes is read-only by design.
//
// The list is derived from toolDefinitions rather than maintained by hand: with
// more than one tool, two hand-synchronized lists would fail silently, which is
// exactly what Principle I forbids.
func ReadOnlyTools() []string {
	defs := toolDefinitions()
	names := make([]string, 0, len(defs))
	for _, def := range defs {
		if def.tool.Annotations != nil && def.tool.Annotations.ReadOnlyHint {
			names = append(names, def.tool.Name)
		}
	}
	return names
}

func boolPtr(b bool) *bool { return &b }

// collectCommits resolves a client for q.Provider and collects the matching
// commits. It is a package variable (rather than a direct call inline in
// getCommits) so tests can substitute a panic-inducing implementation to
// exercise the getCommits panic-recovery path without depending on a real
// provider client.
var collectCommits = func(ctx context.Context, cfg config.Config, q model.Query, opts ...commitclient.Option) (model.Result, error) {
	client, err := commitclient.New(cfg, q, opts...)
	if err != nil {
		return model.Result{}, err
	}
	return client.Collect(ctx, q)
}

// getCommits is dispatched by the go-sdk in its own goroutine with no panic
// recovery of its own, so an unrecovered panic anywhere in the
// Resolve->commitclient->client->render chain would crash the whole
// long-lived stdio server. The deferred recover below converts such a panic
// into a tool-level error result instead.
//
// On failures before evidence gathering, the real error is returned as the
// handler's error value so the SDK does not marshal a fabricated empty result.
// A later failure returns an IsError tool result plus the populated structured
// output, preserving both the gathered evidence and the attributable failure.
func (h *handler) getCommits(ctx context.Context, call *mcp.CallToolRequest, in GetCommitsInput) (res *mcp.CallToolResult, out model.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res = errorResult(fmt.Errorf("get_commits: internal error: %v", r))
			out = model.Result{}
			err = nil
		}
	}()

	if err := h.cfg.Validate(); err != nil {
		return nil, model.Result{}, err
	}

	req := config.Request{
		Provider: in.Provider,
		Author:   in.Author,
		Since:    in.Since,
		Until:    in.Until,
		Window:   in.Window,
		Scope:    in.Scope,
		Repos:    in.Repos,
		Org:      in.Org,
	}
	if in.IncludeStats != nil {
		req.IncludeStats = in.IncludeStats
	}
	if in.IncludeFiles != nil {
		req.IncludeFiles = in.IncludeFiles
	}
	// Diffs are intentionally opt-in for MCP calls, independent of server config,
	// because they add provider requests and can substantially increase output.
	includeDiffs := false
	if in.IncludeDiffs != nil {
		includeDiffs = *in.IncludeDiffs
	}
	req.IncludeDiffs = &includeDiffs
	if in.MaxDiffBytes != 0 {
		req.MaxDiffBytes = &in.MaxDiffBytes
	}
	if in.MaxCommits != nil {
		req.MaxCommits = in.MaxCommits
	}
	if in.MaxRequests != nil {
		req.MaxRequests = in.MaxRequests
	}
	if in.IncludePRs != nil {
		req.IncludePullRequests = in.IncludePRs
	}

	q, rerr := h.cfg.Resolve(req, time.Now())
	if rerr != nil {
		return nil, model.Result{}, rerr
	}

	cctx, end := h.begin(ctx, call)
	defer end()
	result, colErr := collectCommits(cctx, h.cfg, q, h.report())
	// A deadline stop is a bounded result, not a failure: like a budget stop,
	// the evidence gathered so far is returned with a disclosure saying why it
	// stopped. A client cancellation leaves deadlineHit false and falls through.
	if result.SchemaVersion != "" && deadlineHit(cctx, colErr) {
		result.Truncated = true
		result.Disclosures = append(result.Disclosures, h.deadlineDisclosure())
		colErr = nil
	}
	colErr = deadlineCause(cctx, colErr)
	if colErr != nil {
		if len(result.Commits) > 0 || len(result.Skipped) > 0 {
			md := render.Markdown(result)
			return toolResult(md+"\nQuery stopped: "+colErr.Error(), result, true), result, nil
		}
		return nil, model.Result{}, colErr
	}

	return toolResult(render.Markdown(result), result, false), result, nil
}

// toolResult builds a tool result that carries text and, when the query failed
// after gathering evidence, the structured partial result too.
//
// Since v1.9 the go-sdk drops a handler's typed output when IsError is set, so
// a failed result has to attach its own structured content or callers lose the
// evidence. On success the SDK fills the field from the typed output after
// validating it against the tool's schema, so it is left unset here.
func toolResult(text string, out any, failed bool) *mcp.CallToolResult {
	res := &mcp.CallToolResult{
		IsError: failed,
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
	if failed {
		res.StructuredContent = out
	}
	return res
}

// errorResult reports a tool-level error back to the agent as text so it can
// self-correct, rather than surfacing a protocol error. It carries no structured
// content: there is no evidence to report, and an empty result would read as a
// query that found nothing.
func errorResult(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
	}
}
