package server

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"gogen/internal/agent"
	"gogen/internal/codeindex"
	"gogen/internal/config"
	"gogen/internal/llm"
	"gogen/internal/modelinfo"
	"gogen/internal/session"
	"gogen/internal/skills"
)

// Workspace is the shared, session-independent state of the web server
// (multi-session plan §2). Every session in one web process shares a single
// Workspace: the executor (working dir + secure path + command guard), the
// session store, the config, the MCP registry, and a provider factory. The
// factory creates a fresh provider per session (each owns its own
// model/thinking-level state, E6) seeded from the workspace default model
// and thinking level (D1 — the model is per-session).
type Workspace struct {
	Exec  *agent.Executor
	Store *session.Store
	// Config is the startup config. It is set once in newWorkspaceFromAgent
	// and never reassigned, so a plain-field read is race-free. The live
	// overlay is GetRuntimeConfig. Host MCP servers stay on this pointer:
	// a settings save replaces the overlay and does not carry them.
	Config *config.Config

	GlobalMode bool
	// Project context shared by all session agents.
	ProjectFilePath   string
	ProjectGuidelines string

	DebugCompareMessages bool
	// MCPRegistry is shared by all session agents (thread-safe, E20).
	MCPRegistry agent.MCPToolRegistry

	// Model is the workspace default model: new providers are seeded
	// with it. set_model never mutates it — each pane's model lives on its
	// own provider instance. The field is written once at construction and
	// again by the web startup validation goroutine (runWeb after
	// ValidateRestoredModel resolves the effective model, possibly
	// auto-selecting a sole model or clearing a stale one), while
	// ProviderFactory reads it concurrently when new sessions are created —
	// a plain field access raced those readers (data race under -race).
	// Production access must go through DefaultModel/SetDefaultModel; the
	// field stays exported only so existing tests can read it directly.
	Model string
	// modelMu guards Model. Leaf lock: never held while acquiring another
	// workspace lock; provider construction reads it under RLock.
	modelMu sync.RWMutex
	// ThinkingLevel is the workspace-level default thinking level new
	// sessions start with (per-session afterwards).
	ThinkingLevel string

	// featureFlags is the SINGLE live store for the board / subagent
	// feature flags. Every session agent spawned by NewSessionAgent reads
	// this same instance (agent.SetFeatureFlags), so a web settings toggle
	// (config WS message) is visible to all sessions immediately — no
	// per-agent mirror and no sweep. All values are atomic: the toggle
	// writes them while per-turn tool derivation reads them concurrently.
	// Lazily created for workspaces built as bare &Workspace{} literals
	// (tests skip newWorkspaceFromAgent).
	featureFlags atomic.Pointer[agent.FeatureFlags]

	// boardManager is the single shared project board for this workspace
	// (all session agents share one instance, so claims and moves serialize
	// in-process). Created when the board feature is enabled; kept (with its
	// data) when disabled so re-enabling restores the board.
	boardManagerMu sync.RWMutex
	boardManager   *agent.BoardManager

	// skillsManager is the shared skill discovery manager for this
	// workspace. The manager is created once by the host and never
	// reassigned (so plain-field reads at session creation are race-free);
	// whether the skill tool is EXPOSED is the live flag in the shared
	// feature-flag store, so a settings toggle applies without a sweep.
	skillsManager *skills.Manager

	// codeIndex is the shared vector store for this working folder. Set
	// once, before the server accepts connections. Open does not create
	// the directory. A session's SetWorkingDir re-points it once that
	// session has changed folder. The pointer stays. The read loop does
	// not take the index lock.
	codeIndex *codeindex.Index
	// codeIndexWatchSync starts or stops the shared index watch. Set once
	// from the initial agent, which reads the live runtime config.
	codeIndexWatchSync atomic.Value // codeIndexWatchSyncFunc

	// Live host settings that change no tool are plain atomics here: the
	// settings handler writes them while session creation and the delivery
	// workers read them. A setting that gates an agent tool belongs in
	// featureFlags instead, because its setters also invalidate every
	// session's cached tool set.
	//
	// jobNotices is the live job_notices flag (the settings modal toggles
	// it; the switch installs/removes each session's hook). jobNoticeDeliverer
	// is installed unconditionally by NewServer (it needs the registry) and
	// resolves a session id to its live runtime at fire time; NewSessionAgent
	// installs the per-agent hook on top of it while the flag is on.
	jobNotices         atomic.Bool
	jobNoticeDeliverer func(agentID, summary string)
	// joinQueued is the live join_queued flag. Each runtime's delivery
	// worker reads it at its pop.
	joinQueued atomic.Bool

	// The persistent-terminal feature tools ride on the shared flag
	// store's terminalEnabled flag (see Get/SetTerminalEnabled), like the
	// board and subagent flags — no per-workspace mirror to desync.

	// BoardChangedHook is invoked after any board mutation made through a
	// session agent's board tool, with the mutation's output message; the
	// web server sets it to broadcast a fresh board_state and a success
	// notice (toast) to every client. Set once at construction (before
	// any session is created), read at session creation — plain field, like
	// MCPRegistry.
	BoardChangedHook func(msg string)

	// subagentSpawner runs nested sessions for session agents. Both hosts
	// install it at construction (the web server needs the registry; the TUI
	// needs it before the settings panel can enable subagents live). It is
	// guarded because a session factory may read it from a child's turn
	// goroutine while a host wires a late one: use Get/SetSubagentSpawner. The
	// field stays private so no caller can bypass the lock.
	subagentMu      sync.RWMutex
	subagentSpawner agent.SubagentSpawner

	// ProviderFactory creates a per-session provider. It must seed the
	// provider with the workspace Model + ThinkingLevel so a new pane's
	// first turn never fails requireModelSelected.
	ProviderFactory func() llm.LLMProvider

	// Resolver is the shared models.dev resolver. One per workspace so N
	// per-session providers do not issue N parallel catalog fetches or race
	// N atomic writes to the same .gogen/models.json cache file.
	Resolver *modelinfo.Resolver

	// EndpointCatalog is the shared per-endpoint /v1/models cache (see
	// llm.EndpointCatalog). One per workspace so N per-session providers
	// download an endpoint's catalog once per TTL window instead of once per
	// session — the same request repeated N times against an endpoint that
	// may be serializing generations. Set once at construction; read at
	// provider construction — plain field, like Resolver.
	EndpointCatalog *llm.EndpointCatalog

	// PropsCapsCache is the shared llama.cpp /props capability cache (see
	// llm.PropsCapsCache). One per workspace: the capability belongs to the
	// endpoint (+model), so N per-session providers dial it once instead of
	// once each — every probe a fresh TCP connection. Set once at
	// construction; read at provider construction — plain field, like
	// Resolver.
	PropsCapsCache *llm.PropsCapsCache

	// wdMu guards WorkingDir. The field is written by handleWSConfig on one
	// connection's WS read loop (working-dir change) and read concurrently
	// from other connections' read loops (session ops, NewSessionAgent) and
	// from per-session provider construction — a plain field access raced
	// those readers (data race under -race). Production access must go
	// through GetWorkingDir/SetWorkingDir; the field stays exported only so
	// existing tests can read it directly.
	wdMu       sync.RWMutex
	WorkingDir string

	// OpenAIProviders is the live registered OpenAI-compatible provider list
	// (the additional profiles beyond the implicit default built from the
	// legacy config fields). The web provider_save/provider_delete handlers
	// write it while the provider factory reads it concurrently at session
	// creation — a plain field access raced those readers (data race under
	// -race). Production access must go through Get/SetOpenAIProviders; the
	// field stays exported only so existing tests can read it directly.
	providerMu      sync.RWMutex
	OpenAIProviders []config.OpenAIProviderConfig

	// runtime is the live-adjustable config overlay (the web settings
	// modal): seeded from the startup config at construction and updated by
	// the runtime-config WS handler. It is the source of truth for the
	// settings push, for new-session seeding (NewSessionAgent), and for
	// persistence (effectiveConfig); the runtime TARGETS (executor,
	// process globals, per-session context managers, session store) are
	// applied separately by the handler. OpenAIProviders is NOT read from
	// here — ws.OpenAIProviders is authoritative (see above).
	runtimeMu sync.RWMutex
	runtime   config.Config

	// persistMu serializes config-file writes (PersistConfig). Two callers
	// can persist at once (a settings save and a provider/MCP edit, or two
	// web handlers racing): each write is temp-file + rename, so concurrent
	// runs race on the same target — harmless "no such file" on POSIX but a
	// real ACCESS_DENIED on Windows when two renames target one open file.
	// Lock order: persistMu may be held while taking wdMu (the write
	// resolves the config path from the working dir); never the reverse.
	// Callers build the snapshot (EffectiveConfig) BEFORE taking this lock,
	// so persistMu is never held across runtimeMu/providerMu.
	persistMu sync.Mutex

	// fsMu serializes filesystem-mutating operations across sessions:
	// editor writes (fs_write/fs_replace/fs_apply_patch) and agent tools
	// that mutate the tree. Lock order: session turnMu → fsMu; never the
	// reverse (editor writes take fsMu alone).
	fsMu sync.RWMutex
}

