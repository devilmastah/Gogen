package projectfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gogen/internal/config"
)

// TestConfigFileHasSecretsCoversEverySecretSetting pins that every setting the
// writer treats as secret (projectfile/settings.go `secret: true`) is also
// detected here. The two lists are the same contract from opposite ends: when
// detection misses a key, an unforced save rewrites the file WITHOUT it — data
// loss from either settings surface. web_search_api_key was exactly that gap.
func TestConfigFileHasSecretsCoversEverySecretSetting(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"openai_api_key", "openai_api_key: sk-a\n", true},
		{"web_search_api_key", "web_search_api_key: sk-search\n", true},
		{"web_auth_token", "web_auth_token: tok\n", true},
		{"status_display_token", "status_display_token: disp\n", true},
		{"provider api_key", "openai_providers:\n  - name: p\n    base_url: http://x/v1\n    api_key: sk-p\n", true},
		{"mcp env", "mcp_servers:\n  - name: s\n    env:\n      TOKEN: t\n", true},
		{"no secrets", "openai_model: gpt-4o\nweb_search: \"on\"\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "gogen.conf")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := ConfigFileHasSecrets(path); got != tc.want {
				t.Fatalf("ConfigFileHasSecrets = %v, want %v for:\n%s", got, tc.want, tc.body)
			}
		})
	}

	t.Run("missing file has no secrets", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gogen.conf")
		if ConfigFileHasSecrets(path) {
			t.Fatal("a missing file must not report stored secrets")
		}
	})
}

// TestSaveConfigKeepsSearchAPIKey is the end-to-end consequence: a file that
// stores only the search key survives an unforced rewrite, so neither the web
// settings modal nor the TUI panel can silently drop it.
func TestSaveConfigKeepsSearchAPIKey(t *testing.T) {
	dir := t.TempDir()
	path := DefaultSavePath(dir)
	stored := &config.Config{WebSearchAPIKey: "sk-search"}
	if err := SaveConfig(path, "", stored, "", WriteOptions{IncludeSecrets: true}); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	if !ConfigFileHasSecrets(path) {
		t.Fatal("seeded file not detected as secret-bearing")
	}

	// The rewrite the settings handlers perform: unforced, same key in the
	// snapshot. The file must still carry the key afterwards.
	if err := SaveConfig(path, "", stored, "", WriteOptions{
		IncludeSecrets: ConfigFileHasSecrets(path),
	}); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "sk-search") {
		t.Fatalf("rewrite dropped the stored search key:\n%s", data)
	}
}
