package tui

import (
	"strconv"
	"strings"
	"time"

	"gogen/internal/agent"
	"gogen/internal/codeindex"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/onoff"
	"gogen/internal/server"
	"gogen/internal/treesitter"
)

// This file is the data + live-apply half of the settings panel; the modal
// (layout, keys, mouse, edit buffer) lives in settings_modal.go.
//
// Contract with the web settings modal: every row's key matches a name in
// the server's runtime-config registry (server.RuntimeConfigFieldNames). The
// five feature-flag rows (board, skills, terminal, codeIndex, reviewAgent) are
// the documented exception: the web carries them in the same config message
// outside the registry (handleWSFeatureFlags), and their live target here is
// the shared workspace flag store — pinned by
// TestSettingsFeatureFlagsReachWorkspace.
//
// A row may only exist here if the value is really live in the TUI process —
// a row whose apply does nothing is a lie the user cannot see. The drift test
// (settings_test.go) fails when the two tables diverge without an explicit
// exclusion, so a new web option cannot silently ship without a TUI decision.

// settingsKind is how one row is edited and rendered.
type settingsKind uint8

const (
	settingsOnOff  settingsKind = iota // cycle on/off
	settingsEnum                       // cycle through allowed values
	settingsInt                        // arrow-key step + typed edit
	settingsFloat                      // arrow-key step + typed edit
	settingsText                       // typed edit
	settingsSecret                     // typed edit, masked; blank keeps the stored value
)

// settingsRow is ONE settings row. get/set move the value in and out of the
// config overlay in its string form, so one row type covers every kind;
// ints/floats are parsed by settingsParse.
type settingsRow struct {
	key   string // must match a server.RuntimeConfigFieldNames entry
	group string
	label string
	kind  settingsKind
	// override is the context_overrides key toggled by this row in Custom.
	// The context limit has its own sentinel (0 = detect), never a CSV key.
	override string
	// allowed is the cyclable set for settingsOnOff/settingsEnum. The order
	// is the display order; the first entry is shown when the overlay is
	// empty (a zero value means "use the default").
	allowed []string
	// emptyMeans renders an empty overlay value (only used where empty is a
	// meaningful state, e.g. web_search_backend "" = duckduckgo).
	emptyMeans string
	// min/max/step bound the numeric kinds (arrow-key step; 0 = 1).
	min, max, step float64
	// forceSecrets marks a value the user typed here (an API key): the persist
	// that follows writes every secret and restricts the file to 0600, exactly
	// like the web's forceSecrets rows (web_auth_token, status_display_token).
	// Without it a freshly typed key would be dropped, because the file did not
	// store one before the edit.
	forceSecrets bool
	get          func(*config.Config) string
	set          func(*config.Config, string)
}

// settingsGroupOrder is the panel's display order. Groups are rendered as
// headers and are never selectable.
var settingsGroupOrder = []string{"Security", "Context", "Tools", "Features", "Index", "Project", "Sessions"}

