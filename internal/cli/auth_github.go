// SPDX-License-Identifier: MIT
package cli

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/atotto/clipboard"
	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/cli/go-gh/v2/pkg/browser"
	"github.com/cli/oauth"
	oauthapi "github.com/cli/oauth/api"
	"github.com/skaphos/sting/internal/credentials"
	"github.com/spf13/cobra"
)

var authGitHubCmd = &cobra.Command{
	Use:   "github",
	Short: "Authenticate with GitHub using OAuth",
	Long: `Start the OAuth flow to authenticate with GitHub (recommended).

Official Skaphos/Sting OAuth App credentials are included, so this works out of the box
for github.com.

GitHub Enterprise Server (GHES):
  Use --hostname to target your enterprise instance.
  You will almost always need to register your own OAuth App on that GHES instance
  and pass the credentials using --client-id / --client-secret (or the corresponding
  environment variables).

  Example:
    sting auth github --hostname ghe.example.com \
      --client-id YOUR_GHES_CLIENT_ID \
      --client-secret YOUR_GHES_CLIENT_SECRET

By default uses the device authorization flow (no browser required on the machine running sting).
Use --web to force the browser-based flow instead.

Token permissions:
  sting only reads data, but GitHub's classic OAuth apps have no read-only scope
  for private repositories, so this login requests the broad "repo" scope. That
  scope also grants write access that sting never uses. If you want least
  privilege, skip OAuth and use a fine-grained personal access token with
  read-only repository permissions (Metadata, Contents, Pull requests) instead,
  supplied through the dedicated-token path (STING_TOKEN, --token, or the
  "token" config key).

Examples:
  sting auth github
  sting auth github --hostname ghe.example.com --web`,
	RunE: runAuthGitHub,
}

// githubOAuthScopes is the OAuth scope list requested by `sting auth github`.
// "repo" is the narrowest classic scope that reaches private repositories; it
// also grants write access that sting never uses. No other scope is needed:
// sting calls no gist, organization-membership, or team endpoints, and the org
// repository listing is covered by "repo".
var githubOAuthScopes = []string{"repo"}

var (
	authGitHubHostname     string
	authGitHubWeb          bool
	authGitHubInsecure     bool
	authGitHubClipboard    bool
	authGitHubClientID     string
	authGitHubClientSecret string
)

func init() {
	addAuthGitHubFlags(authGitHubCmd)
}

// addAuthGitHubFlags registers the GitHub auth flags on c. It is shared by both
// `sting auth github` and the verbose `sting auth login github` so the two forms
// expose an identical flag surface backed by the same package-level variables
// (only one of the two commands ever runs in a given invocation).
func addAuthGitHubFlags(c *cobra.Command) {
	c.Flags().StringVar(&authGitHubHostname, "hostname", "", "GitHub hostname to authenticate with (default: github.com)")
	c.Flags().BoolVarP(&authGitHubWeb, "web", "w", false, "Open a browser to authenticate instead of using the device flow")
	c.Flags().BoolVar(&authGitHubInsecure, "insecure-storage", false, "Save the token to plaintext hosts.yml instead of the system keyring")
	c.Flags().BoolVarP(&authGitHubClipboard, "clipboard", "c", false, "Copy the one-time code to the clipboard (device flow only)")

	// Allow overriding the OAuth app credentials (required for GHES bring-your-own apps).
	// Kept visible in --help so the GHES path is discoverable from either command form;
	// the detailed GHES guidance lives in `sting auth github --help`.
	c.Flags().StringVar(&authGitHubClientID, "client-id", "", "OAuth client ID (required for GitHub Enterprise Server)")
	c.Flags().StringVar(&authGitHubClientSecret, "client-secret", "", "OAuth client secret (required for GitHub Enterprise Server)")
}

// credentialStoreForStorage returns a credential store honoring the
// --insecure-storage choice: when insecure is true it returns a file-only store
// (NewInsecure) so the token is deterministically written to the plaintext
// hosts.yml file instead of the system keyring; otherwise it returns the default
// store (keyring preferred, automatic file fallback).
func credentialStoreForStorage(insecure bool) (credentials.Store, error) {
	if insecure {
		return credentials.NewInsecure()
	}
	return credentials.New()
}