// GetWorkingDir returns the workspace-wide working directory.
// Thread-safe: read by session lifecycle ops and provider construction on
// any connection's read loop while handleWSConfig may update it.
func (ws *Workspace) GetWorkingDir() string {
	if ws == nil {
		return ""
	}
	ws.wdMu.RLock()
	defer ws.wdMu.RUnlock()
	return ws.WorkingDir
}

// SetWorkingDir updates the workspace-wide working directory.
// Thread-safe. Does NOT touch the shared executor, the code index, or any
// session agent — handleWSConfig applies the change to every session agent
// (under each session's turn lock) via applyWorkingDirToAll, and that is
// what re-points the index.
func (ws *Workspace) SetWorkingDir(dir string) {
	if ws == nil {
		return
	}
	ws.wdMu.Lock()
	ws.WorkingDir = dir
	ws.wdMu.Unlock()
}

// DefaultModel returns the workspace default model new session providers
// are seeded from. Thread-safe: read by provider construction on any
// connection's read loop while the web startup validation goroutine may
// update it after resolving the effective model.
func (ws *Workspace) DefaultModel() string {
	if ws == nil {
		return ""
	}
	ws.modelMu.RLock()
	defer ws.modelMu.RUnlock()
	return ws.Model
}

// SetDefaultModel updates the workspace default model. Called after startup
// model validation (runWeb) so new sessions seed from the resolved model —
// including "" when validation cleared a stale restored model, so a new
// pane's first turn surfaces the "no model selected" gap instead of
// inheriting an invalid model. Also called by the settings modal's
// default-profile save (provider_save) so a live default-model edit seeds
// new sessions immediately, like the base-URL/key edits.
func (ws *Workspace) SetDefaultModel(name string) {
	if ws == nil {
		return
	}
	ws.modelMu.Lock()
	ws.Model = name
	ws.modelMu.Unlock()
}