// settingsTable is the live tier the TUI owns. Deliberately absent (see the
// exclusions in settings_test.go for the reasons):
//   - job_notices (per-session hooks are install-time wiring near the delivery
//     path; deferred to its own change);
//   - the board auto-review values (a WEB-host feature: the TUI installs no
//     review trigger, so they would never be read here);
//   - prompt templates (need a multi-line editor);
//   - the LAN status display (startup wiring, no TUI surface yet);
//   - MCP probe bounds and the restart-staged web/mcp settings (phase 4 shows
//     the readable ones as a "next start" group).
var settingsTable = []settingsRow{
	// --- Security -----------------------------------------------------
	{key: "commandSafety", group: "Security", label: "Command safety", kind: settingsEnum,
		allowed: []string{"blocklist", "allowlist", "off"},
		get:     func(c *config.Config) string { return c.CommandSafetyMode },
		set:     func(c *config.Config, v string) { c.CommandSafetyMode = v }},
	{key: "commandAllowlist", group: "Security", label: "Command allowlist", kind: settingsText,
		get: func(c *config.Config) string { return c.CommandAllowlist },
		set: func(c *config.Config, v string) { c.CommandAllowlist = v }},
	{key: "commandApproval", group: "Security", label: "Command approval", kind: settingsEnum,
		allowed: []string{"required", "off"},
		get:     func(c *config.Config) string { return c.CommandApproval },
		set:     func(c *config.Config, v string) { c.CommandApproval = v }},
	{key: "deleteApproval", group: "Security", label: "Delete approval", kind: settingsEnum,
		allowed: []string{"required", "off"},
		get:     func(c *config.Config) string { return c.DeleteApproval },
		set:     func(c *config.Config, v string) { c.DeleteApproval = v }},
	{key: "commandSandbox", group: "Security", label: "Command sandbox", kind: settingsEnum,
		allowed: []string{"off", "bwrap"},
		get:     func(c *config.Config) string { return c.CommandSandbox },
		set:     func(c *config.Config, v string) { c.CommandSandbox = v }},
	{key: "commandIdleTimeoutSecs", group: "Security", label: "Command idle timeout", kind: settingsInt,
		min: 0, max: 86400, step: 5,
		get: func(c *config.Config) string { return strconv.Itoa(c.CommandIdleTimeoutSecs) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.CommandIdleTimeoutSecs = n
			}
		}},

	// --- Context ------------------------------------------------------
	{key: "contextManagement", group: "Context", label: "Context management", kind: settingsEnum,
		allowed: []string{"auto", "custom", "manual"},
		get:     func(c *config.Config) string { return contextManagement(c.ContextManagement) },
		set:     func(c *config.Config, v string) { c.ContextManagement = v }},
	{key: "contextLimit", group: "Context", label: "Context limit", kind: settingsInt,
		min: 0, max: 10000000, step: 1000,
		get: func(c *config.Config) string { return strconv.Itoa(c.ContextLimit) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.ContextLimit = n
			}
		}},
	{key: "compactThreshold", group: "Context", label: "Compact threshold", kind: settingsFloat,
		override: "compact_threshold",
		min:      0, max: 1, step: 0.05,
		get: func(c *config.Config) string { return strconv.FormatFloat(c.CompactThreshold, 'f', -1, 64) },
		set: func(c *config.Config, v string) {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				c.CompactThreshold = f
			}
		}},
	{key: "compactKeepRecentMessages", group: "Context", label: "Keep recent messages", kind: settingsInt,
		override: "compact_keep_recent_messages",
		min:      0, max: 200, step: 1,
		get: func(c *config.Config) string { return strconv.Itoa(c.CompactKeepRecentMessages) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.CompactKeepRecentMessages = n
			}
		}},
	{key: "maxToolResultBytes", group: "Context", label: "Max tool result bytes", kind: settingsInt,
		override: "max_tool_result_bytes",
		min:      0, max: 100000000, step: 4096,
		get: func(c *config.Config) string { return strconv.Itoa(c.MaxToolResultBytes) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.MaxToolResultBytes = n
			}
		}},
	{key: "compactReserveTokens", group: "Context", label: "Compact reserve tokens", kind: settingsInt,
		override: "compact_reserve_tokens",
		min:      0, max: 1000000, step: 500,
		get: func(c *config.Config) string { return strconv.Itoa(c.CompactReserveTokens) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.CompactReserveTokens = n
			}
		}},
	{key: "compactLastResort", group: "Context", label: "Compact last resort", kind: settingsEnum,
		allowed: []string{"condense", "error"},
		get:     func(c *config.Config) string { return c.CompactLastResort },
		set:     func(c *config.Config, v string) { c.CompactLastResort = v }},
	{key: "smartCompact", group: "Context", label: "Smart compact", kind: settingsOnOff,
		override: "smart_compact",
		allowed:  []string{"off", "on"},
		get:      func(c *config.Config) string { return c.SmartCompact },
		set:      func(c *config.Config, v string) { c.SmartCompact = v }},
	{key: "contextMode", group: "Context", label: "Context mode", kind: settingsEnum,
		allowed: []string{config.DefaultContextMode, config.ContextModeDeepDive},
		get:     func(c *config.Config) string { return c.ContextMode },
		set:     func(c *config.Config, v string) { c.ContextMode = v }},

	// --- Tools --------------------------------------------------------
	{key: "webFetch", group: "Tools", label: "Web fetch", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.WebFetch },
		set:     func(c *config.Config, v string) { c.WebFetch = v }},
	{key: "webFetchMode", group: "Tools", label: "Web fetch mode", kind: settingsEnum,
		allowed: []string{"https", "all"},
		get:     func(c *config.Config) string { return c.WebFetchMode },
		set:     func(c *config.Config, v string) { c.WebFetchMode = v }},
	{key: "webAllowedDomains", group: "Tools", label: "Allowed domains", kind: settingsText,
		get: func(c *config.Config) string { return c.WebAllowedDomains },
		set: func(c *config.Config, v string) { c.WebAllowedDomains = v }},
	{key: "webSearch", group: "Tools", label: "Web search", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.WebSearch },
		set:     func(c *config.Config, v string) { c.WebSearch = v }},
	{key: "webSearchBackend", group: "Tools", label: "Search backend", kind: settingsEnum,
		allowed: []string{"", "brave"}, emptyMeans: "duckduckgo",
		get: func(c *config.Config) string { return c.WebSearchBackend },
		set: func(c *config.Config, v string) { c.WebSearchBackend = v }},
	{key: "webSearchApiKey", group: "Tools", label: "Search API key", kind: settingsSecret,
		forceSecrets: true,
		get:          func(c *config.Config) string { return c.WebSearchAPIKey },
		set:          func(c *config.Config, v string) { c.WebSearchAPIKey = v }},
	{key: "treesitter", group: "Tools", label: "Tree-sitter", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.TreeSitter },
		set:     func(c *config.Config, v string) { c.TreeSitter = v }},
	{key: "treesitterLangs", group: "Tools", label: "Tree-sitter langs", kind: settingsText,
		get: func(c *config.Config) string { return c.TreeSitterLangs },
		set: func(c *config.Config, v string) { c.TreeSitterLangs = v }},
	{key: "outputSpill", group: "Tools", label: "Output spill", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.OutputSpill },
		set:     func(c *config.Config, v string) { c.OutputSpill = v }},

	// --- Features -----------------------------------------------------
	// Cycles the shared workspace flag store (every session reads it) and
	// additionally sweeps the per-agent state the flag cannot carry: the
	// board manager and the code-index watch.
	{key: "board", group: "Features", label: "Project board", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.Board },
		set:     func(c *config.Config, v string) { c.Board = v }},
	{key: "skills", group: "Features", label: "Skills", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.Skills },
		set:     func(c *config.Config, v string) { c.Skills = v }},
	{key: "terminal", group: "Features", label: "Terminal tools", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.Terminal },
		set:     func(c *config.Config, v string) { c.Terminal = v }},
	{key: "codeIndex", group: "Features", label: "Code index", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.CodeIndex },
		set:     func(c *config.Config, v string) { c.CodeIndex = v }},
	{key: "reviewAgent", group: "Features", label: "Review agent", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.ReviewAgent },
		set:     func(c *config.Config, v string) { c.ReviewAgent = v }},
	{key: "boardMaxItems", group: "Features", label: "Board item cap", kind: settingsInt,
		min: 0, max: 100000, step: 10,
		get: func(c *config.Config) string { return strconv.Itoa(c.BoardMaxItems) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.BoardMaxItems = n
			}
		}},
	// Subagents: the flag alone cannot expose the tool — the host spawner must
	// exist too (featureTools requires a non-nil spawner), so the apply below
	// installs it on demand. The model/level/depth values ride along with it.
	{key: "subagent", group: "Features", label: "Subagents", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.Subagent },
		set:     func(c *config.Config, v string) { c.Subagent = v }},
	{key: "subagentMaxDepth", group: "Features", label: "Subagent max depth", kind: settingsInt,
		min: 0, max: 10, step: 1,
		get: func(c *config.Config) string { return strconv.Itoa(c.SubagentMaxDepth) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.SubagentMaxDepth = n
			}
		}},
	{key: "subagentMaxConcurrent", group: "Features", label: "Subagent concurrent", kind: settingsInt,
		min: 0, max: 64, step: 1,
		get: func(c *config.Config) string { return strconv.Itoa(c.SubagentMaxConcurrent) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.SubagentMaxConcurrent = n
			}
		}},
	{key: "subagentModel", group: "Features", label: "Subagent model", kind: settingsText,
		get: func(c *config.Config) string { return c.SubagentModel },
		set: func(c *config.Config, v string) { c.SubagentModel = v }},
	{key: "subagentThinkingLevel", group: "Features", label: "Subagent thinking", kind: settingsEnum,
		allowed: []string{"", "low", "medium", "high"}, emptyMeans: "inherit",
		get: func(c *config.Config) string { return c.SubagentThinkingLevel },
		set: func(c *config.Config, v string) { c.SubagentThinkingLevel = v }},
	{key: "automations", group: "Features", label: "Automations", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.Automations },
		set:     func(c *config.Config, v string) { c.Automations = v }},

	// --- Index --------------------------------------------------------
	// Every value here is read from the runtime overlay on the next search /
	// watch tick, so writing the overlay IS the live apply; the provider and
	// watch rows additionally restart the watch (SyncCodeIndexWatch), the same
	// pairing the web registry uses.
	{key: "codeIndexProvider", group: "Index", label: "Embed provider", kind: settingsText,
		get: func(c *config.Config) string { return c.CodeIndexProvider },
		set: func(c *config.Config, v string) { c.CodeIndexProvider = v }},
	{key: "codeIndexModel", group: "Index", label: "Embed model", kind: settingsText,
		get: func(c *config.Config) string { return c.CodeIndexModel },
		set: func(c *config.Config, v string) { c.CodeIndexModel = v }},
	{key: "codeIndexChunkLines", group: "Index", label: "Chunk lines", kind: settingsInt,
		min: 10, max: 200, step: 10,
		// get returns the EFFECTIVE pair (0/out-of-range in the file means the
		// built-in default), so the panel shows what the indexer will use
		// rather than a bare 0; set writes the normalized pair back.
		get: func(c *config.Config) string {
			lines, _ := c.CodeIndexChunk()
			return strconv.Itoa(lines)
		},
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.CodeIndexChunkLines = n
				// Same normalization the config registry applies in its set
				// closure: out-of-range values clamp, overlap < lines.
				c.CodeIndexChunkLines, c.CodeIndexChunkOverlap = config.NormalizeCodeIndexChunk(c.CodeIndexChunkLines, c.CodeIndexChunkOverlap)
			}
		}},
	{key: "codeIndexEmbedTokens", group: "Index", label: "Embed request tokens", kind: settingsInt,
		min: 256, max: 1048576, step: 256,
		get: func(c *config.Config) string { return strconv.Itoa(c.CodeIndexEmbedTokenLimit()) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.CodeIndexEmbedTokens = codeindex.EmbedTokenLimit(n)
			}
		}},
	{key: "codeIndexChunkOverlap", group: "Index", label: "Chunk overlap", kind: settingsInt,
		min: 0, max: 199, step: 1,
		// Effective value (see codeIndexChunkLines). Overlap is coupled to the
		// chunk size: the config clamps it to < lines, so stepping past lines-1
		// snaps back — documented in the cycle test.
		get: func(c *config.Config) string {
			_, overlap := c.CodeIndexChunk()
			return strconv.Itoa(overlap)
		},
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.CodeIndexChunkOverlap = n
				c.CodeIndexChunkLines, c.CodeIndexChunkOverlap = config.NormalizeCodeIndexChunk(c.CodeIndexChunkLines, c.CodeIndexChunkOverlap)
			}
		}},
	{key: "codeIndexWatch", group: "Index", label: "Watch files", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.CodeIndexWatch },
		set:     func(c *config.Config, v string) { c.CodeIndexWatch = v }},
	{key: "codeIndexRerank", group: "Index", label: "Rerank", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.CodeIndexRerank },
		set:     func(c *config.Config, v string) { c.CodeIndexRerank = v }},
	{key: "codeIndexRerankProvider", group: "Index", label: "Rerank provider", kind: settingsText,
		get: func(c *config.Config) string { return c.CodeIndexRerankProvider },
		set: func(c *config.Config, v string) { c.CodeIndexRerankProvider = v }},
	{key: "codeIndexRerankModel", group: "Index", label: "Rerank model", kind: settingsText,
		get: func(c *config.Config) string { return c.CodeIndexRerankModel },
		set: func(c *config.Config, v string) { c.CodeIndexRerankModel = v }},

	// --- Project ------------------------------------------------------
	{key: "testCommand", group: "Project", label: "Test command", kind: settingsText,
		get: func(c *config.Config) string { return c.TestCommand },
		set: func(c *config.Config, v string) { c.TestCommand = v }},
	{key: "lintCommand", group: "Project", label: "Lint command", kind: settingsText,
		get: func(c *config.Config) string { return c.LintCommand },
		set: func(c *config.Config, v string) { c.LintCommand = v }},
	{key: "agentInstructions", group: "Project", label: "Workspace instructions", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.AgentInstructions },
		set:     func(c *config.Config, v string) { c.AgentInstructions = v }},
	{key: "joinQueued", group: "Project", label: "Join queued messages", kind: settingsOnOff,
		allowed: []string{"off", "on"},
		get:     func(c *config.Config) string { return c.JoinQueued },
		set:     func(c *config.Config, v string) { c.JoinQueued = v }},

	// --- Sessions -----------------------------------------------------
	{key: "sessionMaxCount", group: "Sessions", label: "Max saved sessions", kind: settingsInt,
		min: 0, max: 100000, step: 10,
		get: func(c *config.Config) string { return strconv.Itoa(c.SessionMaxCount) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.SessionMaxCount = n
			}
		}},
	{key: "sessionMaxAgeDays", group: "Sessions", label: "Max session age (days)", kind: settingsInt,
		min: -1, max: 100000, step: 10,
		get: func(c *config.Config) string { return strconv.Itoa(c.SessionMaxAgeDays) },
		set: func(c *config.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				c.SessionMaxAgeDays = n
			}
		}},
	{key: "preserveReasoning", group: "Sessions", label: "Preserve reasoning", kind: settingsEnum,
		allowed: []string{"auto", "on", "off"},
		get:     func(c *config.Config) string { return c.PreserveReasoning },
		set:     func(c *config.Config, v string) { c.PreserveReasoning = v }},
}

