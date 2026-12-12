package tui

import (
	"os"
	"strings"
	"testing"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/llm"
	"gogen/internal/modelinfo"
	"gogen/internal/projectfile"
	"gogen/internal/server"
)

// saveConfigTestModel builds a Model rooted at a fresh temp dir with a real
// workspace (the production TUI shape: run_tui.go wires NewWorkspaceForHost).
func saveConfigTestModel(t *testing.T, cfg *config.Config) (*Model, string) {
	t.Helper()
	dir := t.TempDir()
	p := llm.NewOpenAIProviderWithResolver("", "", "http://127.0.0.1:9/v1", dir, modelinfo.NewResolver(""))
	exec := agent.NewExecutor(dir)
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := agent.NewAgent(p, exec, cm)
	ws := server.NewWorkspaceForHost(a, cfg)
	return &Model{agent: a, cfg: cfg, workspace: ws}, dir
}

func readSavedConfig(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(projectfile.DefaultSavePath(dir))
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	return string(data)
}

// TestSaveConfigWritesEffectiveConfig pins /save-config's post-settings-panel
// contract: it writes the EFFECTIVE config (runtime overlay over the startup
// config), so a save can never revert a toggle made earlier in the run.
func TestSaveConfigWritesEffectiveConfig(t *testing.T) {
	cfg := &config.Config{OpenAIModel: "m1"} // ContextMode unset in the startup config
	m, dir := saveConfigTestModel(t, cfg)

	// A live change of the kind the settings panel makes.
	rt := m.workspace.GetRuntimeConfig()
	rt.ContextMode = config.ContextModeDeepDive
	m.workspace.SetRuntimeConfig(rt)

	if err := m.saveConfig(); err != nil {
		t.Fatalf("saveConfig: %v", err)
	}
	if body := readSavedConfig(t, dir); !strings.Contains(body, config.ContextModeDeepDive) {
		t.Fatalf("saved config lost the live overlay value:\n%s", body)
	}
}

// TestSaveConfigSecretPolicy pins the TUI side of the shared secret policy:
// a key the target file already stores survives a save, while a key that only
// came from the environment is never copied to disk.
func TestSaveConfigSecretPolicy(t *testing.T) {
	t.Run("stored key survives", func(t *testing.T) {
		// Realistic startup: LoadConfig merged the file's key, and the
		// workspace overlay was seeded from that same merged config.
		m, dir := saveConfigTestModel(t, &config.Config{OpenAIModel: "m1", OpenAIKey: "sk-stored"})
		// The file already stores the secret (the user saved it earlier).
		m.workspace.PersistConfig(&config.Config{OpenAIKey: "sk-stored", OpenAIModel: "m1"}, true)

		if err := m.saveConfig(); err != nil {
			t.Fatalf("saveConfig: %v", err)
		}
		if body := readSavedConfig(t, dir); !strings.Contains(body, "sk-stored") {
			t.Fatalf("save stripped the stored key:\n%s", body)
		}
	})

	t.Run("environment-only key stays out", func(t *testing.T) {
		m, dir := saveConfigTestModel(t, &config.Config{OpenAIModel: "m1", OpenAIKey: "sk-env-only"})
		if err := m.saveConfig(); err != nil {
			t.Fatalf("saveConfig: %v", err)
		}
		if body := readSavedConfig(t, dir); strings.Contains(body, "sk-env-only") {
			t.Fatalf("environment-only key was persisted:\n%s", body)
		}
	})
}