// fsMutatingTools are agent tools that mutate the working tree. They take the
// workspace fsMu during execution (lock order: turnMu → fsMu). Read-only
// tools and non-FS tools (execute_command, git mutations, web fetch/search)
// are deliberately NOT classified here: git mutations are serialized by the
// executor/git itself, and execute_command must not block editor saves for
// its whole runtime (multi-session plan §2.4).
//
// The set is derived from the MutatesFS flag in the agent tool registry
// (agent.FSMutatingToolNames), so a mutating tool is locked by declaration in
// its ToolDef — no second hand-maintained map to drift.
var fsMutatingTools = func() map[string]bool {
	names := agent.FSMutatingToolNames()
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}()

// wrapToolHandlers returns a copy of handlers in which every FS-mutating tool
// acquires fsMu for the duration of its execution. Non-mutating handlers are
// passed through untouched.
func wrapToolHandlers(handlers map[string]agent.ToolHandler, fsMu *sync.RWMutex) map[string]agent.ToolHandler {
	out := make(map[string]agent.ToolHandler, len(handlers))
	for name, h := range handlers {
		if !fsMutatingTools[name] {
			out[name] = h
			continue
		}
		name, h := name, h
		out[name] = func(ctx context.Context, a *agent.Agent, args map[string]any) (string, error) {
			fsMu.Lock()
			defer fsMu.Unlock()
			return h(ctx, a, args)
		}
	}
	return out
}

// flags returns the shared feature-flag store, lazily creating it for
// workspaces built outside newWorkspaceFromAgent (bare &Workspace{} test
// literals).
func (ws *Workspace) flags() *agent.FeatureFlags {
	if f := ws.featureFlags.Load(); f != nil {
		return f
	}
	f := agent.NewFeatureFlags(false, false, 0, 0)
	if !ws.featureFlags.CompareAndSwap(nil, f) {
		f = ws.featureFlags.Load()
	}
	return f
}

// FeatureFlags returns the shared flag store every session agent reads —
// the single source of truth for the live board / subagent feature flags.
func (ws *Workspace) FeatureFlags() *agent.FeatureFlags {
	return ws.flags()
}

// GetBoardEnabled returns the live board feature flag.
func (ws *Workspace) GetBoardEnabled() bool {
	return ws.flags().BoardEnabled()
}

// SetBoardEnabled updates the live board feature flag. The web settings
// toggle writes the shared store every session agent reads — the toggle is
// visible to all sessions immediately, no sweep.
func (ws *Workspace) SetBoardEnabled(on bool) {
	ws.flags().SetBoardEnabled(on)
}

// GetAutomationsEnabled returns the live automations feature flag (host
// scheduler gate; the scheduler start/stop rides on the server).
func (ws *Workspace) GetAutomationsEnabled() bool {
	return ws.flags().AutomationsEnabled()
}

// SetAutomationsEnabled updates the live automations feature flag (shared
// store, see SetBoardEnabled).
func (ws *Workspace) SetAutomationsEnabled(on bool) {
	ws.flags().SetAutomationsEnabled(on)
}

// GetSubagentEnabled returns the live subagent feature flag.
func (ws *Workspace) GetSubagentEnabled() bool {
	return ws.flags().SubagentsEnabled()
}

// SetSubagentEnabled updates the live subagent feature flag (shared store,
// see SetBoardEnabled).
func (ws *Workspace) SetSubagentEnabled(on bool) {
	ws.flags().SetSubagentsEnabled(on)
}

// GetSkillsEnabled returns the live skills feature flag (the skill tool is
// additionally gated on the workspace having a skills manager).
func (ws *Workspace) GetSkillsEnabled() bool {
	return ws.flags().SkillsEnabled()
}

// GetCodeIndexEnabled returns the live code index flag.
func (ws *Workspace) GetCodeIndexEnabled() bool {
	return ws.flags().CodeIndexEnabled()
}