// settingsRowIndex maps a key to its table index (-1 when unknown).
func settingsRowIndex(key string) int {
	for i := range settingsTable {
		if settingsTable[i].key == key {
			return i
		}
	}
	return -1
}

// settingsHost is the live-apply surface of one TUI process: the shared
// workspace (executor, runtime overlay, feature flags, session store) plus a
// sweep over the live sessions. It is the TUI counterpart of the *Server the
// web registry's applyLive closures take.
type settingsHost struct {
	m *Model
}

func newSettingsHost(m *Model) *settingsHost { return &settingsHost{m: m} }

// ws returns the shared workspace (nil in single-session embeds/tests).
func (h *settingsHost) ws() *server.Workspace {
	if h == nil || h.m == nil {
		return nil
	}
	return h.m.workspace
}

// eachAgent runs fn for every LIVE session agent: the focused one and the
// background sessions opened with /open. A nil agent (or a Model built
// without a live registry, as in tests) falls back to the focused agent.
func (h *settingsHost) eachAgent(fn func(*agent.Agent)) {
	if h == nil || h.m == nil {
		return
	}
	h.m.eachLiveAgent(fn)
}

// eachContext applies fn to every live session's context-manager settings.
// UpdateSettingsFunc merges against the CURRENT settings under one lock, so
// two single-field updates cannot interleave and revert each other — the same
// contract the web handler uses (applyContextField).
func (h *settingsHost) eachContext(fn func(*contextmgr.Settings)) {
	h.eachAgent(func(a *agent.Agent) {
		if a.Context == nil {
			return
		}
		a.Context.UpdateSettingsFunc(func(cur contextmgr.Settings) contextmgr.Settings {
			fn(&cur)
			return cur
		})
	})
}

