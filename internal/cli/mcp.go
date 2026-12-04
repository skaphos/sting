// SPDX-License-Identifier: MIT
package cli

import (
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skaphos/sting/internal/mcpserver"
	"github.com/spf13/cobra"
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Run the MCP server over stdio",
	Long: "Serves the read-only get_commits, get_repo_activity, get_prs, and get_pr_inbox tools over stdio for an LLM agent.\n\n" +
		"This is what `sting install` registers in each runtime. Stdout is owned by " +
		"the MCP protocol, so do not mix it with other output.",
	RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := loadPRConfig()
		if err != nil {
			return err
		}
		server, err := mcpserver.New(cfg, mcpserver.WithDiagnostics(diagnostics(cmd)), mcpserver.WithVersion(resolved().Version))
		if err != nil {
			return err
		}
		return server.Run(cmd.Context(), &mcp.StdioTransport{})
	},
}