// SetCodeIndexEnabled updates the live code index flag.
func (ws *Workspace) SetCodeIndexEnabled(on bool) {
	ws.flags().SetCodeIndexEnabled(on)
}

// codeIndexWatchSyncFunc is the initial agent's watch start/stop.
type codeIndexWatchSyncFunc func()

// SetCodeIndexWatchSync installs the function that starts or stops the
// shared index watch. A nil func clears it.
func (ws *Workspace) SetCodeIndexWatchSync(fn func()) {
	if ws == nil {
		return
	}
	if fn == nil {
		ws.codeIndexWatchSync.Store(codeIndexWatchSyncFunc(nil))
		return
	}
	ws.codeIndexWatchSync.Store(codeIndexWatchSyncFunc(fn))
}

// SyncCodeIndexWatch runs the installed watch start/stop. A host calls it
// when code_index or code_index_watch changes.
func (ws *Workspace) SyncCodeIndexWatch() {
	if ws == nil {
		return
	}
	v := ws.codeIndexWatchSync.Load()
	if v == nil {
		return
	}
	fn := v.(codeIndexWatchSyncFunc)
	if fn != nil {
		fn()
	}
}

// CodeIndex returns the shared index for this working folder.
func (ws *Workspace) CodeIndex() *codeindex.Index {
	if ws == nil {
		return nil
	}
	return ws.codeIndex
}

// SetSkillsEnabled updates the live skills feature flag (shared store, see
// SetBoardEnabled).
func (ws *Workspace) SetSkillsEnabled(on bool) {
	ws.flags().SetSkillsEnabled(on)
}

// GetTerminalEnabled returns the live persistent-terminal feature flag.
func (ws *Workspace) GetTerminalEnabled() bool {
	return ws.flags().TerminalEnabled()
}

// SetTerminalEnabled updates the live persistent-terminal feature flag
// (shared store, see SetBoardEnabled).
func (ws *Workspace) SetTerminalEnabled(on bool) {
	ws.flags().SetTerminalEnabled(on)
}

// GetJobNotices reports whether background-job completion notices are on
// for this workspace (the per-agent hooks are installed while it is).
func (ws *Workspace) GetJobNotices() bool {
	return ws != nil && ws.jobNotices.Load()
}

// SetJobNotices updates the live job_notices flag (the settings handler
// installs/removes the per-agent hooks; this is the seed new sessions read).
func (ws *Workspace) SetJobNotices(on bool) {
	if ws != nil {
		ws.jobNotices.Store(on)
	}
}

// JoinQueued reports whether user messages queued during one turn leave
// together as one message (join_queued).
func (ws *Workspace) JoinQueued() bool {
	return ws != nil && ws.joinQueued.Load()
}

// SetJoinQueued updates the live join_queued flag.
func (ws *Workspace) SetJoinQueued(on bool) {
	if ws != nil {
		ws.joinQueued.Store(on)
	}
}

// GetReviewAgentEnabled returns the live board auto-review flag.
func (ws *Workspace) GetReviewAgentEnabled() bool {
	return ws.flags().ReviewAgentEnabled()
}

// SetReviewAgentEnabled updates the live board auto-review flag (shared
// store, see SetBoardEnabled). The trigger re-checks it on every fire, so
// the settings toggle is live.
func (ws *Workspace) SetReviewAgentEnabled(on bool) {
	ws.flags().SetReviewAgentEnabled(on)
}

// GetSubagentMaxDepth returns the live subagent nesting-depth limit.
func (ws *Workspace) GetSubagentMaxDepth() int {
	return ws.flags().SubagentMaxDepth()
}

// SetSubagentMaxDepth updates the live subagent nesting-depth limit.
func (ws *Workspace) SetSubagentMaxDepth(depth int) {
	ws.flags().SetSubagentMaxDepth(depth)
}

// GetSubagentMaxConcurrent returns the live per-parent concurrent-subagent
// limit (0 = unset; readers resolve the effective value via
// config.DefaultSubagentMaxConcurrent).
func (ws *Workspace) GetSubagentMaxConcurrent() int {
	return ws.flags().SubagentMaxConcurrent()
}

// SetSubagentMaxConcurrent updates the live per-parent concurrent-subagent
// limit.
func (ws *Workspace) SetSubagentMaxConcurrent(n int) {
	ws.flags().SetSubagentMaxConcurrent(n)
}

// GetSubagentSpawner returns the host's nested-session runner (nil when none is
// wired). Thread-safe: session creation reads it while a host may wire one.
func (ws *Workspace) GetSubagentSpawner() agent.SubagentSpawner {
	if ws == nil {
		return nil
	}
	ws.subagentMu.RLock()
	defer ws.subagentMu.RUnlock()
	return ws.subagentSpawner
}

// SetSubagentSpawner installs the host's nested-session runner. Thread-safe;
// intended for construction and for a host enabling subagents at runtime.
func (ws *Workspace) SetSubagentSpawner(sp agent.SubagentSpawner) {
	if ws == nil {
		return
	}
	ws.subagentMu.Lock()
	ws.subagentSpawner = sp
	ws.subagentMu.Unlock()
}