// settingsRuntimeConfig returns the config overlay the panel edits: the
// workspace's live overlay when one exists, else the startup config (tests,
// single-session embeds).
func (m *Model) settingsRuntimeConfig() config.Config {
	if m != nil && m.workspace != nil {
		return m.workspace.GetRuntimeConfig()
	}
	if m != nil && m.cfg != nil {
		return *m.cfg
	}
	return config.Config{}
}

// storeSettingsRuntimeConfig publishes a panel edit back to the same overlay
// settingsRuntimeConfig read.
func (m *Model) storeSettingsRuntimeConfig(c config.Config) {
	if m == nil {
		return
	}
	if m.workspace != nil {
		m.workspace.SetRuntimeConfig(c)
		return
	}
	if m.cfg != nil {
		*m.cfg = c
	}
}

// applySetting pushes ONE committed setting to its live target. It mirrors the
// web registry's applyLive closures (config_registry.go) with the TUI's
// session sweep; the switch is keyed by the same config keys so the two
// implementations can be compared row by row.
//
// Every case tolerates a nil workspace (tests/embeds): the overlay write that
// precedes it is then the only effect, which is exactly the pre-panel
// behavior of those settings in a bare TUI process.
func applySetting(h *settingsHost, key string, c *config.Config) {
	if h == nil || c == nil {
		return
	}
	ws := h.ws()
	switch key {
	case "commandSafety", "commandAllowlist":
		if ws != nil {
			ws.Exec.SetCommandGuard(c.CommandSafetyMode, agent.ParseAllowlist(c.CommandAllowlist))
		}
	case "commandApproval":
		if ws != nil {
			ws.Exec.SetCommandApproval(!strings.EqualFold(c.CommandApproval, "off"))
		}
	case "deleteApproval":
		if ws != nil {
			ws.Exec.SetDeleteApproval(!strings.EqualFold(c.DeleteApproval, "off"))
		}
	case "commandSandbox":
		if ws != nil {
			ws.Exec.SetSandbox(c.CommandSandbox)
		}
	case "commandIdleTimeoutSecs":
		if ws != nil {
			ws.Exec.SetIdleTimeout(time.Duration(c.CommandIdleTimeoutSecs) * time.Second)
		}
	case "contextLimit":
		h.eachAgent(func(a *agent.Agent) {
			if a.Context != nil {
				// A user can explicitly pin the current detected value.
				a.Context.SetConfiguredLimit(c.ContextLimit)
			}
		})
	case "contextManagement", "contextOverrides", "compactThreshold", "compactKeepRecentMessages",
		"maxToolResultBytes", "compactReserveTokens", "smartCompact":
		h.applyContextPolicy(key, c)
	case "compactLastResort":
		h.eachContext(func(s *contextmgr.Settings) { s.CompactLastResort = c.CompactLastResort })
	case "contextMode":
		deepDive := c.DeepDiveContext()
		h.eachAgent(func(a *agent.Agent) { a.SetDeepDive(deepDive) })
	case "webFetch":
		agent.ConfigureWebFetch(onoff.Enabled(c.WebFetch), c.WebFetchMode, c.WebAllowedDomains)
	case "webFetchMode":
		agent.ConfigureWebFetch(onoff.Enabled(c.WebFetch), c.WebFetchMode, c.WebAllowedDomains)
	case "webAllowedDomains":
		agent.ConfigureWebFetch(onoff.Enabled(c.WebFetch), c.WebFetchMode, c.WebAllowedDomains)
	case "webSearch":
		agent.ConfigureWebSearchEnabled(onoff.Enabled(c.WebSearch))
	case "webSearchBackend", "webSearchApiKey":
		agent.ConfigureWebSearch(c.WebSearchBackend, c.WebSearchAPIKey)
	case "treesitter", "treesitterLangs":
		treesitter.Configure(onoff.Enabled(c.TreeSitter), c.TreeSitterLangs)
	case "outputSpill":
		agent.ConfigureOutputSpill(onoff.Enabled(c.OutputSpill))
	case "board":
		if ws != nil {
			h.applyBoard(onoff.Enabled(c.Board))
		}
	case "skills":
		if ws != nil {
			ws.SetSkillsEnabled(onoff.Enabled(c.Skills))
		}
	case "terminal":
		if ws != nil {
			ws.SetTerminalEnabled(onoff.Enabled(c.Terminal))
		}
	case "codeIndex":
		if ws != nil {
			ws.SetCodeIndexEnabled(onoff.Enabled(c.CodeIndex))
			ws.SyncCodeIndexWatch()
		}
	case "reviewAgent":
		if ws != nil {
			ws.SetReviewAgentEnabled(onoff.Enabled(c.ReviewAgent))
		}
	case "testCommand", "lintCommand":
		test, lint := c.TestCommand, c.LintCommand
		h.eachAgent(func(a *agent.Agent) { a.SetTestLintCommands(test, lint) })
	case "agentInstructions":
		on := onoff.Enabled(c.AgentInstructions)
		h.eachAgent(func(a *agent.Agent) {
			a.SetInstructionsEnabled(on)
			if on {
				// The section is only rendered while the flag is on, so enabling
				// it must re-render from the agent's current working dir.
				a.RefreshWorkspaceInstructions(a.WorkingDirSnapshot())
			}
		})
	case "sessionMaxCount", "sessionMaxAgeDays":
		if ws != nil && ws.Store != nil {
			ws.Store.SetRetention(c.SessionMaxCount, c.SessionMaxAgeDays)
			// The web apply prunes immediately; the TUI has no registry, so it
			// passes the live session ids as the keep set (same contract as
			// Server.pruneSessions). Without this a lowered cap would not take
			// effect until the store's next save.
			if h.m != nil && h.m.lives != nil {
				keep := make([]string, 0, len(h.m.lives.sessions))
				for _, s := range h.m.lives.sessions {
					if s != nil && s.agent != nil && s.agent.SessionID != "" {
						keep = append(keep, s.agent.SessionID)
					}
				}
				ws.Store.Prune(ws.GetWorkingDir(), keep...)
			}
		}
	case "preserveReasoning":
		mode := c.PreserveReasoning
		h.eachAgent(func(a *agent.Agent) {
			if p, ok := a.Provider.(interface{ SetPreserveReasoningMode(string) }); ok {
				p.SetPreserveReasoningMode(mode)
			}
		})
	case "boardMaxItems":
		if ws != nil {
			ws.ApplyBoardItemLimit()
		}
	case "subagent":
		on := onoff.Enabled(c.Subagent)
		if ws != nil {
			ws.SetSubagentEnabled(on)
		}
		if on && h.m != nil {
			// The flag alone cannot expose the tool: featureTools also requires
			// a non-nil spawner. Enabling installs the host spawner on the
			// workspace (sessions created later inherit it) and on every live
			// session agent. Disabling only clears the flag — the tool
			// disappears while children already running keep their host, the
			// same model the web server uses.
			h.m.installLiveSubagentSpawner()
		}
	case "subagentMaxDepth":
		if ws != nil {
			ws.SetSubagentMaxDepth(c.SubagentMaxDepth)
		}
	case "subagentMaxConcurrent":
		if ws != nil {
			ws.SetSubagentMaxConcurrent(c.SubagentMaxConcurrent)
		}
	case "automations":
		on := onoff.Enabled(c.Automations)
		if ws != nil {
			ws.SetAutomationsEnabled(on)
		}
		// The scheduler is a host resource, not an agent flag: drive the host
		// handle too (nil in tests, where only the flag changes).
		if h.m != nil {
			h.m.automations.Sync(on)
		}
	case "joinQueued":
		if ws != nil {
			ws.SetJoinQueued(c.JoinQueuedEnabled())
		}
	case "codeIndexProvider", "codeIndexWatch":
		// Everything else in the Index group is read from the overlay on the
		// next search; these two also arm/disarm the filesystem watch.
		if ws != nil {
			ws.SyncCodeIndexWatch()
		}
	}
}

