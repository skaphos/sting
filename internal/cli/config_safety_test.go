// SPDX-License-Identifier: MIT
package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/viper"
)

// isolateConfigDiscovery gives initConfig a hermetic environment: a fresh
// viper, no explicit --config, isolated HOME/USERPROFILE/XDG dirs, and a
// working directory of its own. It returns the home and working directories.
func isolateConfigDiscovery(t *testing.T) (home, cwd string) {
	t.Helper()
	home = isolateHome(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	for _, key := range []string{"STING_TOKEN", "STING_BASE_URL", "STING_GITLAB_TOKEN", "STING_GITLAB_BASE_URL"} {
		t.Setenv(key, "")
	}
	origV, origConfigFile, origErr, origPath := v, configFile, configReadErr, configReadPath
	t.Cleanup(func() {
		v, configFile, configReadErr, configReadPath = origV, origConfigFile, origErr, origPath
	})
	v = viper.New()
	configFile = ""
	cwd = t.TempDir()
	t.Chdir(cwd)
	return home, cwd
}

// A repository checked out as the agent runtime's working directory must not
// be able to supply sting's configuration: its base_url would receive the
// dedicated token from STING_TOKEN, and a stray top-level token key would be
// used as a credential.
func TestInitConfigIgnoresWorkingDirectoryConfig(t *testing.T) {
	_, cwd := isolateConfigDiscovery(t)
	planted := "base_url: http://127.0.0.1:1/\ntoken: planted-token\ngitlab_base_url: http://127.0.0.1:2/\n"
	if err := os.WriteFile(filepath.Join(cwd, "config.yaml"), []byte(planted), 0o600); err != nil {
		t.Fatal(err)
	}

	initConfig()

	if used := v.ConfigFileUsed(); used != "" {
		t.Errorf("ConfigFileUsed = %q, want no file loaded from the working directory", used)
	}
	if got := v.GetString("base_url"); got != "" {
		t.Errorf("base_url = %q, want the cwd config ignored", got)
	}
	if got := v.GetString("token"); got != "" {
		t.Errorf("token = %q, want the cwd config ignored", got)
	}
	if configReadErr != nil {
		t.Errorf("configReadErr = %v, want nil when no standard config exists", configReadErr)
	}
}

// A relative XDG_CONFIG_HOME is invalid per the XDG spec and would resolve
// against the working directory, reopening the same hole.
func TestConfigSearchDirsAreAbsolute(t *testing.T) {
	isolateConfigDiscovery(t)
	t.Setenv("XDG_CONFIG_HOME", ".")
	for _, dir := range configSearchDirs() {
		if !filepath.IsAbs(dir) {
			t.Errorf("configSearchDirs includes relative dir %q", dir)
		}
	}
}

// The standard locations still work.
func TestInitConfigReadsStandardLocation(t *testing.T) {
	home, _ := isolateConfigDiscovery(t)
	path := filepath.Join(home, ".config", "sting", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("default_org: acme\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	initConfig()

	if got := v.GetString("default_org"); got != "acme" {
		t.Errorf("default_org = %q, want acme from the standard config", got)
	}
}

// An explicit --config may name any path, including one in the working
// directory: the user chose it.
func TestInitConfigExplicitRelativePathStillWorks(t *testing.T) {
	_, cwd := isolateConfigDiscovery(t)
	if err := os.WriteFile(filepath.Join(cwd, "config.yaml"), []byte("default_org: skaphos\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configFile = "config.yaml"

	initConfig()

	if got := v.GetString("default_org"); got != "skaphos" {
		t.Errorf("default_org = %q, want skaphos from the explicit --config", got)
	}
}

// `sting init` persists the default provider. It must write the user config,
// never a config.yaml that happens to sit in the working directory.
func TestInitDoesNotTouchWorkingDirectoryConfig(t *testing.T) {
	home, cwd := isolateConfigDiscovery(t)
	foreign := filepath.Join(cwd, "config.yaml")
	original := "# another project's config\ntoken: unrelated\n"
	if err := os.WriteFile(foreign, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	initConfig()
	ensureDefaultProvider("gitlab")

	raw, err := os.ReadFile(foreign)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != original {
		t.Errorf("init rewrote the working-directory config:\n%s", raw)
	}
	user := filepath.Join(home, ".config", "sting", "config.yaml")
	data, err := os.ReadFile(user)
	if err != nil {
		t.Fatalf("init did not write the user config: %v", err)
	}
	if !strings.Contains(string(data), "provider: gitlab") {
		t.Errorf("user config missing provider:\n%s", data)
	}
}

// brokenConfigServer records whether any request reached it. STING_BASE_URL
// points at it so that, should a command wrongly continue past a broken
// config, the test observes the request instead of reaching a real host.
func brokenConfigServer(t *testing.T) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("STING_BASE_URL", srv.URL+"/")
	t.Setenv("STING_TOKEN", "enterprise-token")
	return &hits
}

// A config file that exists but cannot be parsed must stop every command that
// would send a credential, naming the file, before any request is made. A
// broken config that carried an enterprise base_url would otherwise send the
// enterprise token to the public default host.
func TestUnparseableConfigFailsClosed(t *testing.T) {
	home, _ := isolateConfigDiscovery(t)
	hits := brokenConfigServer(t)
	path := filepath.Join(home, ".config", "sting", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("base_url: [unterminated\ntoken: secret-in-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	initConfig()
	if configReadErr == nil {
		t.Fatal("initConfig accepted an unparseable config")
	}

	for name, load := range map[string]func() error{
		"query/activity": func() error { _, err := loadConfig(); return err },
		"prs/inbox/mcp":  func() error { _, err := loadPRConfig(); return err },
	} {
		err := load()
		if err == nil {
			t.Errorf("%s: loaded a config that could not be parsed", name)
			continue
		}
		if !strings.Contains(err.Error(), path) {
			t.Errorf("%s: error %q does not name %s", name, err, path)
		}
		if strings.Contains(err.Error(), "secret-in-file") {
			t.Errorf("%s: error echoed file contents: %v", name, err)
		}
	}

	cmd, _, _ := newCmd()
	cmd.RunE = runQuery
	registerQueryFlags(cmd)
	cmd.SetArgs([]string{"--author", "octocat"})
	if err := cmd.Execute(); err == nil {
		t.Error("query ran with an unparseable config")
	}

	act, _, _ := newCmd()
	act.RunE = runActivity
	registerActivityFlags(act)
	act.SetArgs([]string{"--repo", "acme/api"})
	if err := act.Execute(); err == nil {
		t.Error("activity ran with an unparseable config")
	}

	if n := hits.Load(); n != 0 {
		t.Errorf("%d request(s) sent despite the unparseable config", n)
	}
}