// EnsureBoardManager returns the shared board manager, creating it (rooted at
// the current working dir / global board dir) on first use. Settings surfaces
// call it when the board feature is enabled so the manager exists before the
// next turn derives its tool set; the web server reaches the same code path
// through applyBoardManagerToAll.
func (ws *Workspace) EnsureBoardManager() *agent.BoardManager {
	if ws == nil {
		return nil
	}
	return ws.ensureBoardManager()
}

// GetBoardManager returns the shared project board manager (nil when the
// board feature has never been enabled).
func (ws *Workspace) GetBoardManager() *agent.BoardManager {
	ws.boardManagerMu.RLock()
	defer ws.boardManagerMu.RUnlock()
	return ws.boardManager
}

// ensureBoardManager returns the shared board manager, creating it (rooted
// at the current working dir / global board dir) on first use. Callers that
// enable the board feature must call this before seeding session agents.
// The live board_max_items cap is applied to the (possibly new) manager so a
// manager created after a settings change starts with the right limit.
func (ws *Workspace) ensureBoardManager() *agent.BoardManager {
	ws.boardManagerMu.Lock()
	defer ws.boardManagerMu.Unlock()
	if ws.boardManager == nil {
		ws.boardManager = agent.NewBoardManager(ws.GetWorkingDir(), ws.GlobalMode)
	}
	ws.boardManager.SetMaxItems(ws.GetRuntimeConfig().BoardMaxItems)
	return ws.boardManager
}

// ApplyBoardItemLimit pushes the configured board ticket cap onto the shared
// board manager (no-op when the board feature has never been enabled: the next
// EnsureBoardManager seeds it). Exported for the settings surfaces: the web
// registry's boardMaxItems applyLive reaches the same code path.
func (ws *Workspace) ApplyBoardItemLimit() {
	if ws == nil {
		return
	}
	ws.applyBoardItemLimit()
}

// applyBoardItemLimit pushes the configured board ticket cap onto the shared
// board manager (no-op when the board feature has never been enabled: the
// next ensureBoardManager seeds it).
func (ws *Workspace) applyBoardItemLimit() {
	ws.boardManagerMu.RLock()
	bm := ws.boardManager
	ws.boardManagerMu.RUnlock()
	if bm != nil {
		bm.SetMaxItems(ws.GetRuntimeConfig().BoardMaxItems)
	}
}

// providerListFromConfig returns a copy of the config's registered provider
// list (nil-safe; the workspace seeds its live list from it at
// construction).
func providerListFromConfig(cfg *config.Config) []config.OpenAIProviderConfig {
	if cfg == nil {
		return nil
	}
	return append([]config.OpenAIProviderConfig(nil), cfg.OpenAIProviders...)
}

// runtimeSeed returns the initial live-adjustable config overlay: a copy of
// the startup config (nil-safe — zero config for tests).
func runtimeSeed(cfg *config.Config) config.Config {
	if cfg == nil {
		return config.Config{}
	}
	return *cfg
}

// GetRuntimeConfig returns a copy of the live-adjustable config overlay.
// Thread-safe: read by the provider factory, session creation, the config
// push, and persistence while the settings modal may update it.
//
// The MCPServers list is copied as well, not just the struct: mcp_save and
// mcp_delete edit that list IN PLACE (an indexed store and a re-slice) after
// the lock is released, so a shared backing array let them write to the live
// overlay behind runtimeMu's back — racing the persist/broadcast goroutine,
// which reads the same array through effectiveConfig (a data race, plus a
// lost or duplicated gogen.conf row). The inner Args/Env of one entry stay
// shared: no caller mutates them through the snapshot (mcp_save builds a
// fresh entry and clones Env).
func (ws *Workspace) GetRuntimeConfig() config.Config {
	if ws == nil {
		return config.Config{}
	}
	ws.runtimeMu.RLock()
	c := ws.runtime
	if len(c.MCPServers) > 0 {
		c.MCPServers = append([]config.MCPServerConfig(nil), c.MCPServers...)
	}
	ws.runtimeMu.RUnlock()
	return c
}

// SetRuntimeConfig replaces the live-adjustable config overlay (the
// runtime-config WS handler builds a modified copy and swaps it in).
// Thread-safe.
func (ws *Workspace) SetRuntimeConfig(c config.Config) {
	if ws == nil {
		return
	}
	ws.runtimeMu.Lock()
	ws.runtime = c
	ws.runtimeMu.Unlock()
}