// eachLiveAgent runs fn for every live session agent: the focused one and the
// background sessions opened with /open. A Model built without a live registry
// (tests, single-session embeds) falls back to the focused agent.
func (m *Model) eachLiveAgent(fn func(*agent.Agent)) {
	if m == nil || fn == nil {
		return
	}
	if m.lives == nil || len(m.lives.sessions) == 0 {
		if m.agent != nil {
			fn(m.agent)
		}
		return
	}
	for _, s := range m.lives.sessions {
		if s != nil && s.agent != nil {
			fn(s.agent)
		}
	}
}

// subagentsEnabled reports the LIVE subagent flag: the shared workspace store in
// production (a settings toggle flips it), the startup config in tests/embeds.
func (m *Model) subagentsEnabled() bool {
	if m == nil {
		return false
	}
	if m.workspace != nil {
		return m.workspace.GetSubagentEnabled()
	}
	return m.cfg != nil && m.cfg.SubagentEnabled()
}

// installLiveSubagentSpawner wires the host spawner on demand: the enable path
// of the live subagent toggle. ONE spawner per host — it is installed on the
// workspace (so sessions created later inherit it) and on every live session
// agent, with the /subagents recorder attached and the program sender wired when
// the event loop exists.
//
// A Model built directly (tests) has no program: the sender stays nil and a
// background spawn reports "the terminal UI is not running" instead of blocking
// (the same contract as installSubagentSpawner).
func (m *Model) installLiveSubagentSpawner() {
	if m == nil || m.cfg == nil || m.spawner != nil {
		return
	}
	sp := newTUISubagentSpawner(m.cfg, m.workspace)
	m.spawner = sp
	sp.setRecorder(m.recordSubagent)
	if m.program != nil {
		sender := hostSender{p: m.program, updating: &m.inUpdate, stopped: &m.programStopped}
		sp.setSender(func() programSender { return sender }, &m.programStopped)
	}
	if m.workspace != nil {
		m.workspace.SetSubagentSpawner(sp)
	}
	m.eachLiveAgent(func(a *agent.Agent) { a.SetSubagentSpawner(sp) })
}

