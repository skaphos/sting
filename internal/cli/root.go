// SPDX-License-Identifier: MIT
// Package cli is the cobra command tree for the sting CLI: querying commits,
// running the MCP server, and installing/uninstalling the server into agent
// runtimes. Configuration is resolved with viper (defaults < config file < env
// < flags) so dedicated provider PATs can live in sting's own config rather
// than relying on ambient provider tokens.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/skaphos/sting/config"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// envPrefix namespaces environment overrides (e.g. STING_TOKEN, STING_WINDOW)
// so sting's PATs stay distinct from ambient provider tokens.
const envPrefix = "STING"

var (
	v             = viper.New()
	configFile    string
	configReadErr error
	// configReadPath names the file behind configReadErr so the failure can
	// point at it without echoing the parser's message, which may quote file
	// contents such as a token.
	configReadPath string
)

var rootCmd = &cobra.Command{
	Use:   "sting",
	Short: "Query a GitHub or GitLab user's commits over a time window",
	Long: "sting reports a GitHub or GitLab user's commits over a time window for an LLM agent or a terminal.\n\n" +
		"Run `sting query` (or supply query flags directly) to print a report, " +
		"`sting prs` for PR actions during a window, `sting inbox` for current personal work, " +
		"`sting mcp` to serve four read-only tools over stdio, " +
		"or `sting install` to register that server with your agent runtimes.",
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runQuery,
}

func init() {
	cobra.OnInitialize(initConfig)

	pf := rootCmd.PersistentFlags()
	pf.StringVar(&configFile, "config", "", "config file (default: search XDG/HOME for sting/config.yaml; never the working directory)")
	pf.String("token", "", "GitHub personal access token (overrides config/env)")
	pf.String("base-url", "", "GitHub Enterprise API base URL")
	pf.String("gitlab-token", "", "GitLab personal access token (overrides config/env)")
	pf.String("gitlab-base-url", "", "GitLab API v4 base URL")
	pf.Int("per-page", 100, "API page size (1-100)")
	pf.Int("max-commits", config.DefaultMaxCommits, "cap on returned commits (0 = unlimited)")
	pf.Bool("verbose", false, "report which credential each query used on stderr (never the credential itself)")

	bindPersistentFlags(v)

	registerQueryFlags(rootCmd)
	// Also register on the query subcommand so `sting query --author ...` works
	// with the exact same flag surface (and satisfies documented usage).
	registerQueryFlags(queryCmd)
	registerActivityFlags(activityCmd)
	registerPRFlags(prsCmd)
	registerInboxFlags(inboxCmd)

	rootCmd.AddCommand(inboxCmd, prsCmd, queryCmd, activityCmd, mcpCmd, installCmd, uninstallCmd, versionCmd, authCmd, initCmd)
}

// bindPersistentFlags binds the config-bearing persistent flags to their viper
// keys so flags win over env and file when set. It is separate from init so
// tests can bind a fresh viper and exercise real flag parsing end to end.
func bindPersistentFlags(vp *viper.Viper) {
	pf := rootCmd.PersistentFlags()
	must(vp.BindPFlag("token", pf.Lookup("token")))
	must(vp.BindPFlag("base_url", pf.Lookup("base-url")))
	must(vp.BindPFlag("gitlab_token", pf.Lookup("gitlab-token")))
	must(vp.BindPFlag("gitlab_base_url", pf.Lookup("gitlab-base-url")))
	must(vp.BindPFlag("per_page", pf.Lookup("per-page")))
	must(vp.BindPFlag("max_commits", pf.Lookup("max-commits")))
	must(vp.BindPFlag("verbose", pf.Lookup("verbose")))
}

// initConfig seeds defaults, wires environment overrides, and reads the config
// file. It runs after flag parsing via cobra.OnInitialize.
func initConfig() {
	configReadErr, configReadPath = nil, ""
	for key, val := range config.Defaults() {
		v.SetDefault(key, val)
	}

	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_", ".", "_"))
	v.AutomaticEnv()

	if configFile != "" {
		v.SetConfigFile(configFile)
	} else {
		v.SetConfigName("config")
		v.SetConfigType("yaml")
		for _, dir := range configSearchDirs() {
			v.AddConfigPath(dir)
		}
	}

	if err := v.ReadInConfig(); err != nil && !configMissing(err) {
		// A missing config file is fine (sting works from defaults/env/flags). A
		// file that exists but cannot be read is recorded rather than aborting
		// startup, so commands that never contact a provider (version, install,
		// init, auth) still run. Every command that sends a credential refuses
		// to continue (see configError): falling back to defaults would send a
		// token meant for an enterprise base_url to the public default host.
		configReadErr = err
		configReadPath = v.ConfigFileUsed()
		fmt.Fprintf(os.Stderr, "sting: warning: config file %s could not be read; check file syntax and access. Commands that contact GitHub or GitLab fail until it is fixed\n", configReadPath)
	}
}

// configError is the fail-closed gate for commands that send credentials: a
// config file that exists but could not be read or parsed is fatal. The
// parser's message is deliberately not included because it can quote the
// offending line, which may hold a token.
func configError() error {
	if configReadErr == nil {
		return nil
	}
	return fmt.Errorf("read config %s: check file syntax and access", configReadPath)
}

// configMissing reports whether err is "no config file found" from
// auto-discovery (ConfigFileNotFoundError). An explicit --config path that
// does not exist is NOT considered missing: the user named that file, so its
// absence is surfaced rather than silently ignored.
func configMissing(err error) bool {
	if configFile != "" {
		return false
	}
	var notFound viper.ConfigFileNotFoundError
	return errors.As(err, &notFound) || os.IsNotExist(err)
}

// configSearchDirs returns the directories searched for config.yaml, most
// specific first.
//
// The working directory is deliberately never searched, and relative entries
// are dropped (a relative XDG_CONFIG_HOME is invalid per the XDG spec and
// would resolve against it). `sting mcp` is launched by agent runtimes with a
// project checkout as its working directory and STING_TOKEN in its
// environment, so a config.yaml committed to that project could otherwise set
// base_url and receive the token. An explicit --config may still name any
// path.
func configSearchDirs() []string {
	var dirs []string
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" && filepath.IsAbs(xdg) {
		dirs = append(dirs, filepath.Join(xdg, "sting"))
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		dirs = append(dirs,
			filepath.Join(home, ".config", "sting"),
			filepath.Join(home, ".sting"),
		)
	}
	return dirs
}

// loadConfig unmarshals the resolved viper state into a validated Config.
func loadConfig() (config.Config, error) {
	if err := configError(); err != nil {
		return config.Config{}, err
	}
	var cfg config.Config
	if err := v.Unmarshal(&cfg); err != nil {
		return config.Config{}, fmt.Errorf("decode config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

// diagnostics returns the writer for verbose-only diagnostics: the command's
// stderr when verbose is on (flag, STING_VERBOSE, or config "verbose"), nil
// otherwise. Verbosity stays out of the public config.Config because it is an
// application concern, not a query default (ADR 0004). Stdout is never used:
// it carries evidence, and for `sting mcp` the protocol stream.
func diagnostics(cmd *cobra.Command) io.Writer {
	if !v.GetBool("verbose") {
		return nil
	}
	return cmd.ErrOrStderr()
}

// Execute runs the root command and exits with a shell-friendly status.
func Execute() {
	// Cobra's Print helpers otherwise default to stderr. Evidence belongs on
	// stdout so JSON remains pipeable, including before a partial-result error.
	rootCmd.SetOut(os.Stdout)
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "sting: "+err.Error())
		os.Exit(1)
	}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