// ApprovalHold returns the configured approval-hold window (0 = deny
// pending approvals immediately when the last client detaches). Reads the
// live runtime overlay (web_approval_hold_secs).
func (ws *Workspace) ApprovalHold() time.Duration {
	if ws == nil {
		return 0
	}
	secs := ws.GetRuntimeConfig().WebApprovalHoldSecs
	if secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// GetOpenAIProviders returns a copy of the live registered provider list
// (the additional profiles beyond the implicit default). Thread-safe: read
// by the provider factory at session creation while the web settings modal
// may update it.
func (ws *Workspace) GetOpenAIProviders() []config.OpenAIProviderConfig {
	if ws == nil {
		return nil
	}
	ws.providerMu.RLock()
	defer ws.providerMu.RUnlock()
	return append([]config.OpenAIProviderConfig(nil), ws.OpenAIProviders...)
}

// SetOpenAIProviders replaces the live registered provider list
// (provider_save/provider_delete). Thread-safe.
func (ws *Workspace) SetOpenAIProviders(providers []config.OpenAIProviderConfig) {
	if ws == nil {
		return
	}
	ws.providerMu.Lock()
	ws.OpenAIProviders = append([]config.OpenAIProviderConfig(nil), providers...)
	ws.providerMu.Unlock()
}

// providerProfiles returns the registered OpenAI-compatible provider list
// for the provider factory: the implicit default profile from the workspace
// runtime overlay's legacy fields (live-editable via provider_save
// "default"), followed by the live additional providers (in order — profile
// order is the duplicate-model-ID precedence).
func (ws *Workspace) providerProfiles() []llm.ProviderProfile {
	r := ws.GetRuntimeConfig()
	// The live additional-provider list (ws.OpenAIProviders) is
	// authoritative — the runtime overlay's OpenAIProviders copy goes stale
	// (provider_save writes the workspace store, never the overlay).
	return llm.ProviderProfiles(r.OpenAIKey, r.OpenAIModel, r.OpenAIURL, r.OpenAIAPI, ws.GetOpenAIProviders())
}

// codeIndexConfig is the config a search and the watch read. The runtime
// overlay's provider list is the copy from startup. provider_save and
// provider_delete write the live list, which is the list chat already uses.
func (ws *Workspace) codeIndexConfig() config.Config {
	cfg := ws.GetRuntimeConfig()
	cfg.OpenAIProviders = ws.GetOpenAIProviders()
	return cfg
}

// subagentDepthFrom resolves the effective nesting-depth default for a
// possibly-nil config (NewServer tolerates nil configs in tests).
func subagentDepthFrom(cfg *config.Config) int {
	if cfg == nil {
		return config.DefaultSubagentMaxDepth
	}
	return cfg.SubagentDepth()
}

// subagentLimitFrom resolves the effective concurrent-subagent limit for a
// possibly-nil config (NewServer tolerates nil configs in tests).
func subagentLimitFrom(cfg *config.Config) int {
	if cfg == nil {
		return config.DefaultSubagentMaxConcurrent
	}
	return cfg.SubagentLimit()
}

// buildToolHandlers returns the agent tool handler map for the workspace:
// the builtin handlers wrapped with the workspace fsMu (so concurrent
// sessions serialize file mutations). The feature-gated tools (board,
// subagent) are deliberately NOT in the map — the agent package routes them
// explicitly in executeTool under the atomic feature flags, so a live
// toggle needs no handler-map rebuild.
func (ws *Workspace) buildToolHandlers() map[string]agent.ToolHandler {
	handlers := wrapToolHandlers(agent.BuiltinToolHandlers(), &ws.fsMu)
	return handlers
}

// NewSessionAgent creates a fresh session agent from the workspace: a new
// per-session provider + context manager, sharing the workspace executor,
// store, MCP registry, and fsMu-wrapped tool handlers. When snap is non-nil
// the agent is restored from it under the given id (multi-session plan §2,
// session agent factory). The wiring lives in agent.NewSessionAgent (shared
// with the TUI subagent spawner, D9); this wrapper supplies the
// workspace-specific pieces: the provider factory, the fsMu wrap, and the
// live feature flags.
func (ws *Workspace) NewSessionAgent(snap *agent.SessionSnapshot, id string) *agent.Agent {
	// The session seeds its context-manager settings from the LIVE runtime
	// overlay (not the immutable startup config), so a settings-modal
	// context change applies to sessions created afterwards too.
	runtimeCfg := ws.GetRuntimeConfig()
	opts := agent.SessionAgentOptions{
		Provider:          ws.ProviderFactory(),
		Executor:          ws.Exec,
		Config:            &runtimeCfg,
		GlobalMode:        ws.GlobalMode,
		ProjectFilePath:   ws.ProjectFilePath,
		ProjectGuidelines: ws.ProjectGuidelines,
		// The test/lint overrides come from the live overlay, so a
		// settings-modal change reaches sessions created afterwards (the
		// settings handler also sweeps every live agent).
		TestCommand: runtimeCfg.TestCommand,
		LintCommand: runtimeCfg.LintCommand,
		WorkingDir:  ws.GetWorkingDir(),
		MCPRegistry: ws.MCPRegistry,
		// Whether MCP is ACTIVE comes from the STARTUP config, not the runtime
		// overlay and not the live registry. The MCP manager's lifecycle is
		// bound to startup config (the settings modal marks `mcp` as
		// restart-scoped), so a staged toggle must not add or remove the
		// gateway while the servers keep running (or stay stopped)
		// underneath; and a registry-derived answer would move the request
		// prefix mid-session, because the tool set and system prompt lead it.
		// The EXPOSURE MODE has no server lifecycle, so it is read from the
		// live overlay: a settings-modal mcp_tool_mode change reaches the next
		// session (still resolved once per session — an existing session's
		// prefix never moves).
		MCPConfigured:        ws.Config.MCPActive(),
		MCPNested:            runtimeCfg.MCPNested(),
		ToolHandlers:         ws.buildToolHandlers(),
		DebugCompareMessages: ws.DebugCompareMessages,
		ThinkingLevel:        agent.ThinkingLevel(ws.ThinkingLevel),
		FeatureFlags:         ws.flags(),
		BoardManager:         ws.GetBoardManager(),
		SkillsManager:        ws.skillsManager,
		InstructionsEnabled:  runtimeCfg.AgentInstructionsEnabled(),
		SubagentSpawner:      ws.GetSubagentSpawner(),
		SkillsEnabled:        ws.GetSkillsEnabled(),
		TerminalEnabled:      ws.GetTerminalEnabled(),
		CodeIndex:            ws.codeIndex,
		CodeIndexConfig:      ws.codeIndexConfig,
	}
	if ws.Store != nil {
		// Assigned conditionally on purpose: ws.Store is a concrete
		// *session.Store, and a nil one stored in the SessionPersister
		// interface is NOT nil — it would slip past every persistence guard
		// and dereference a nil receiver on the session's first flush (the
		// bootstrap path from a host built without a store).
		opts.Store = ws.Store
	}
	a := agent.NewSessionAgent(opts, snap, id)
	a.SetOnBoardChanged(ws.BoardChangedHook)
	if ws.GetJobNotices() && ws.jobNoticeDeliverer != nil {
		// Job-completion notices: the hook resolves THIS session's live
		// runtime at fire time (the deliverer is registry-backed), so a
		// notice never targets a stale runtime.
		sid := a.SessionID
		a.SetJobNoticeHook(func(summary string) {
			ws.jobNoticeDeliverer(sid, summary)
		})
	}
	return a
}

// NewWorkspaceForHost builds a Workspace around an existing default-session
// agent. It is the embedding seam for non-HTTP hosts (the TUI): the returned
// workspace shares the web lifecycle core — NewSessionAgent seeding from the
// shared store/board/skills/MCP managers, the live registered-provider list,
// and runtime config — so both frontends drive one implementation.
// NewServer builds its workspace via newWorkspaceFromAgent directly; this
// wrapper exists so non-HTTP hosts get the same core without the HTTP
// surface.
func NewWorkspaceForHost(a *agent.Agent, cfg *config.Config) *Workspace {
	return newWorkspaceFromAgent(a, cfg)
}

// newWorkspaceFromAgent builds a Workspace that shares the given agent's
// executor and store. Used by NewServer while the server hosts the default
// session (the agent itself is registered directly; NewSessionAgent is only
// exercised once later phases create additional sessions). The provider
// factory seeds each new provider from the agent's current model/thinking.
func newWorkspaceFromAgent(a *agent.Agent, cfg *config.Config) *Workspace {
	ws := &Workspace{
		Exec:                 a.Executor,
		Config:               cfg,
		GlobalMode:           a.GlobalMode,
		ProjectFilePath:      a.ProjectFilePath,
		ProjectGuidelines:    a.ProjectGuidelines,
		DebugCompareMessages: a.DebugCompareMessages,
		MCPRegistry:          a.MCPRegistry,
		Model:                a.CurrentModel(),
		ThinkingLevel:        string(a.ThinkingLevel),
		WorkingDir:           a.Executor.GetWorkingDir(),
		OpenAIProviders:      providerListFromConfig(cfg),
		runtime:              runtimeSeed(cfg),
	}
	// The single shared flag store: every session agent spawned by
	// NewSessionAgent reads this instance (no per-agent mirror, no sweep).
	ws.featureFlags.Store(agent.NewFeatureFlags(
		cfg != nil && cfg.BoardEnabled(),
		cfg != nil && cfg.SubagentEnabled(),
		subagentDepthFrom(cfg),
		subagentLimitFrom(cfg),
	))
	ws.jobNotices.Store(cfg != nil && cfg.JobNoticesEnabled())
	ws.joinQueued.Store(cfg.JoinQueuedEnabled())
	if cfg != nil {
		ws.flags().SetReviewAgentEnabled(cfg.ReviewAgentEnabled())
		ws.flags().SetAutomationsEnabled(cfg.AutomationsEnabled())
		ws.flags().SetSkillsEnabled(cfg.SkillsEnabled())
		ws.flags().SetTerminalEnabled(cfg.TerminalEnabled())
		ws.flags().SetCodeIndexEnabled(cfg.CodeIndexEnabled())
	}
	if ix := a.CodeIndex(); ix != nil {
		ws.codeIndex = ix
	} else if ws.WorkingDir != "" {
		ws.codeIndex = codeindex.Open(ws.WorkingDir)
	}
	if cfg != nil && cfg.BoardEnabled() {
		// The workspace owns the single board manager; session agents are
		// seeded from it in NewSessionAgent. The ticket cap comes from the
		// seeded runtime overlay (board_max_items).
		ws.boardManager = agent.NewBoardManager(ws.WorkingDir, ws.GlobalMode)
		ws.boardManager.SetMaxItems(ws.GetRuntimeConfig().BoardMaxItems)
	}
	if a.SkillsManager() != nil {
		// The workspace shares the agent's skill manager (setup.go created
		// it when skills is enabled); session agents are seeded from it in
		// NewSessionAgent.
		ws.skillsManager = a.SkillsManager()
	}
	if st, ok := a.SessionStore.(*session.Store); ok {
		ws.Store = st
	}
	ws.Resolver = modelinfo.NewResolver(modelinfo.CachePath(ws.WorkingDir))
	if _, ok := a.Provider.(*llm.OpenAIProvider); ok {
		// Production path (main.go): every session gets a fresh provider
		// seeded with the workspace default model + thinking level, sharing
		// the workspace models.dev resolver (E6, D1). The provider carries
		// ALL registered OpenAI-compatible profiles (the legacy fields form
		// the implicit default), so every model in the picker routes to its
		// owning endpoint.
		// One shared catalog cache per workspace: the endpoint's /v1/models
		// is a property of the endpoint, so N sessions must not download it
		// N times (E6 sibling of Resolver).
		ws.EndpointCatalog = llm.NewEndpointCatalog()
		// ...and for the /props capability probe: one dial per endpoint+model
		// per process, not per session.
		ws.PropsCapsCache = llm.NewPropsCapsCache()
		ws.ProviderFactory = func() llm.LLMProvider {
			wd := ws.GetWorkingDir()
			r := ws.GetRuntimeConfig()
			p := llm.NewOpenAIProviderWithProfiles(ws.providerProfiles(), r.OpenAIModel, wd, ws.Resolver)
			p.SetEndpointCatalog(ws.EndpointCatalog)
			p.SetPropsCapsCache(ws.PropsCapsCache)
			p.SetPromptCacheKey(llm.ProjectPromptCacheKey(wd))
			p.SetPreserveReasoningMode(r.PreserveReasoning)
			if m := ws.DefaultModel(); m != "" {
				_ = p.SetModel(m)
			}
			p.SetThinkingLevel(ws.ThinkingLevel)
			return p
		}
		// The default session's provider joins the shared catalog cache too:
		// the session hosting the workspace must not download the catalog
		// its siblings will reuse.
		if p, ok := a.Provider.(*llm.OpenAIProvider); ok {
			p.SetEndpointCatalog(ws.EndpointCatalog)
			p.SetPropsCapsCache(ws.PropsCapsCache)
		}
	} else {
		// Test/embed path: the agent was built with a custom provider (mock
		// or stub) that has no mutable model/thinking state to isolate, so
		// new sessions share it. E6's per-session isolation only matters for
		// the real OpenAIProvider.
		ws.ProviderFactory = func() llm.LLMProvider {
			return a.Provider
		}
	}
	// Point the initial agent at the workspace's shared, live-mutable stores
	// (see adoptInitialAgent): every host must agree on the same flag store,
	// board manager, skill manager, and code index, or a live settings toggle
	// updates the workspace while the focused session keeps reading its own
	// private values.
	ws.adoptInitialAgent(a)
	return ws
}

// adoptInitialAgent points the host's initial agent at the workspace's
// shared, live-mutable stores: the single feature-flag store, the single
// board manager, the skill manager, and the shared code index plus its
// watch. Session agents receive the same pointers through NewSessionAgent;
// without this call the initial (focused) session keeps the per-process
// values setup.go seeded from the startup config, so a live settings toggle
// would appear to work while changing nothing for the session on screen.
//
// This lives in the workspace constructor rather than in NewServer because
// it is host-independent: the TUI embeds the same workspace core through
// NewWorkspaceForHost and used to miss this wiring entirely. Idempotent —
// re-assigning the same pointers is harmless, and the server no longer
// repeats the assignments.
//
// Locking: reads only pointers published before the workspace is shared;
// every setter here is the agent's own atomic store.
func (ws *Workspace) adoptInitialAgent(a *agent.Agent) {
	if ws == nil || a == nil {
		return
	}
	a.SetFeatureFlags(ws.FeatureFlags())
	a.SetBoardManager(ws.GetBoardManager())
	a.SetSkillsManager(ws.skillsManager)
	a.SetCodeIndex(ws.CodeIndex())
	a.SetCodeIndexConfig(ws.codeIndexConfig)
	ws.SetCodeIndexWatchSync(a.SyncCodeIndexWatch)
	a.SyncCodeIndexWatch()
}