// applyBoard turns the board feature on/off for every live session: the flag
// lives in the shared store (so a toggle is visible immediately), and the
// manager pointer needs pushing because it is per-agent state the flag cannot
// carry (the web server does the same in applyBoardManagerToAll). Enabling
// creates the shared manager on first use.
func (h *settingsHost) applyBoard(on bool) {
	ws := h.ws()
	ws.SetBoardEnabled(on)
	var bm *agent.BoardManager
	if on {
		bm = ws.EnsureBoardManager()
	}
	h.eachAgent(func(a *agent.Agent) { a.SetBoardManager(bm) })
}

// settingsParse validates and normalizes a raw edit for one row. It returns
// the value to store plus ok=false when the input is not acceptable (the
// caller keeps the row in edit mode and shows the hint).
func settingsParse(row settingsRow, raw string) (string, bool) {
	switch row.kind {
	case settingsOnOff:
		on, ok := onoff.Parse(raw)
		if !ok {
			return "", false
		}
		if on {
			return "on", true
		}
		return "off", true
	case settingsEnum:
		for _, a := range row.allowed {
			if strings.EqualFold(strings.TrimSpace(raw), a) {
				return a, true
			}
		}
		// An empty value is a legal state only where the row declares it.
		if strings.TrimSpace(raw) == "" && row.emptyMeans != "" {
			return "", true
		}
		return "", false
	case settingsInt:
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || float64(n) < row.min || float64(n) > row.max {
			return "", false
		}
		return strconv.Itoa(n), true
	case settingsFloat:
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || f < row.min || f > row.max {
			return "", false
		}
		return strconv.FormatFloat(f, 'f', -1, 64), true
	default: // text, secret
		return strings.TrimSpace(raw), true
	}
}