//nolint:errcheck // fmt.Fprint* calls are for human CLI output; stdout write failures are not actionable here.
func runAuthGitHub(cmd *cobra.Command, _ []string) error {
	hostname := authGitHubHostname
	if hostname == "" {
		hostname = "github.com"
	}

	clientID := authGitHubClientID
	clientSecret := authGitHubClientSecret

	// Official Skaphos/Sting OAuth App credentials (safe to embed for a public client / CLI tool).
	// These can be overridden with --client-id / --client-secret or the environment variables
	// STING_GITHUB_CLIENT_ID / STING_GITHUB_CLIENT_SECRET (useful for GHES or bring-your-own apps).
	if clientID == "" {
		clientID = os.Getenv("STING_GITHUB_CLIENT_ID")
	}
	if clientID == "" {
		clientID = "Ov23liDHsFVqZE2z7r16"
	}

	if clientSecret == "" {
		clientSecret = os.Getenv("STING_GITHUB_CLIENT_SECRET")
	}
	if clientSecret == "" {
		clientSecret = "6b0e3062797258cdc9fcc80ce5b7774be2d4d0a2"
	}

	// Determine whether the caller supplied a custom client-id / client-secret
	// (via flag or environment). These must be provided as a matched pair: pairing
	// a user-supplied credential with the embedded Skaphos default (or vice versa)
	// can never authenticate and is almost always a copy/paste mistake.
	customClientID := authGitHubClientID != "" || os.Getenv("STING_GITHUB_CLIENT_ID") != ""
	customClientSecret := authGitHubClientSecret != "" || os.Getenv("STING_GITHUB_CLIENT_SECRET") != ""

	if customClientID != customClientSecret {
		//lint:ignore ST1005 user-facing CLI error with proper punctuation
		//nolint:staticcheck // ST1005
		return fmt.Errorf("both --client-id and --client-secret must be provided together (or via STING_GITHUB_CLIENT_ID / STING_GITHUB_CLIENT_SECRET) — mixing a custom OAuth credential with the built-in Skaphos default cannot authenticate.")
	}

	// GHES guidance: if the user is targeting a non-github.com host and is still
	// using the default public credentials, give a clear, actionable error.
	isEnterprise := hostname != "github.com" && !strings.HasSuffix(hostname, ".github.com")
	usingDefaultCreds := !customClientID && !customClientSecret

	if isEnterprise && usingDefaultCreds {
		//lint:ignore ST1005 user-facing CLI error with proper punctuation and newlines
		//nolint:staticcheck // ST1005
		return fmt.Errorf(`GitHub Enterprise Server detected (%s) — built-in Skaphos credentials only work against github.com.

You need to register an OAuth App on your GHES instance and provide its credentials:

  sting auth github --hostname %s \
    --client-id YOUR_CLIENT_ID \
    --client-secret YOUR_CLIENT_SECRET

See the documentation for the exact settings (enable Device Flow, callback http://127.0.0.1/callback).`,
			hostname, hostname)
	}

	// Set up the OAuth flow (same library gh uses)
	host, err := oauth.NewGitHubHost("https://" + hostname)
	if err != nil {
		return fmt.Errorf("invalid GitHub host: %w", err)
	}

	flow := &oauth.Flow{
		Host:         host,
		ClientID:     clientID,
		ClientSecret: clientSecret,
		CallbackURI:  "http://127.0.0.1/callback",
		Scopes:       githubOAuthScopes,
		// Bound every OAuth API request so a slow DNS/TLS handshake or an
		// unresponsive endpoint cannot hang the CLI indefinitely. Without this
		// the flow falls back to http.DefaultClient, which has no timeout.
		HTTPClient: &http.Client{Timeout: 15 * time.Second},
	}

	// Customize the UX callbacks (modeled on gh's experience)
	flow.DisplayCode = func(code, verificationURL string) error {
		fmt.Fprintf(cmd.OutOrStdout(), "First copy your one-time code: %s\n", code)
		if authGitHubClipboard {
			if err := clipboard.WriteAll(code); err == nil {
				fmt.Fprintln(cmd.OutOrStdout(), "  (copied to clipboard)")
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not copy code to clipboard: %v\n", err)
			}
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Open %s in your browser to authorize.\n", verificationURL)
		return nil
	}

	flow.BrowseURL = func(url string) error {
		b := browser.New("", cmd.OutOrStdout(), cmd.ErrOrStderr())
		if err := b.Browse(url); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Failed to open browser: %v\n", err)
			fmt.Fprintf(cmd.OutOrStdout(), "Please open this URL manually: %s\n", url)
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Opened %s in your browser.\n", url)
		}
		return nil
	}

	fmt.Fprintln(cmd.OutOrStdout(), "Authenticating with GitHub...")

	var token *oauthapi.AccessToken
	if authGitHubWeb {
		token, err = flow.WebAppFlow()
	} else {
		token, err = flow.DetectFlow()
	}
	if err != nil {
		return fmt.Errorf("authentication failed: %w", err)
	}

	// Fetch the username using the token (GraphQL via go-gh)
	username := ""
	if client, err := api.NewGraphQLClient(api.ClientOptions{
		AuthToken: token.Token,
		Host:      hostname,
	}); err == nil {
		var query struct {
			Viewer struct {
				Login string
			}
		}
		if err := client.Query("UserCurrent", &query, nil); err == nil {
			username = query.Viewer.Login
		}
	}

	// Save the credential. --insecure-storage forces file storage; otherwise the
	// keyring is preferred with automatic fallback to the file (secureOnly=false).
	credStore, err := credentialStoreForStorage(authGitHubInsecure)
	if err != nil {
		return fmt.Errorf("initialize credential store: %w", err)
	}

	cred := credentials.Token{
		Type:        credentials.TokenTypeOAuth,
		AccessToken: token.Token,
		Username:    username,
	}

	usedInsecure, err := credStore.Save(cmd.Context(), credentials.ProviderGitHub, hostname, cred, false)
	if err != nil {
		return fmt.Errorf("failed to save credential: %w", err)
	}

	fmt.Fprintln(cmd.OutOrStdout())
	if usedInsecure {
		fmt.Fprintf(cmd.OutOrStdout(), "✓ Authentication complete. Token saved to plaintext hosts.yml (insecure).\n")
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "✓ Authentication complete. Token saved to system keyring.\n")
	}

	if username != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "  Logged in as %s on %s\n", username, hostname)
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "  Logged into %s\n", hostname)
	}

	fmt.Fprintln(cmd.OutOrStdout(), "\nYou can now use `sting auth status` to verify.")

	return nil
}
