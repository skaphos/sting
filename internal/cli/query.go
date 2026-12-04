// SPDX-License-Identifier: MIT
package cli

import (
	"context"
	"strings"
	"time"

	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/internal/commitclient"
	"github.com/skaphos/sting/internal/render"
	"github.com/spf13/cobra"
)

// queryTimeout bounds the GitHub API round-trips for a single CLI query so a
// stalled connection cannot hang the command indefinitely.
const queryTimeout = 2 * time.Minute

// queryCmd implements the explicit `sting query` subcommand. It reuses the
// same runQuery and flag set as the root command's direct-invocation style
// (e.g. `sting --author foo`), so both forms work and the README example
// `sting query --author ...` is satisfied.
var queryCmd = &cobra.Command{
	Use:   "query",
	Short: "Query a GitHub or GitLab user's commits over a time window",
	Long: "Prints a Markdown or JSON commit report.\n\n" +
		"This is the primary CLI surface for ad-hoc queries; the identical " +
		"engine powers the MCP get_commits tool. All query flags are also " +
		"accepted directly on the root command for brevity.",
	Args: cobra.NoArgs,
	RunE: runQuery,
}

// registerQueryFlags attaches the per-query flags to cmd. They are local flags
// (not bound to viper) because they are request inputs that override the
// resolved config defaults for a single invocation.
func registerQueryFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.String("provider", "", "source control provider: github|gitlab")
	f.String("author", "", "provider username or author string whose commits to fetch (required)")
	f.String("since", "", "window start (RFC3339 or YYYY-MM-DD, UTC start of day); overrides --window")
	f.String("until", "", "window end (RFC3339 or YYYY-MM-DD; a date covers the whole UTC day); defaults to now")
	f.String("window", "", "look-back window when --since is unset (e.g. 7d, 2w, 48h)")
	f.String("scope", "", "discovery scope: search|repos|org")
	f.StringSlice("repos", nil, "owner/repo targets (scope=repos)")
	f.String("org", "", "organization login (scope=org)")
	f.StringP("format", "o", "", "output format: markdown|json")
	f.Bool("stats", false, "include per-commit additions/deletions")
	f.Bool("files", false, "include per-file change summaries")
	f.Bool("diffs", false, "include full file patches (implies --files)")
	f.Int("max-diff-bytes", 0, "per-commit patch byte cap when --diffs is set (0 = config default)")
	f.Int("max-requests", 0, "cap provider requests for this run (0 = uncapped; default from config)")
	f.Bool("prs", false, "also discover commits on open pull-request branches (scope=repos|org, GitHub only)")
}

func runQuery(cmd *cobra.Command, _ []string) error {
	f := cmd.Flags()
	author, _ := f.GetString("author")
	// With no author and no subcommand, show help rather than an error so a bare
	// `sting` is friendly.
	if strings.TrimSpace(author) == "" {
		return cmd.Help()
	}

	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	since, _ := f.GetString("since")
	until, _ := f.GetString("until")
	window, _ := f.GetString("window")
	provider, _ := f.GetString("provider")
	scope, _ := f.GetString("scope")
	repos, _ := f.GetStringSlice("repos")
	org, _ := f.GetString("org")
	format, _ := f.GetString("format")

	req := config.Request{
		Provider: provider,
		Author:   author,
		Since:    since,
		Until:    until,
		Window:   window,
		Scope:    scope,
		Repos:    repos,
		Org:      org,
	}
	if f.Changed("stats") {
		stats, _ := f.GetBool("stats")
		req.IncludeStats = &stats
	}
	if f.Changed("files") {
		files, _ := f.GetBool("files")
		req.IncludeFiles = &files
	}
	if f.Changed("diffs") {
		diffs, _ := f.GetBool("diffs")
		req.IncludeDiffs = &diffs
	}
	if f.Changed("max-diff-bytes") {
		maxDiffBytes, _ := f.GetInt("max-diff-bytes")
		req.MaxDiffBytes = &maxDiffBytes
	}
	if f.Changed("max-requests") {
		maxRequests, _ := f.GetInt("max-requests")
		req.MaxRequests = &maxRequests
	}
	if f.Changed("prs") {
		prs, _ := f.GetBool("prs")
		req.IncludePullRequests = &prs
	}

	q, err := cfg.Resolve(req, time.Now())
	if err != nil {
		return err
	}

	outFormat, err := render.Parse(pick(format, cfg.DefaultFormat))
	if err != nil {
		return err
	}

	client, err := commitclient.New(cfg, q, commitclient.WithCredentialReport(diagnostics(cmd)))
	if err != nil {
		return err
	}

	// Bound the GitHub round-trips so a hung connection cannot wedge the CLI.
	ctx, cancel := context.WithTimeout(cmd.Context(), queryTimeout)
	defer cancel()

	result, err := client.Collect(ctx, q)
	if err != nil {
		// A later-page or enrichment failure does not invalidate evidence already
		// gathered. Render it before returning the failure so callers receive both
		// the partial result and its attributable error.
		if len(result.Commits) > 0 || len(result.Skipped) > 0 {
			out, renderErr := render.Render(result, outFormat)
			if renderErr != nil {
				return renderErr
			}
			cmd.Println(out)
		}
		return err
	}

	out, err := render.Render(result, outFormat)
	if err != nil {
		return err
	}
	cmd.Println(out)
	return nil
}

func pick(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