// settingsStep returns v advanced by one arrow-key step, clamped to the row's
// bounds. direction is -1 (left) or +1 (right).
func settingsStep(row settingsRow, v string, direction int) string {
	step := row.step
	switch row.kind {
	case settingsInt:
		if step < 1 {
			step = 1
		}
		n, _ := strconv.Atoi(v)
		next := float64(n) + step*float64(direction)
		if next < row.min {
			next = row.min
		}
		if next > row.max {
			next = row.max
		}
		return strconv.Itoa(int(next))
	case settingsFloat:
		if step <= 0 {
			step = 0.05
		}
		f, _ := strconv.ParseFloat(v, 64)
		next := f + step*float64(direction)
		if next < row.min {
			next = row.min
		}
		if next > row.max {
			next = row.max
		}
		return strconv.FormatFloat(next, 'f', -1, 64)
	}
	return v
}

// settingsCycle returns the next/previous allowed value for an enum or on/off
// row, starting from the first entry when the stored value is not in the set
// (an empty overlay value means "default").
func settingsCycle(row settingsRow, v string, direction int) string {
	if len(row.allowed) == 0 {
		return v
	}
	idx := -1
	for i, a := range row.allowed {
		if strings.EqualFold(v, a) {
			idx = i
			break
		}
	}
	if idx < 0 {
		// Empty means "use the default", and the panel RENDERS the first
		// allowed value as the active one — so a move must start from there
		// and advance (pressing right on an unset `on/off` row selects "on",
		// not "off" again).
		idx = 0
	}
	n := len(row.allowed)
	idx = ((idx+direction)%n + n) % n
	return row.allowed[idx]
}

// settingsDisplayValue is the value text a row renders while browsing.
func settingsDisplayValue(row settingsRow, v string) string {
	if row.kind == settingsSecret {
		if v == "" {
			return "(unset)"
		}
		return "••••"
	}
	if v == "" && row.emptyMeans != "" {
		return row.emptyMeans
	}
	if v == "" {
		return "(default)"
	}
	if row.kind == settingsOnOff || row.kind == settingsEnum {
		// Render the matched allowed spelling (case-canonical).
		for _, a := range row.allowed {
			if strings.EqualFold(v, a) {
				return a
			}
		}
	}
	// singleRow: the value renders as ONE box row (see splitModalRows) and the
	// panel hit-tests its rows by index, so a config value carrying a newline
	// (a hand-edited file, a paste into the inline editor) must not split the
	// row and shift every row below it off its click target.
	return singleRow(v)
}
