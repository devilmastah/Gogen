package server

import (
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/projectfile"
	"gogen/internal/session"
)

// newWorkspaceConfigTestAgent builds a minimal real agent rooted at dir.
// blockingStub (workspace_test.go) keeps the context manager happy without a
// network provider.
func newWorkspaceConfigTestAgent(t *testing.T) (*agent.Agent, string) {
	t.Helper()
	dir := t.TempDir()
	exec := agent.NewExecutor(dir)
	ctxMgr := contextmgr.NewManager(&blockingStub{}, contextmgr.Settings{ContextLimit: testContextLimit})
	a := agent.NewAgent(&blockingStub{}, exec, ctxMgr)
	a.SessionStore = session.NewStoreWithOptions(true, session.StoreOptions{})
	return a, dir
}

// TestNewWorkspaceForHostAdoptsInitialAgentStores pins the host-independent
// adoption step: the focused agent of ANY host must read the workspace's
// single shared stores. Before this, only NewServer re-pointed the initial
// agent, so the TUI's focused session kept a private flag store and a private
// board manager — a live settings toggle updated the workspace while the
// session on screen silently kept the old values (and sessions opened later
// disagreed with it).
func TestNewWorkspaceForHostAdoptsInitialAgentStores(t *testing.T) {
	a, _ := newWorkspaceConfigTestAgent(t)
	cfg := &config.Config{Board: "on"}
	ws := NewWorkspaceForHost(a, cfg)

	// Identity, not mere equality: both hosts must share one instance each.
	if got, want := a.FeatureFlags(), ws.FeatureFlags(); got != want {
		t.Fatal("root agent did not adopt the workspace feature-flag store")
	}
	if ws.GetBoardManager() == nil {
		t.Fatal("board enabled but the workspace created no manager")
	}
	if got, want := a.BoardManager(), ws.GetBoardManager(); got != want {
		t.Fatal("root agent did not adopt the workspace board manager")
	}
	if got, want := a.CodeIndex(), ws.CodeIndex(); got != want {
		t.Fatal("root agent did not adopt the workspace code index")
	}

	t.Run("workspace toggle reaches the focused agent", func(t *testing.T) {
		ws.SetBoardEnabled(false)
		if a.BoardEnabled() {
			t.Fatal("board toggle did not reach the root agent")
		}
		ws.SetBoardEnabled(true)
		if !a.BoardEnabled() {
			t.Fatal("board toggle did not reach the root agent")
		}
	})

	t.Run("agent setter writes the shared store", func(t *testing.T) {
		a.SetSubagentsEnabled(true)
		if !ws.GetSubagentEnabled() {
			t.Fatal("root agent's setter did not reach the workspace store")
		}
		a.SetSubagentMaxDepth(4)
		if got := ws.GetSubagentMaxDepth(); got != 4 {
			t.Fatalf("SubagentMaxDepth = %d, want 4 (shared store)", got)
		}
	})
}

// TestSubagentSpawnerAccessorsAreRaceFree exercises the guarded handoff the
// settings panel needs: a child spawn reads the spawner from its own turn
// goroutine while a host may wire one at runtime. Run under -race, an unlocked
// field fails this test.
func TestSubagentSpawnerAccessorsAreRaceFree(t *testing.T) {
	ws := &Workspace{}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = ws.GetSubagentSpawner()
			}
		}
	}()
	for i := 0; i < 200; i++ {
		ws.SetSubagentSpawner(nil)
	}
	close(done)
	wg.Wait()
}

// TestWorkspacePersistConfigSecretPolicy pins the secret policy the TUI
// settings panel and /save-config now share with the web handlers:
//
//   - a snapshot WITHOUT secrets must not (re)introduce a key into a file
//     that has none (an environment-only key stays in the environment);
//   - a snapshot written over a file that ALREADY stores secrets keeps them
//     (the file is authoritative — a live rewrite must never strip a key the
//     user saved);
//   - forceSecrets writes them anyway and restricts the file to 0600.
func TestWorkspacePersistConfigSecretPolicy(t *testing.T) {
	readConfig := func(t *testing.T, dir string) (string, os.FileMode) {
		t.Helper()
		path := projectfile.DefaultSavePath(dir)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat config: %v", err)
		}
		return string(data), info.Mode().Perm()
	}

	t.Run("environment-only key stays out of the file", func(t *testing.T) {
		a, dir := newWorkspaceConfigTestAgent(t)
		ws := NewWorkspaceForHost(a, &config.Config{})
		ws.PersistConfig(&config.Config{OpenAIModel: "m1", OpenAIKey: "sk-from-env"}, false)

		body, mode := readConfig(t, dir)
		if strings.Contains(body, "sk-from-env") {
			t.Fatal("a key that only came from the environment was persisted")
		}
		// 0600 is POSIX-only: Windows does not honor POSIX mode bits (Stat
		// reports 0666 for any writable file), so the mode assertions below
		// are gated where they are meaningful and the secret policy is pinned
		// on the file content instead.
		if runtime.GOOS != "windows" && mode == 0o600 {
			t.Fatal("a secret-less write must not force 0600")
		}
		if projectfile.ConfigFileHasSecrets(projectfile.DefaultSavePath(dir)) {
			t.Fatal("secret-less file reports it has secrets")
		}
	})

	t.Run("forced write stores the key and restricts the file", func(t *testing.T) {
		a, dir := newWorkspaceConfigTestAgent(t)
		ws := NewWorkspaceForHost(a, &config.Config{})
		ws.PersistConfig(&config.Config{OpenAIModel: "m1", OpenAIKey: "sk-forced"}, true)

		body, mode := readConfig(t, dir)
		if !strings.Contains(body, "sk-forced") {
			t.Fatal("forced write dropped the provider key")
		}
		if runtime.GOOS != "windows" && mode != 0o600 {
			t.Fatalf("file mode = %o, want 600", mode)
		}
	})

	t.Run("existing secrets survive a later unforced write", func(t *testing.T) {
		a, dir := newWorkspaceConfigTestAgent(t)
		ws := NewWorkspaceForHost(a, &config.Config{})
		ws.PersistConfig(&config.Config{OpenAIModel: "m1", OpenAIKey: "sk-stored"}, true)

		// A later live save (unforced) of a snapshot that still carries the
		// key must keep it: IncludeSecrets is derived from the file, not from
		// the caller.
		ws.PersistConfig(&config.Config{OpenAIModel: "m2", OpenAIKey: "sk-stored"}, false)

		body, _ := readConfig(t, dir)
		if !strings.Contains(body, "sk-stored") {
			t.Fatal("an unforced live save stripped the stored key")
		}
		if !strings.Contains(body, "m2") {
			t.Fatal("the later snapshot was not written")
		}
	})
}
