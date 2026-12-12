package contextmgr

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"gogen/internal/config"
	"gogen/internal/debuglog"
	"gogen/internal/llm"
	"gogen/internal/onoff"
)

// SummaryPrefix marks messages produced by compaction. Summaries are stored
// as assistant-role messages today; the prefix also identifies legacy
// user-role summaries, which must never be treated as real user messages
// (firstUserIndex, PinManager).
const SummaryPrefix = "[Session summary — earlier conversation condensed]\n"

// ProgressSummaryPrefix marks the deep-dive progress summary: the work since
// the latest user request, which sits verbatim right before it.
const ProgressSummaryPrefix = "[Progress summary — work on the current request so far]\n"

const maxSummarizeDepth = 8

// CondensedMessagePrefix marks a message that the last-resort condensation
// (Phase 0e) replaced in place: the original was too large for the context
// window and was archived to the session's archive sidecar. The marker
// makes a condensed message ineligible for a second condensation (the
// idempotency guard that keeps the last-resort path from re-firing on the
// same message) and identifies it to the UI.
const CondensedMessagePrefix = "[Message condensed — the original was too large for the context window and was archived]\n"

// ErrNotEnoughHistory is returned when the middle is below the minimum size
// worth summarizing. It is the split's answer, not a summarizer failure: a
// shrinking-tail retry includes more of the history in the next middle.
var ErrNotEnoughHistory = errors.New("not enough history to compact")

// ErrSummaryNotSmaller is returned by CompactPinned/CompactPinnedWithKeep when
// the framed summary (SummaryPrefix + summary) is not strictly smaller than
// the summarized middle. The compaction is refused without mutating history:
// a summary as big as what it replaced saves nothing, and in the emergency
// fit loop a non-shrinking iteration would never converge — refusing it
// guarantees every accepted iteration strictly shrinks the conversation.
var ErrSummaryNotSmaller = errors.New("summary not smaller than the summarized region")

// defaultMinMiddleTokens is the smallest middle (estimated tokens) worth
// summarizing. Compacting a smaller middle makes the model echo the one or
// two messages it is asked to summarize — a conversation reply, not a recap —
// so the compaction is refused instead. Manager.minMiddleTokens holds the
// effective value (tunable to 0 in tests that exercise tiny histories).
const defaultMinMiddleTokens = 500

// WarnThreshold is the fraction of the context limit at which the
// near-compact warning (web banner, statusbar color) appears. It is
// deliberately decoupled from the auto-compaction trigger (CompactThreshold)
// so the UI warns before compaction fires, giving the user lead time to
// compact manually. The TUI statusbar and the web banner both read this
// constant so the thresholds cannot drift apart.
const WarnThreshold = 0.75

// summaryFraming is the shared opening line of both summarization prompts
// (summaryInstruction and the summarizeText prompt). The framing keeps the
// model from continuing the conversation — an earlier instruction without it
// made models reply to the head question instead of summarizing.
const summaryFraming = "This is a summarization task, not a conversation turn."

// summaryPreserveList is the shared preservation list embedded in both
// summarization prompts.
const summaryPreserveList = `Preserve:
- The user's original goal and any changes to it
` + summaryWorkBullets + `
- Pending work and the current state`

// summaryWorkBullets are the preservation bullets about the work itself,
// shared by summaryPreserveList and progressSummaryInstruction.
const summaryWorkBullets = `- Files touched and why they matter
- Key findings from tool results (errors, line numbers, search hits)
- Technical decisions made
- Errors encountered and how they were fixed`

// summaryInstruction is the trailing USER-role message appended to the
// summarization request. The request carries the wire prefix (system/
// enrichment messages) plus everything up to the compaction tail start, so
// the provider can serve the bulk of it from its prompt cache (the prefix
// is byte-identical to the last real turn). The instruction is a user
// message because a trailing system message is not portable: OpenAI-style
// endpoints tolerate it, but Anthropic rejects system-role messages inside
// the message list and strict Jinja chat templates (Qwen3 and similar)
// raise "System message must be at the beginning" with a 500. The task
// framing (summaryFraming) keeps the model from continuing the conversation
// — an earlier trailing user instruction without that framing made models
// reply to the head question instead of summarizing. The model is asked to
// summarize only the middle — the first user message (the head) and the tail
// are preserved verbatim by construction, so they are excluded here and the
// cut messages are never mentioned.
const summaryInstruction = summaryOpening + `

Summarize everything after the first user message in the transcript above. The first user message and any leading context before it are preserved verbatim and excluded from this summary.

` + summaryPreserveList + `

` + summaryClosing

// Guidance for summarization requests only, never for ordinary chat turns.
const deepDiveConstraints = `- Still-applicable user constraints, including exclusions, exact limits and decisions. Respect later corrections; do not revive superseded instructions.`

// sessionSummaryInstruction is the deep-dive session summary. The transcript
// is the pre-head, the preserved head, and the messages between that head
// and the current request. The head is the first real request. A job
// notice, a subagent notice, or a read_image caption before it is
// user-role and stays in the pre-head, so "the first user message" would
// name that notice and tell the model to summarize the head. Default mode
// keeps summaryInstruction, where that first user-role message is the head.
const sessionSummaryInstruction = summaryOpening + `

Summarize the messages after the preserved head in the transcript above. The head is the first real user request. Job notices, subagent notices, and read_image captions before that head are preserved with it and must not become the cut point. The head and everything before it are excluded from this summary.

` + summaryPreserveList + `
` + deepDiveConstraints + `

` + summaryClosing

// progressSummaryInstruction asks for the deep-dive progress summary: the
// work after the current request. The request and everything before it are
// on the wire as context (on the first compaction after a request, the part
// before it is summarized in the same pass), so only the work since is
// recapped. The cut is that request, not "the most recent user-role
// message": job notices, subagent notices, and read_image captions in the
// progress region are user-role but machine-written, and belong in the
// recap of the work, not as a new cut point.
const progressSummaryInstruction = summaryOpening + `

Summarize the work done on the current request so far — the messages after that request in the transcript above. The current request and everything before it are kept as context and excluded from this summary. Job notices, subagent notices, and read_image captions that appear after the request are part of the work to recap; they are not a new request and must not become the cut point.
Standalone acknowledgments and requests to continue are part of the work, not a new cut point. Retain any decision they confirmed.

Preserve:
` + summaryWorkBullets + `
- What is done for the current request and what remains
` + deepDiveConstraints + `

` + summaryClosing

// summaryOpening and summaryClosing frame both continuation-summary
// instructions.
const summaryOpening = summaryFraming + ` Do not reply to any question in the transcript above. Do not continue the conversation. Do not quote or repeat any message verbatim.`

const summaryClosing = `Be concise but keep the facts the agent needs to continue without re-reading the summarized messages. Write a concise factual recap in the third person covering only what is in the transcript. Do not invent information. The recap will be inserted into the conversation in place of the summarized messages.

Output only the recap text — no preamble, no markdown headings, no dialogue.`

// Settings controls context window management.
type Settings struct {
	ContextManagement         string
	ContextOverrides          string
	ContextLimit              int
	CompactThreshold          float64
	CompactKeepRecentMessages int
	MaxToolResultBytes        int
	CompactReserveTokens      int
	// CompactLastResort is the last-resort condensation mode (Phase 0e)
	// for a message that cannot fit the context window even after all
	// compaction: "condense" (default) condenses the message in place via
	// the summarizer; "error" makes the caller return a diagnostic instead.
	// normalizeSettings clamps any other value to "condense".
	CompactLastResort string
	// SmartCompact compacts during a tool loop, before the next tool runs,
	// once the conversation is over the compact budget. It also stops a
	// thinking stream while there is still room to summarize. Off (the
	// default) leaves compaction at a user-message boundary.
	//
	// CompactThreshold 0 wins over this switch: the mid-think cut still
	// happens, but nothing is summarized and the cut ends the turn with a
	// note (compact_threshold 0 means "never compact automatically").
	SmartCompact bool
	// DeepDive (context_mode: deep_dive) keeps the latest substantive request
	// verbatim through compaction: first user message, summary of what came
	// before the request, the request, a progress summary of the work since,
	// then the recent tail. Off keeps the single-summary layout.
	DeepDive bool
}

// DefaultSettings returns defaults; ContextLimit 0 means resolve from the provider at runtime.
func DefaultSettings() Settings {
	return Settings{
		ContextLimit:              0,
		CompactThreshold:          config.DefaultCompactThreshold,
		CompactKeepRecentMessages: config.DefaultCompactKeepRecentMessages,
		MaxToolResultBytes:        config.DefaultMaxToolResultBytes,
		CompactReserveTokens:      config.DefaultCompactReserveTokens,
		CompactLastResort:         config.DefaultCompactLastResort,
	}
}

// SettingsFromConfig maps the context-management fields of a config onto
// Settings. A nil config gives DefaultSettings.
func SettingsFromConfig(c *config.Config) Settings {
	if c == nil {
		return DefaultSettings()
	}
	return Settings{
		ContextManagement:         c.ContextManagement,
		ContextOverrides:          c.ContextOverrides,
		ContextLimit:              c.ContextLimit,
		CompactThreshold:          c.CompactThreshold,
		CompactKeepRecentMessages: c.CompactKeepRecentMessages,
		MaxToolResultBytes:        c.MaxToolResultBytes,
		CompactReserveTokens:      c.CompactReserveTokens,
		CompactLastResort:         c.CompactLastResort,
		SmartCompact:              onoff.Enabled(c.SmartCompact),
		DeepDive:                  c.DeepDiveContext(),
	}
}

// Manager builds LLM views and compacts canonical conversation history.
type Manager struct {
	Settings Settings
	Provider llm.LLMProvider
	// minMiddleTokens is the smallest middle (estimated tokens) worth
	// summarizing (see defaultMinMiddleTokens); tests may set it to 0.
	minMiddleTokens int
	// requireSummaryShrink enables the smaller-summary guard in
	// CompactPinnedWithKeep (see ErrSummaryNotSmaller). NewManager enables
	// it; tests may disable it to exercise tiny histories whose framed
	// summary cannot possibly shrink the middle.
	requireSummaryShrink bool
	mu                   sync.RWMutex
	limitResolved        bool
	configuredLimit      int // retained, but ignored in Auto
	reportedLimit        int // raw advertisement, diagnostic only when pinned
	selfHosted           bool
	limitSource          string
	limitEpoch           uint64
	recheckedAfterLoad   bool
	// lastLimitAttempt is when the last probe FAILED to resolve the window.
	// EnsureContextLimit throttles retries to limitRetryInterval so an
	// unresolvable model (no provider n_ctx, no models.dev entry) does not
	// pay a bounded provider probe on every round of a turn while staying
	// unresolved (and displayed as unknown) instead of being pinned to the
	// display fallback. Guarded by mu.
	lastLimitAttempt time.Time
}

func NewManager(provider llm.LLMProvider, settings Settings) *Manager {
	settings = normalizeSettings(settings)
	m := &Manager{
		Settings:             settings,
		Provider:             provider,
		minMiddleTokens:      defaultMinMiddleTokens,
		requireSummaryShrink: true,
		configuredLimit:      max(0, settings.ContextLimit),
	}
	m.resetLimitLocked()
	return m
}

// limitRetryInterval throttles re-probes of an unresolved context window
// (see lastLimitAttempt). A var so tests can shrink it.
var limitRetryInterval = 30 * time.Second

// normalizeSettings clamps invalid values to defaults. 0 is meaningful for
// these fields (see Settings docs): compact_threshold 0 disables
// auto-compaction, compact_keep_recent_messages 0 keeps no recent messages on
// compaction, max_tool_result_bytes 0 removes the truncation cap,
// compact_reserve_tokens 0 reserves no tokens. Only negative values are
// invalid and fall back to defaults.
func normalizeSettings(settings Settings) Settings {
	def := DefaultSettings()
	if settings.CompactThreshold < 0 || settings.CompactThreshold > 1 {
		settings.CompactThreshold = def.CompactThreshold
	}
	if settings.CompactKeepRecentMessages < 0 {
		settings.CompactKeepRecentMessages = def.CompactKeepRecentMessages
	}
	if settings.MaxToolResultBytes < 0 {
		settings.MaxToolResultBytes = def.MaxToolResultBytes
	}
	if settings.CompactReserveTokens < 0 {
		settings.CompactReserveTokens = def.CompactReserveTokens
	}
	settings.CompactLastResort = normalizeCompactLastResort(settings.CompactLastResort)
	return settings
}

// normalizeCompactLastResort clamps the last-resort condensation mode to the
// two known values: "error" passes through (case-insensitive), everything
// else — including an empty value — is "condense" (the default).
func normalizeCompactLastResort(v string) string {
	if strings.EqualFold(strings.TrimSpace(v), "error") {
		return "error"
	}
	return config.DefaultCompactLastResort
}

// UpdateSettings replaces the context-management settings at runtime (the
// web settings modal). Zero values are meaningful and pass through unchanged
// (same semantics as NewManager); a ContextLimit of 0 returns to provider
// resolution. All reads are internally synchronized (m.mu), so a running
// turn sees the new settings on its next snapshot/compact check.
//
// The ContextLimit's manual/resolved distinction is preserved when the
// incoming value is UNCHANGED (the per-field settings push sends each
// session's current values back for fields it does not touch): a
// provider-resolved limit (set via SetContextLimit on restore) must not
// become a manual pin — that would stop RefreshAfterModelChange from
// re-resolving for a new model — and a manual pin must not silently become
// auto. Only an explicitly changed value re-derives the state: > 0 pins a
// manual limit, 0 returns to provider resolution.
func (m *Manager) UpdateSettings(settings Settings) {
	settings = normalizeSettings(settings)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applySettingsLocked(settings)
}

// UpdateSettingsFunc applies fn to the current settings and stores the merged
// result atomically: the read (previous values) and the write (merged result)
// happen under one m.mu critical section. With separate SettingsSnapshot +
// UpdateSettings calls, two concurrent single-field updates (the web settings
// modal's per-field push from several tabs) can interleave so the second
// caller's snapshot predates the first caller's write, silently reverting the
// first field. fn must mutate only the settings it owns; the merged result
// gets the same ContextLimit semantics as UpdateSettings (an unchanged limit
// preserves the manual/resolved distinction, an explicitly changed value
// re-derives it).
func (m *Manager) UpdateSettingsFunc(fn func(Settings) Settings) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applySettingsLocked(normalizeSettings(fn(m.Settings)))
}

// applySettingsLocked stores next and re-derives the ContextLimit
// manual/resolved state when the value changed. Caller holds m.mu.
func (m *Manager) applySettingsLocked(next Settings) {
	limitChanged := next.ContextLimit != m.Settings.ContextLimit
	wasPinned := m.pinnedLocked()
	m.Settings = next
	if limitChanged {
		m.configuredLimit = max(0, next.ContextLimit)
	}
	if limitChanged || wasPinned != m.pinnedLocked() {
		m.resetLimitLocked()
	} else if m.selfHosted && (m.limitSource == "catalog" || m.limitSource == "registry") {
		// A mode change can make the same advertisement provisional.
		m.applyReportedLimitLocked()
	}
}

// SettingsSnapshot returns a copy of the current settings (web settings
// modal display). Internally synchronized.
func (m *Manager) SettingsSnapshot() Settings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.Settings
}

// RefreshAfterModelChange updates the context limit for the newly selected model.
// Provider I/O runs without holding m.mu so Snapshot/ContextStats are not stalled
// behind a slow /v1/models call.
func (m *Manager) RefreshAfterModelChange(ctx context.Context) {
	m.InvalidateContextLimit()
	m.EnsureContextLimit(ctx)
}

// InvalidateContextLimit drops route-specific estimates and invalidates any
// in-flight probe without provider I/O. Explicit pins survive endpoint changes.
func (m *Manager) InvalidateContextLimit() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetLimitLocked()
}

// EnsureContextLimit resolves the active route outside the lock. A late
// response must not overwrite a newer probe, model switch or user override.
func (m *Manager) EnsureContextLimit(ctx context.Context) {
	type windowProvider interface {
		ContextWindow(context.Context) (int, string, error)
	}
	type routeWindowProvider interface {
		ProbeContextWindow(context.Context, bool) (int, string, bool, error)
	}
	p, detailed := m.Provider.(windowProvider)
	route, scoped := m.Provider.(routeWindowProvider)
	m.mu.Lock()
	interval := limitRetryInterval
	if m.limitResolved {
		if !detailed && !scoped {
			m.mu.Unlock()
			return
		}
		interval = 5 * time.Minute
	}
	if time.Since(m.lastLimitAttempt) < interval || m.Provider == nil || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	afterLoad := m.selfHosted && m.recheckedAfterLoad && m.lastLimitAttempt.IsZero()
	m.lastLimitAttempt = time.Now()
	m.limitEpoch++
	epoch := m.limitEpoch
	m.mu.Unlock()

	var limit int
	var err error
	var selfHosted bool
	source := "provider"
	if scoped {
		limit, source, selfHosted, err = route.ProbeContextWindow(ctx, afterLoad)
	} else if detailed {
		limit, source, err = p.ContextWindow(ctx)
	} else {
		limit, err = m.Provider.ModelContextLimit(ctx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if epoch != m.limitEpoch {
		return
	}
	if ctx.Err() != nil {
		m.lastLimitAttempt = time.Time{}
		return
	}
	if err != nil {
		return
	}
	if limit <= 0 {
		// Even an unloaded model with no advertised capacity needs the
		// one-shot metadata refresh after its first successful inference.
		if selfHosted && (m.limitSource == "fallback" || m.limitSource == "restored") {
			m.selfHosted = true
			if m.adaptiveLocked() && !m.pinnedLocked() {
				m.Settings.ContextLimit, m.limitSource, m.limitResolved = 0, "fallback", false
			}
		}
		return
	}
	if m.limitSource == "runtime" && (source == "registry" || source == "catalog") {
		return // weaker evidence cannot replace a confirmed serving window
	}
	m.reportedLimit = limit
	if m.pinnedLocked() {
		return // advisory only, including when the configured value is higher
	}
	m.limitSource, m.selfHosted = source, selfHosted
	m.applyReportedLimitLocked()
}

// ContextLimit returns the resolved context window size.
func (m *Manager) ContextLimit() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.Settings.ContextLimit
}

// ResolvedContextLimit returns the context window when it has actually been
// resolved for the current model (provider probe, restored snapshot, or a
// manual pin) and 0 when Settings.ContextLimit is only the display fallback
// for an unresolved window. Persistence uses it so a session snapshot never
// stores a guess — or another model's window kept during a failed refresh —
// as the session's resolved limit, which a later restore would pre-warm as
// fact.
func (m *Manager) ResolvedContextLimit() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.limitResolved {
		return 0
	}
	return m.Settings.ContextLimit
}

// CompactBudget returns the token budget at which auto-compaction triggers
// (CompactThreshold fraction of the context limit, minus the reserve). The
// caller can compare a cached token total against this to avoid re-tokenizing
// the whole conversation.
func (m *Manager) CompactBudget() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.compactBudgetLocked()
}

// HardLimit returns the token count at which the provider will refuse a
// request: the context window minus the post-compaction reserve. The
// emergency compaction tier (Agent.emergencyCompactDue) fires when the
// conversation total reaches this, bypassing the failure backoff.
func (m *Manager) HardLimit() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s := m.effectiveLocked()
	if m.adaptiveLocked() {
		return s.ContextLimit - s.CompactReserveTokens
	}
	return m.Settings.ContextLimit - s.CompactReserveTokens
}

// CompactLastResort returns the last-resort condensation mode (Phase 0e):
// "condense" or "error" (see Settings.CompactLastResort). Internally
// synchronized.
func (m *Manager) CompactLastResort() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.Settings.CompactLastResort
}

// SmartCompact reports whether compaction also runs inside a tool loop.
func (m *Manager) SmartCompact() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effectiveLocked().SmartCompact
}

// DeepDive reports whether compaction keeps the latest substantive request
// verbatim (context_mode: deep_dive).
func (m *Manager) DeepDive() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.Settings.DeepDive
}

// SmartCompactStopAt is the in-flight token count at which a thinking
// stream should stop so a summary still fits. It is the context window
// minus the reserve and the summary output allowance.
func (m *Manager) SmartCompactStopAt() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s := m.effectiveLocked()
	allowance := summaryOutputAllowance
	if s.ContextManagement == "auto" || s.ContextManagement == "custom" {
		allowance = min(allowance, s.ContextLimit/8)
	}
	return max(1, s.ContextLimit-s.CompactReserveTokens-allowance)
}

// EmergencySummaryAllowance is the token budget assumed for the summary
// output when sizing the emergency compaction middle: the middle must be
// large enough to save (total - hardLimit) PLUS this much, so the summary
// itself still lands the conversation under the window. The deep-dive
// layout can write a second summary, and its sizing charges that one too
// (deepDiveFreeable).
const EmergencySummaryAllowance = 2000

// ChooseCompactKeep returns the number of recent messages to preserve
// verbatim so that the summarized middle (everything between the first user
// message and the preserved tail) covers at least needed tokens. It starts
// at the configured keep and lowers it stepwise — the lowering floor is 1
// (the current user prompt is preserved verbatim), a worst-case option
// reached only when the standard split cannot save enough tokens. An
// explicitly configured keep of 0 is honored as-is (no tail). needed <= 0
// returns the configured keep unchanged. Returns -1 when no middle exists
// (too few messages, no user message to anchor the head, or an incomplete
// count cache) — the caller should then not attempt a compaction at all.
// In deep dive the middle is sized as the deep-dive layout frees it
// (deepDiveFreeable).
func (m *Manager) ChooseCompactKeep(messages []llm.Message, counts []int, needed int, pinned map[int]struct{}) int {
	m.mu.RLock()
	keep := m.effectiveLocked().CompactKeepRecentMessages
	m.mu.RUnlock()
	if needed <= 0 {
		return keep
	}
	headIdx, ok := headIndex(messages, m.DeepDive())
	if !ok || len(messages) < headIdx+3 {
		return -1
	}
	if counts == nil || len(counts) < len(messages) {
		return -1
	}
	if keep > len(messages)-2 {
		keep = len(messages) - 2
	}
	// The middle must be sized EXACTLY as compactPinned will split it: the tail
	// start is pulled back over a trailing tool group (adjustCompactTailStart)
	// and over pinned messages (extendTailForPins). Sizing it on the naive
	// len-keep split overestimated the tokens the summary would free, so an
	// "emergency" keep could still overflow after compaction.
	deepDive := m.DeepDive()
	middle := 0
	prevTail := -1
	for keep > 1 {
		tailStart := extendTailForPins(messages, headIdx, adjustCompactTailStart(messages, len(messages)-keep), pinned)
		switch {
		case deepDive:
			// The request and an untouched summary move with the split, so
			// the freeable weight is not a running sum.
			middle = m.deepDiveFreeable(messages, counts, headIdx, tailStart, m.minMiddleTokens)
		case prevTail < 0 || tailStart < prevTail:
			// First step, or the tail moved EARLIER than last time (a pin/tool
			// group): the running sum no longer describes this split.
			middle = middleTokensBetween(messages, counts, headIdx+1, tailStart)
		default:
			// The tail only grew, so just the messages that moved into the
			// middle need adding — this keeps the scan linear instead of
			// re-summing the middle on every step.
			middle += middleTokensBetween(messages, counts, prevTail, tailStart)
		}
		prevTail = tailStart
		if middle >= needed {
			break
		}
		keep--
	}
	return keep
}

// middleTokensBetween sums the summarizable token weight of messages[from:to].
// Image estimates are subtracted because the summarization request strips
// images (the same adjustment compactPinned applies).
func middleTokensBetween(messages []llm.Message, counts []int, from, to int) int {
	total := 0
	for i := from; i < to && i < len(counts); i++ {
		total += counts[i] - imageTokenEstimate(messages[i])
	}
	return total
}

// CompactKeepRecentMessages returns how many recent messages are preserved
// verbatim during compaction.
func (m *Manager) CompactKeepRecentMessages() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effectiveLocked().CompactKeepRecentMessages
}

// AutoCompactEnabled reports whether automatic compaction is enabled
// (compact_threshold > 0). A threshold of 0 disables auto-compaction; manual
// compaction via Compact/CompactHistory is unaffected.
func (m *Manager) AutoCompactEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effectiveLocked().CompactThreshold > 0
}

// SetContextLimit sets the context window size directly, bypassing provider
// resolution. Used when restoring a session snapshot so the limit is available
// synchronously before the async provider refresh completes.
func (m *Manager) SetContextLimit(limit int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setRestoredLocked(limit)
}

// RestoreLimit treats persisted values only as a warm start. An explicit
// setting in this workspace takes precedence over a previous session.
func (m *Manager) RestoreLimit(limit int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetLimitLocked()
	if !m.pinnedLocked() && limit > 0 {
		m.setRestoredLocked(limit)
	}
}

func (m *Manager) setRestoredLocked(limit int) {
	m.limitEpoch++
	m.Settings.ContextLimit = limit
	m.limitSource = "restored"
	m.limitResolved = limit > 0
	m.lastLimitAttempt = time.Time{}
}

const toolResultTruncationMarker = "\n… truncated ("

// HasTruncationMarker reports whether content carries the standard
// tool-result truncation marker ANYWHERE. It is the cheap "looks capped"
// signal: usage stats, and the conservative rule that a later cap must not
// rewrite a body that may already be partial (a false positive leaves an
// oversized body alone, which the spill preview needs — its marker sits
// mid-body, before the retained tail). Callers that must know whether the
// body's data beyond the cut still exists — i.e. whether re-salvaging it is
// worthwhile — use the precise HasTruncatedTail instead.
func HasTruncationMarker(content string) bool {
	return strings.Contains(content, toolResultTruncationMarker)
}

// HasTruncatedTail reports whether content was capped by a truncation
// producer: the standard marker opens the body's LAST line, which is the
// shape every producer writes (truncateToolResult appends it inside the
// budget, and the per-tool cap footers in internal/agent append it last).
// The precise form of HasTruncationMarker for decisions that must not fire
// on a body that merely quotes the marker text (a file being read, a session
// snapshot, a log line): such a body was not truncated, and only this form
// distinguishes it from a genuinely capped one.
func HasTruncatedTail(content string) bool {
	i := strings.LastIndex(content, toolResultTruncationMarker)
	if i < 0 {
		return false
	}
	return !strings.Contains(content[i+len(toolResultTruncationMarker):], "\n")
}

// TruncateToolResult caps tool output stored in canonical history / LLM views.
func (m *Manager) TruncateToolResult(content string) string {
	m.mu.RLock()
	max := m.effectiveLocked().MaxToolResultBytes
	m.mu.RUnlock()
	return truncateToolResult(content, max)
}

// truncateToolResult caps content to max bytes and appends a truncation
// marker. The marker's length is reserved up front so the capped result fits
// within max bytes. An upstream producer's marker does not imply it used
// the same budget, particularly after switching to a smaller model.
func truncateToolResult(content string, max int) string {
	if max <= 0 || len(content) <= max {
		return content
	}
	marker := fmt.Sprintf("\n… truncated (%d bytes total)", len(content))
	return Truncate(content, max, TruncateOptions{Marker: marker, MarkerInBudget: true})
}

// ContextSnapshot summarizes context window usage for display.
type ContextSnapshot struct {
	ContextSource   string
	UsageSource     string
	ContextHint     string
	ReportedLimit   int
	ReserveTokens   int
	Limit           int
	Used            int
	Stored          int
	CompactAt       int
	MessageCount    int
	ToolTruncated   bool
	CompactDisabled bool // auto-compaction disabled (compact_threshold = 0)
	NearCompact     bool
	// WarnNearCompact is true when usage reached the warning point
	// (min(75% of the limit, CompactAt)) and auto-compaction is enabled.
	// Unlike NearCompact it tracks the warning threshold, not the trigger.
	WarnNearCompact bool
	Percent         float64
	// LimitResolved is true when Limit is a real value for this session
	// (provider probe, restore snapshot, or manual pin) and false when it
	// is a provisional budget, not a verified window.
	LimitResolved bool
}

// Snapshot estimates token usage for canonical history and the LLM view.
func (m *Manager) Snapshot(canonical, llmView []llm.Message) ContextSnapshot {
	stored := m.EstimateTokens(canonical)
	return m.snapshot(canonical, llmView, stored)
}

// SnapshotWithCounts is like Snapshot but uses pre-computed token counts for
// the canonical messages, avoiding re-tokenization. The counts slice must
// correspond 1:1 to canonical messages (not including system prompt). This
// is significantly faster for large restored sessions where the token counts
// were persisted alongside the messages.
func (m *Manager) SnapshotWithCounts(canonical, llmView []llm.Message, canonicalCounts []int) ContextSnapshot {
	stored := 0
	for _, c := range canonicalCounts {
		stored += c
	}
	return m.snapshot(canonical, llmView, stored)
}

// snapshot is the shared implementation for Snapshot and SnapshotWithCounts.
// stored is the pre-computed token count for canonical messages.
func (m *Manager) snapshot(canonical, llmView []llm.Message, stored int) ContextSnapshot {
	m.mu.RLock()
	s := m.effectiveLocked()
	limit := s.ContextLimit
	limitResolved := m.limitResolved
	source, reported := m.limitSource, m.reportedLimit
	if m.selfHosted && !limitResolved && m.adaptiveLocked() {
		source = "fallback"
	}
	compactAt := m.compactBudgetLocked()
	m.mu.RUnlock()

	// Estimate tokens for system prompt / enrichment messages (the prefix
	// in llmView that is not part of canonical). This is typically 1 message
	// and very cheap to tokenize compared to the full history.
	sysTokens := 0
	if n := len(llmView) - len(canonical); n > 0 {
		sysTokens = m.EstimateTokens(llmView[:n])
	}
	used := stored + sysTokens

	snap := ContextSnapshot{
		ContextSource:   source,
		ReportedLimit:   reported,
		ContextHint:     contextHint(s, source, reported),
		ReserveTokens:   s.CompactReserveTokens,
		LimitResolved:   limitResolved,
		Limit:           limit,
		Stored:          stored,
		CompactAt:       compactAt,
		MessageCount:    len(canonical),
		ToolTruncated:   hasTruncatedToolResults(canonical),
		CompactDisabled: compactAt <= 0,
	}
	snap.SetUsage(used, "estimate")
	return snap
}

// SetUsage keeps the badge and thresholds tied to the same token count,
// including when a provider baseline supersedes the local estimate.
func (s *ContextSnapshot) SetUsage(used int, source string) {
	s.Used, s.UsageSource = used, source
	s.Percent = 0
	if s.Limit > 0 {
		s.Percent = float64(used) / float64(s.Limit)
	}
	s.NearCompact = s.CompactAt > 0 && used >= s.CompactAt
	s.WarnNearCompact = s.NearCompact || (s.CompactAt > 0 && s.Limit > 0 && used >= int(float64(s.Limit)*WarnThreshold))
}

func hasTruncatedToolResults(messages []llm.Message) bool {
	for _, msg := range messages {
		if msg.Role == "tool" && strings.Contains(msg.Content, toolResultTruncationMarker) {
			return true
		}
	}
	return false
}

func (m *Manager) compactBudgetLocked() int {
	s := m.effectiveLocked()
	if s.CompactThreshold <= 0 {
		return 0 // auto-compaction disabled
	}
	budget := int(float64(s.ContextLimit) * s.CompactThreshold)
	budget -= s.CompactReserveTokens
	if budget < 1000 {
		budget = 1000
	}
	return budget
}

// ShouldCompactWithOverhead reports whether messages exceed the compaction
// threshold (EstimateTokens computes fresh each call — safe to call every
// turn) after adding overhead — the
// wire cost of the system prompt and tool definitions, which messages does
// not include — to the estimate before comparing against the budget. Pass
// zero when the estimate already covers the full request (e.g. a fresh
// provider prompt_tokens baseline, which includes the overhead).
func (m *Manager) ShouldCompactWithOverhead(messages []llm.Message, overhead int) bool {
	m.mu.RLock()
	keep := m.effectiveLocked().CompactKeepRecentMessages
	budget := m.compactBudgetLocked()
	m.mu.RUnlock()
	if budget <= 0 {
		return false // auto-compaction disabled
	}
	if len(messages) <= keep+1 {
		return false
	}
	return m.EstimateTokens(messages)+overhead >= budget
}

// EnsureToolResultsCapped mutates messages so every tool body fits MaxToolResultBytes.
// Safe to call every turn; only rewrites oversized bodies (one-time sticky rewrite).
func (m *Manager) EnsureToolResultsCapped(messages []llm.Message) bool {
	m.mu.RLock()
	max := m.effectiveLocked().MaxToolResultBytes
	m.mu.RUnlock()
	if max <= 0 {
		return false
	}
	changed := false
	for i := range messages {
		if messages[i].Role != "tool" || messages[i].Content == "" {
			continue
		}
		if len(messages[i].Content) <= max {
			continue
		}
		messages[i].Content = truncateToolResult(messages[i].Content, max)
		changed = true
	}
	return changed
}

// NoTailKeep is the CompactOptions.Keep value that means "no preserved tail:
// everything after the head is summarized".
const NoTailKeep = -1

// CompactOptions configures a compaction call. Zero-value fields use defaults:
// Keep=0 (zero) uses the configured CompactKeepRecentMessages; Forced=false
// applies the minMiddleTokens guard; nil Pinned/Counts/ViewPrefix/Tools/
// AllowedTools mean absent.
type CompactOptions struct {
	// Keep is the number of recent messages to preserve verbatim.
	// Zero (the zero value) means "use the configured CompactKeepRecentMessages".
	// NoTailKeep (-1) means no preserved tail. Positive values are literal.
	Keep int

	// Forced bypasses the minMiddleTokens guard: the forced compaction of
	// the pre-flight check and the overflow recovery, which must shrink the
	// history. The emergency tier does not set Forced, so a short middle
	// is left for a smaller keep. When forced and the last message is a
	// tool result, the trailing tool group is preserved verbatim as the tail.
	Forced bool

	// SingleSummary skips the deep-dive layout for this compaction, so the
	// current request is summarized with the rest. Overflow recovery asks
	// for it up front, because the provider already refused a request the
	// estimate may still call under the window. Pre-flight and the
	// emergency tier ask for it when the layout around the request shrank
	// the history but left it over the limit.
	SingleSummary bool

	// Pinned message indices to preserve in the tail.
	Pinned map[int]struct{}

	// Counts carries per-message token counts for a prefix of messages
	// (the agent's cached counts). When it covers the region being compacted,
	// the summarization request is sized from those counts instead of
	// re-tokenizing the middle with the tokenizer.
	Counts []int

	// ViewPrefix carries the system/enrichment messages that precede
	// canonical history on the wire. It is prepended to the summarization
	// request so the conversation prefix stays byte-identical to the last
	// turn and the provider's prompt cache covers the bulk of the request.
	ViewPrefix []llm.Message

	// Tools and AllowedTools carry the tool definitions and allowlist the
	// agent sends on real turns. The summarization request sends the same
	// pair (the provider filters Tools through AllowedTools, exactly like a
	// turn) so the rendered prompt prefix — system + tools + messages —
	// stays byte-identical to the last turn. Without the tools the rendered
	// prompt diverges right after the system message and the provider's
	// prompt cache covers none of the middle. nil = no tools (the
	// summarization request then cannot reuse the turn's cache).
	Tools        []llm.Tool
	AllowedTools map[string]struct{}

	// State is the session-scoped deterministic memory. The manager folds the
	// summarized span into it and renders it into the summary. A nil State
	// gets a fresh, per-call state (direct Manager users): the manifest is
	// then built from this span only. The agent passes one persistent State
	// per session so the manifest is cumulative across compactions.
	State *SessionState
}

// Compact replaces the middle of canonical history with an LLM-generated
// summary. It preserves the first user message and the most recent messages
// (per opts.Keep or the configured default). Pinned indices are preserved in
// the tail and remapped for the compacted history.
//
// In deep dive (Settings.DeepDive), when the current task lies before
// the tail, the middle is split around it instead: a session summary before
// the request, the request verbatim, and a progress summary after it (see
// compactAroundRequest). A summary that was written is returned as it is,
// including when one message became one shorter summary. A result that
// wrote nothing, or refused both regions as not smaller, is returned
// too. The caller shrinks the tail, or, on a forced compaction, decides
// whether the request itself has to be summarized. A caller whose result
// still does not fit asks for the single summary with SingleSummary.
//
// A deterministic session-state manifest is appended to the summary content:
// live/recoverable handles (jobs, subagents, terminals, spill locators),
// failed operations, touched files, and collapsed operation outcomes (see
// state.go). The manifest is model-independent, so the recap cannot drop the
// ids a later turn needs to address results.
//
// The smaller-summary guard (ErrSummaryNotSmaller) refuses a compaction whose
// framed summary is not strictly smaller than the region it replaces. No-op
// paths (too few messages, no user message, empty middle) return the input
// unchanged with a nil error. A caller that requires a change compares
// the result with the input, including a same-count summary whose text
// changed.
func (m *Manager) Compact(ctx context.Context, messages []llm.Message, opts CompactOptions) ([]llm.Message, map[int]struct{}, error) {
	keep := opts.Keep
	switch {
	case keep == 0:
		m.mu.RLock()
		keep = m.effectiveLocked().CompactKeepRecentMessages
		m.mu.RUnlock()
	case keep == NoTailKeep:
		keep = 0
	}
	return m.compactPinned(ctx, messages, keep, opts)
}

// compactPinned is the shared implementation of Compact. opts.Forced
// bypasses the minMiddleTokens guard. The emergency tier does not set
// Forced, so a middle under that minimum returns ErrNotEnoughHistory and
// the caller tries a smaller tail. Deep dive returns a summary that was
// written, including a one-message summary, on every tier. The caller
// measures it and decides whether the request itself has to be summarized.
func (m *Manager) compactPinned(ctx context.Context, messages []llm.Message, keep int, opts CompactOptions) ([]llm.Message, map[int]struct{}, error) {
	viewPrefix, counts, pinned, forced := opts.ViewPrefix, opts.Counts, opts.Pinned, opts.Forced
	if len(messages) <= keep+1 {
		return messages, copyIntSet(pinned), nil
	}

	deepDive := m.DeepDive()
	headIdx, tailStart, ok := compactBounds(messages, keep, forced, pinned, deepDive)
	if !ok {
		// No user message to preserve as the head; compacting would drop
		// messages without anything to anchor the summary.
		return messages, copyIntSet(pinned), nil
	}
	if tailStart <= headIdx+1 {
		return messages, copyIntSet(pinned), nil
	}
	if deepDive && !opts.SingleSummary {
		if reqIdx := deepDiveRequestIndex(messages, headIdx, tailStart); reqIdx >= 0 {
			compact, pins, wrote, err := m.compactAroundRequest(ctx, messages, headIdx, reqIdx, tailStart, opts)
			// A summary that was written is returned as it is, including
			// when one message became one shorter summary and the count
			// did not drop. A result that wrote nothing, or a not-smaller
			// refusal of both regions, is returned too. The caller
			// measures it. Forced compaction is already at no tail, and
			// the preserved tool group can be what does not fit, so the
			// single summary is the caller's decision, not this one's.
			// A summarizer failure is returned as it is.
			var refused deepDiveRefusal
			if err != nil && !errors.As(err, &refused) {
				return nil, nil, err
			}
			if err == nil && wrote {
				return compact, pins, nil
			}
			return compact, pins, err
		}
	}

	oldTailStart := tailStart
	head := []llm.Message{cloneMessage(messages[headIdx])}
	middle := messages[headIdx+1 : tailStart]
	tail := cloneMessages(messages[tailStart:])

	// Cached per-message counts (a prefix of messages) let the middle be
	// sized without re-tokenizing it. knownTokens covers everything from
	// messages[0] up to the tail start — the entire messages-derived portion
	// of the summarization request (pre-head, first user message, middle) —
	// and falls back to -1 (unknown) when the cache does not reach tailStart.
	// Cached counts include per-image estimates, but the request strips
	// images; subtract them so image sessions don't overestimate into the
	// fallback path.
	knownTokens := -1
	if counts != nil && len(counts) >= tailStart {
		knownTokens = 0
		for i := 0; i < tailStart; i++ {
			knownTokens += counts[i] - imageTokenEstimate(messages[i])
		}
	}

	// Refuse to summarize a trivially small middle: asking a model to recap
	// one or two short messages produces an echo of those messages (a
	// conversation reply) rather than a summary — worse than not compacting.
	middleTokens := -1
	if counts != nil && len(counts) >= tailStart {
		middleTokens = 0
		for i := headIdx + 1; i < tailStart; i++ {
			middleTokens += counts[i] - imageTokenEstimate(messages[i])
		}
	}
	if middleTokens < 0 {
		middleTokens = m.EstimateTokens(middle)
		for _, msg := range middle {
			middleTokens -= imageTokenEstimate(msg)
		}
	}
	if !forced && middleTokens < m.minMiddleTokens {
		return nil, nil, fmt.Errorf("%w (%d messages in the middle)", ErrNotEnoughHistory, len(middle))
	}

	// The summarization request carries the wire prefix (viewPrefix), the
	// messages before the middle (pre-head + the preserved first user
	// message), and the middle to summarize; the instruction tells the model
	// to summarize only the middle — head and tail are preserved verbatim by
	// construction below.
	instruction := summaryInstruction
	if deepDive {
		instruction = sessionSummaryInstruction
	}
	summary, err := m.summarizeMiddle(ctx, viewPrefix, messages[:headIdx+1], middle, knownTokens, opts.Tools, opts.AllowedTools, instruction)
	if err != nil {
		return nil, nil, err
	}

	// Deterministic session state appended after the model's recap: the recap
	// can drop the handles returned in tool results (background job ids above
	// all), and a later turn must still be able to address them
	// (background_job status/list, send_message, spill retrieval). The state
	// is folded even when the smaller-summary guard below refuses the
	// compaction: the messages stay in history and the folded set makes the
	// re-fold idempotent.
	state := opts.State
	if state == nil {
		state = NewSessionState()
	}
	state.Fold(middle)
	recap := summary
	if block := m.renderState(state, stateBudget(middleTokens)); block != "" {
		recap += "\n\n" + block
	}

	// Smaller-summary guard: refuse a compaction whose framed summary is not
	// strictly smaller than the region it replaces. The comparison is
	// text-only and fair: middleTokens already excludes per-image estimates
	// and the framed message carries no images. Refusing (1) stops useless
	// compactions and (2) guarantees the emergency fit loop terminates —
	// every accepted iteration strictly shrinks. The guard applies to the
	// flattened-text fallback as well: a depth-capped truncated echo of the
	// middle is exactly what it refuses. The framed content INCLUDES the
	// deterministic state manifest, whose budget (stateBudget) is a quarter
	// of the middle, so it cannot push the replacement past the size of the
	// region it replaces.
	if m.requireSummaryShrink {
		framed := llm.Message{Role: "assistant", Content: SummaryPrefix + recap}
		if framedTokens := m.EstimateTokens([]llm.Message{framed}); framedTokens >= middleTokens {
			return nil, nil, fmt.Errorf("%w (summary %d tokens, middle %d tokens)",
				ErrSummaryNotSmaller, framedTokens, middleTokens)
		}
	}

	compact := make([]llm.Message, 0, headIdx+1+1+len(tail))
	if headIdx > 0 {
		compact = append(compact, cloneMessages(messages[:headIdx])...)
	}
	compact = append(compact, head...)
	compact = append(compact, llm.Message{
		Role:    "assistant",
		Content: SummaryPrefix + recap,
	})
	compact = append(compact, tail...)

	newPinned := remapPinsAfterCompact(pinned, headIdx, oldTailStart, len(compact)-len(tail))
	// The token cache is keyed by content fingerprint (not pointer), so
	// the newly allocated copies of preserved messages still hit the same
	// cache entries. Old entries for summarised-away middle messages are
	// harmless (bounded by session size and valid for their key).
	return compact, newPinned, nil
}

// ForcedPreserveStart is the head and the first message a forced
// compaction with no keep still leaves verbatim. The tail is the trailing
// tool group, and a pin pulls it back over the pinned message. ok is
// false when the history has no head. deepDive selects which message is
// the head, the same split Compact uses.
func ForcedPreserveStart(messages []llm.Message, pinned map[int]struct{}, deepDive bool) (head, tail int, ok bool) {
	return compactBounds(messages, 0, true, pinned, deepDive)
}

// compactBounds is the head and the first summarized index for a keep that
// is already normalized (0 means no tail). It is the same split Compact
// uses, including a forced trailing tool group and pins. ok is false when
// the conversation has no user message to anchor.
func compactBounds(messages []llm.Message, keep int, forced bool, pinned map[int]struct{}, deepDive bool) (headIdx, tailStart int, ok bool) {
	headIdx, ok = headIndex(messages, deepDive)
	if !ok {
		return 0, 0, false
	}
	tailStart = adjustCompactTailStart(messages, len(messages)-keep)
	if forced && keep == 0 && len(messages) > 0 && messages[len(messages)-1].Role == "tool" {
		// Forced compaction mid-tool-loop: the trailing tool group (the
		// last assistant tool-call message and its results) is
		// protocol-required — the model needs the fresh results to
		// continue the in-flight round, so it survives verbatim. Walking
		// back over the trailing tool messages makes the tail start at
		// the calling assistant message; every tool result in the tail
		// then has its calling assistant message in the tail too.
		tailStart = adjustCompactTailStart(messages, len(messages)-1)
	}
	tailStart = extendTailForPins(messages, headIdx, tailStart, pinned)
	return headIdx, tailStart, true
}

// extendTailForPins pulls the tail start earlier so every pinned index is preserved.
func extendTailForPins(messages []llm.Message, headIdx, tailStart int, pinned map[int]struct{}) int {
	if len(pinned) == 0 {
		return tailStart
	}
	for idx := range pinned {
		if idx <= headIdx || idx >= len(messages) {
			continue
		}
		if idx < tailStart {
			tailStart = idx
		}
	}
	return adjustCompactTailStart(messages, tailStart)
}

func remapPinsAfterCompact(pinned map[int]struct{}, headIdx, oldTailStart, newTailStart int) map[int]struct{} {
	if len(pinned) == 0 {
		return nil
	}
	out := make(map[int]struct{}, len(pinned))
	for idx := range pinned {
		if idx < 0 {
			continue
		}
		if idx <= headIdx {
			out[idx] = struct{}{}
			continue
		}
		if idx >= oldTailStart {
			out[newTailStart+(idx-oldTailStart)] = struct{}{}
		}
		// Pins that fell in the summarized middle are dropped (should not happen
		// when extendTailForPins ran first).
	}
	return out
}

func copyIntSet(in map[int]struct{}) map[int]struct{} {
	if len(in) == 0 {
		return nil
	}
	out := make(map[int]struct{}, len(in))
	for k := range in {
		out[k] = struct{}{}
	}
	return out
}

// IsCompactionSummary reports whether content is a compaction summary
// message, session or progress. Summaries are stored as assistant-role
// messages today; the check also covers legacy user-role summaries, which
// must not be treated as real user messages (firstUserIndex, PinManager).
func IsCompactionSummary(content string) bool {
	return strings.HasPrefix(content, SummaryPrefix) || strings.HasPrefix(content, ProgressSummaryPrefix)
}

// Prefixes of the user-role messages gogen writes itself. Every producer
// formats its message with one of these, and IsRequest relies on them to
// never take such a message for the user's request. A new kind of notice
// needs its prefix here and in isMachineMessage, and a producer test that
// IsRequest rejects it.
const (
	// JobNoticePrefix starts a background job's exit notice.
	JobNoticePrefix = "[job] "
	// SubagentNoticePrefix starts a subagent event delivered to its parent
	// (a report, a missing reply, a close or delete by the user); the
	// child's label (its id for the terminal notice) and "]" follow.
	SubagentNoticePrefix = "[subagent "
	// ReadImagePrefix starts the caption of the message that carries an
	// image read_image attached.
	ReadImagePrefix = "[read_image] "
)

// isMachineMessage reports whether a user-role message was written by gogen
// rather than asked for by the user (or a parent's send_message). A batch of
// notices is joined into one message that starts with the first notice's
// prefix.
func isMachineMessage(content string) bool {
	return strings.HasPrefix(content, JobNoticePrefix) ||
		strings.HasPrefix(content, SubagentNoticePrefix) ||
		strings.HasPrefix(content, ReadImagePrefix)
}

// LatestRequestIndex selects Deep Dive's task anchor. A continuation is
// still a user message (including for history and explicit pins), but it
// doesn't displace the request whose constraints we want to keep. If all
// requests are continuations, the first is already protected as the head.
func LatestRequestIndex(messages []llm.Message) int {
	return latestRequestIndex(messages, true)
}

func latestRequestIndex(messages []llm.Message, deepDive bool) int {
	first := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if !IsRequest(messages[i]) {
			continue
		}
		if !deepDive || !IsContinuation(messages[i]) {
			return i
		}
		first = i
	}
	return first
}

// LatestRequestContent identifies the request kept by condensation. Default
// tracks the last user turn, while Deep Dive tracks the underlying task.
func LatestRequestContent(messages []llm.Message, deepDive bool) string {
	i := latestRequestIndex(messages, deepDive)
	if i < 0 {
		return ""
	}
	return messages[i].Content
}

// IsContinuation matches only complete, unambiguous text replies. Never
// infer intent from length or a prefix: "continue, but don't deploy" is a
// new instruction, as is a message carrying an attachment.
func IsContinuation(msg llm.Message) bool {
	if msg.Role != "user" || msg.HasImages() || len(msg.Content) > 64 {
		return false
	}
	text := strings.ToLower(strings.TrimRight(strings.TrimSpace(msg.Content), ".!"))
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, ",", " ")), " ")
	switch text {
	case "yes", "ok", "okay", "sure", "yes please":
		return true
	}
	for _, prefix := range []string{"yes ", "ok ", "okay ", "sure "} {
		if strings.HasPrefix(text, prefix) {
			text = strings.TrimPrefix(text, prefix)
			break
		}
	}
	text = strings.TrimSuffix(strings.TrimPrefix(text, "please "), " please")
	switch text {
	case "continue", "keep going", "go on", "proceed", "go ahead", "do it", "carry on":
		return true
	}
	return false
}

// IsRequest reports whether msg is a real user request: a user-role message
// that is neither a compaction summary nor a machine message. Deep dive
// uses it for the head, the kept request, and context_pin_last. Context
// mode off keeps the earlier rule: the first and latest user-role message
// that is not a compaction summary, including a job notice, a subagent
// notice, and a read_image caption.
func IsRequest(msg llm.Message) bool {
	return msg.Role == "user" && !IsCompactionSummary(msg.Content) && !isMachineMessage(msg.Content)
}

// NoteSummaryIndex returns the compaction summary a note about the step in
// flight belongs on: the latest summary in messages, or -1. In deep dive a
// summary before the latest request is the session summary of earlier
// conversation, which stays unchanged for the rest of the turn, so it is
// not used.
func NoteSummaryIndex(messages []llm.Message, deepDive bool) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if IsCompactionSummary(messages[i].Content) {
			return i
		}
		if deepDive && IsRequest(messages[i]) && !IsContinuation(messages[i]) {
			return -1
		}
	}
	return -1
}

// deepDiveRequestIndex returns the request the deep-dive layout keeps
// verbatim: the latest substantive request after the head, when it lies
// before tailStart. -1 means the normal layout applies, because there is no
// later request, or the latest one is already in the kept tail and
// everything before the tail is earlier conversation.
func deepDiveRequestIndex(messages []llm.Message, headIdx, tailStart int) int {
	reqIdx := LatestRequestIndex(messages)
	if reqIdx <= headIdx || reqIdx >= tailStart {
		return -1
	}
	return reqIdx
}

// IsCondensedMessage reports whether content is a last-resort-condensed
// message (Phase 0e, see CondensedMessagePrefix). A condensed message is
// NOT a compaction summary: it keeps its original role and position, and a
// condensed user message still anchors the head (firstUserIndex).
func IsCondensedMessage(content string) bool {
	return strings.HasPrefix(content, CondensedMessagePrefix)
}

// firstUserIndex returns the index of the first user-role message that is
// not a compaction summary, and whether one exists. ok is false when the
// conversation has no such message — callers must not compact in that
// case. A job notice, a subagent notice, and a read_image caption count.
// This is the head in context mode off.
func firstUserIndex(messages []llm.Message) (int, bool) {
	for i, msg := range messages {
		if msg.Role == "user" && !IsCompactionSummary(msg.Content) {
			return i, true
		}
	}
	return 0, false
}

// firstRequestIndex returns the index of the first real user request.
// Machine messages are not a request, so a notice before the user's
// message stays in the pre-head. This is the head in deep dive.
func firstRequestIndex(messages []llm.Message) (int, bool) {
	for i, msg := range messages {
		if IsRequest(msg) {
			return i, true
		}
	}
	return 0, false
}

// headIndex returns the compaction head for the active mode.
func headIndex(messages []llm.Message, deepDive bool) (int, bool) {
	if deepDive {
		return firstRequestIndex(messages)
	}
	return firstUserIndex(messages)
}

// summarizeMiddle produces a summary of the middle of the conversation.
// viewPrefix is the wire context that precedes canonical history
// (system/enrichment messages) and prefix is messages[:headIdx+1] (pre-head
// plus the preserved first user message); the preferred path sends
// viewPrefix + prefix + middle + instructionText (summaryInstruction, or
// progressSummaryInstruction for a deep-dive progress summary) as one request so the
// provider prompt cache covers the conversation prefix. When the request
// would not fit in the context window, it falls back to the legacy
// flattened-text recursive summarization.
//
// knownTokens, when non-negative, is the cached token count of prefix+middle
// (the messages-derived portion of the request); only the wire prefix and
// the instruction are then tokenized fresh, avoiding a full re-tokenization
// of the middle on every compaction. tools/allowedTools are the turn's tool
// set (see CompactOptions.Tools): they ride on the request so the rendered
// prefix matches the last turn, and their token cost is included in the
// budget check so the request cannot be pushed over the window.
func (m *Manager) summarizeMiddle(ctx context.Context, viewPrefix, prefix, middle []llm.Message, knownTokens int, tools []llm.Tool, allowedTools map[string]struct{}, instructionText string) (string, error) {
	if len(middle) == 0 {
		return "", nil
	}
	m.mu.RLock()
	budget := m.summaryRequestBudgetLocked()
	m.mu.RUnlock()

	// Trailing USER-role instruction: a task directive, not a chat turn.
	// The strong framing in summaryInstruction keeps the model from
	// continuing the conversation. A trailing system message would be
	// non-portable (rejected by Anthropic and by strict Jinja chat
	// templates such as Qwen3's "System message must be at the
	// beginning"), so the instruction rides on the universally legal user
	// role. The conversation prefix stays byte-identical — INCLUDING the
	// tool definitions, which are sent on the request (tools/allowedTools,
	// see CompactOptions.Tools) — so the provider prompt cache covers the
	// bulk of the request.
	instruction := llm.Message{Role: "user", Content: instructionText}
	req := make([]llm.Message, 0, len(viewPrefix)+len(prefix)+len(middle)+1)
	// Summarization requests must not carry user images: the summary model
	// may not support vision, and image bytes are irrelevant to a recap.
	// Strip any previous deterministic state block before the request is
	// built: the model must summarize the conversation, not re-summarize the
	// machine text. stripStateBlocks returns the input slice when nothing
	// changed, so the common path allocates nothing.
	req = append(req, stripImages(stripStateBlocks(viewPrefix))...)
	req = append(req, stripImages(stripStateBlocks(prefix))...)
	req = append(req, stripImages(stripStateBlocks(middle))...)
	req = append(req, instruction)
	// Count the request exactly once and reuse the count for the budget
	// check and both debuglog entries. (The map literal passed to
	// debuglog.Write is evaluated eagerly even when debug logging is off, so
	// a second EstimateTokens call here would duplicate the full
	// tokenization of the conversation prefix on every compaction.)
	reqTokens := knownTokens
	if reqTokens < 0 {
		reqTokens = m.EstimateTokens(req)
	} else {
		// knownTokens covers prefix+middle with image estimates already
		// subtracted (matching the stripped request); only the wire prefix
		// and the one-message instruction need fresh counts.
		reqTokens += m.EstimateTokens(stripImages(viewPrefix))
		reqTokens += m.EstimateTokens([]llm.Message{instruction})
	}
	// The tool definitions ride on the request (prompt-cache prefix) but
	// are not in req: count them in both branches or the budget check
	// under-reports the outgoing size. Counted once and reused by the
	// debuglog entry (its map literal is evaluated eagerly).
	toolTokens := 0
	if len(tools) > 0 {
		toolTokens = EstimateToolTokens(tools)
	}
	reqTokens += toolTokens
	if reqTokens <= budget {
		debuglog.Write("contextmgr/summarize", "continuation-summary request", "", map[string]any{
			"path":           "primary",
			"middleMessages": len(middle),
			"requestTokens":  reqTokens,
			"toolTokens":     toolTokens,
			"budget":         budget,
		})
		summary, err := m.summarizeRequest(ctx, req, allowedTools, tools)
		if err == nil {
			return summary, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		debuglog.Write("contextmgr/summarize", "continuation-summary request failed; using flattened-text fallback", "", map[string]any{
			"path":           "fallback-after-error",
			"error":          err.Error(),
			"middleMessages": len(middle),
		})
		return m.summarizeMessagesDepth(ctx, middle, 0)
	}
	debuglog.Write("contextmgr/summarize", "summary request exceeds window; using flattened-text fallback", "", map[string]any{
		"path":           "fallback",
		"middleMessages": len(middle),
		"requestTokens":  reqTokens,
		"budget":         budget,
	})
	return m.summarizeMessagesDepth(ctx, middle, 0)
}

// stripImages returns a copy of msgs with every user message's images
// removed, leaving all other fields (and the original slice) untouched.
// Only the summarization request is affected: stripping images from the
// request prefix breaks the byte-identical prompt-cache prefix only for
// sessions that attach images; the main conversation requests keep their
// images and their cache behavior.
func stripImages(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		m.Images = nil
		out[i] = m
	}
	return out
}

// summaryRequestBudgetLocked is the token budget for the continuation-summary
// request: the full context window minus the post-compaction reserve. Unlike
// maxSummaryInputTokensLocked (which budgets the flattened middle text for the
// legacy path), this leaves room for the summary output while keeping the
// request under the window. Callers must hold m.mu (R or W).
func (m *Manager) summaryRequestBudgetLocked() int {
	s := m.effectiveLocked()
	return max(1, s.ContextLimit-s.CompactReserveTokens)
}

func (m *Manager) summarizeMessagesDepth(ctx context.Context, messages []llm.Message, depth int) (string, error) {
	if depth >= maxSummarizeDepth {
		m.mu.RLock()
		maxTool := m.effectiveLocked().MaxToolResultBytes
		maxIn := m.maxSummaryInputTokensLocked()
		m.mu.RUnlock()
		text := renderMessagesForSummary(messages, maxTool)
		return truncateForSummary(text, maxIn), nil
	}
	return m.summarizeMessages(ctx, messages, depth)
}

func (m *Manager) summarizeMessages(ctx context.Context, messages []llm.Message, depth int) (string, error) {
	m.mu.RLock()
	maxTool := m.effectiveLocked().MaxToolResultBytes
	maxIn := m.maxSummaryInputTokensLocked()
	m.mu.RUnlock()
	text := renderMessagesForSummary(messages, maxTool)
	if m.EstimateTokens([]llm.Message{{Content: text}}) <= maxIn {
		return m.summarizeText(ctx, text)
	}
	if len(messages) == 1 {
		return m.summarizeText(ctx, truncateForSummary(text, maxIn))
	}

	mid := len(messages) / 2
	left, err := m.summarizeMessagesDepth(ctx, messages[:mid], depth+1)
	if err != nil {
		return "", err
	}
	right, err := m.summarizeMessagesDepth(ctx, messages[mid:], depth+1)
	if err != nil {
		return "", err
	}
	merged := "Earlier segment summary:\n" + left + "\n\nLater segment summary:\n" + right
	if m.EstimateTokens([]llm.Message{{Content: merged}}) <= maxIn {
		return m.summarizeText(ctx, merged)
	}
	return merged, nil
}

// summaryOutputAllowance is the token budget assumed for the summary output
// when sizing the flattened single-call path: the recap is short (a few
// hundred to ~2k tokens), and the allowance keeps input + output under the
// window. Unlike the continuation-summary request, the flattened call
// carries no conversation prefix, so it can safely use the full window
// minus the reserve — the pre-fix limit/2 budget forced middles that fit
// the window into the recursive (multi-call) path instead of one call.
const summaryOutputAllowance = 4000

func (m *Manager) maxSummaryInputTokensLocked() int {
	return max(1, m.summaryRequestBudgetLocked()-summaryAllowance(m.budgetLimitLocked()))
}

// summarizeRequest calls the provider with the full continuation-summary
// request (wire prefix + middle + summaryInstruction) and extracts the
// summary text from the response. allowedTools/tools are the turn's tool
// set: sending them (as the turn does) keeps the rendered prompt prefix
// byte-identical so the provider's prompt cache covers the middle.
func (m *Manager) summarizeRequest(ctx context.Context, request []llm.Message, allowedTools map[string]struct{}, tools []llm.Tool) (string, error) {
	resp, err := m.Provider.GenerateResponse(ctx, request, allowedTools, tools)
	if err != nil {
		return "", fmt.Errorf("context summarization failed: %w", err)
	}
	return extractSummary(resp)
}

// extractSummary picks the summary text out of a summarization response,
// falling back from Content to Refusal to Reasoning (some local models only
// emit reasoning for short completions). It returns an error when all three
// are empty.
func extractSummary(resp llm.Response) (string, error) {
	summary := resp.Content
	if summary == "" {
		summary = resp.Refusal
	}
	if summary == "" {
		summary = resp.Reasoning
	}
	if summary == "" {
		return "", fmt.Errorf("context summarization returned empty summary")
	}
	return summary, nil
}

func renderMessagesForSummary(messages []llm.Message, maxToolBytes int) string {
	toolNames := toolNamesFromMessages(messages)
	var b strings.Builder
	for _, msg := range messages {
		writeMessageForSummary(&b, msg, maxToolBytes, toolNames)
	}
	return b.String()
}

func toolNamesFromMessages(messages []llm.Message) map[string]string {
	names := make(map[string]string)
	for _, msg := range messages {
		if msg.Role != "assistant" {
			continue
		}
		for _, tc := range msg.ToolCalls {
			if tc.ID != "" && tc.Name != "" {
				names[tc.ID] = tc.Name
			}
		}
	}
	return names
}

func adjustCompactTailStart(messages []llm.Message, start int) int {
	if start <= 0 || start >= len(messages) {
		return start
	}
	for start > 0 && messages[start].Role == "tool" {
		start--
	}
	return start
}

// summarizeTextPrompt builds the system-role prompt for the flattened
// segment summarization. It reuses summaryFraming and summaryPreserveList so
// the shared guidance cannot drift from summaryInstruction.
func summarizeTextPrompt(segment string, deepDive bool) string {
	preserve := summaryPreserveList
	if deepDive {
		preserve += "\n" + deepDiveConstraints
	}
	return summaryFraming + ` Do not reply to the segment below, do not continue the conversation, and do not quote it verbatim.

Summarize the conversation segment below. ` + preserve + `

Be concise but keep facts the agent needs to continue without re-reading everything.
Do not invent information. Output only the summary text.

Conversation segment:
` + segment
}

func (m *Manager) summarizeText(ctx context.Context, segment string) (string, error) {
	if strings.TrimSpace(segment) == "" {
		return "", nil
	}

	req := []llm.Message{
		{Role: "system", Content: summarizeTextPrompt(segment, m.DeepDive())},
	}
	if m.EstimateTokens(req) > m.RequestLimit() {
		return "", errors.New("summary prompt exceeds the input budget; reduce the response reserve or increase the context window")
	}
	resp, err := m.Provider.GenerateResponse(ctx, req, nil, nil)
	if err != nil {
		return "", fmt.Errorf("context summarization failed: %w", err)
	}
	return extractSummary(resp)
}

// CondenseMessage summarizes the content of a single message — the
// last-resort condensation (Phase 0e) for a message that cannot fit the
// context window. The message is rendered with its role label and summarized
// via the same summarizer path as compaction (summarizeText). When the
// rendered content does not fit the summary input budget (maxIn), it is
// truncated deterministically (the depth-cap fallback) instead of calling
// the provider — a message that big cannot be sent to the provider anyway,
// so the truncated echo is the best that is possible.
func (m *Manager) CondenseMessage(ctx context.Context, msg llm.Message) (string, error) {
	if m.Provider == nil {
		return "", errors.New("no provider configured for condensation")
	}
	m.mu.RLock()
	maxTool := m.effectiveLocked().MaxToolResultBytes
	maxIn := m.maxSummaryInputTokensLocked()
	m.mu.RUnlock()
	text := renderMessagesForSummary([]llm.Message{msg}, maxTool)
	if m.EstimateTokens([]llm.Message{{Content: text}}) <= maxIn {
		return m.summarizeText(ctx, text)
	}
	return truncateForSummary(text, maxIn), nil
}

// CondensedReplacementTokens reports the message CondenseMessage publishes
// when the rendered body does not fit the summary input budget. truncated
// is false when the body does fit: the published text is a model summary,
// and tokens is 0 so the caller applies its own allowance. truncated is
// true when the body is too large to send: tokens is the framed truncation
// that is published instead of a model summary.
func (m *Manager) CondensedReplacementTokens(msg llm.Message) (tokens int, truncated bool) {
	if m == nil {
		return 0, false
	}
	m.mu.RLock()
	maxTool := m.effectiveLocked().MaxToolResultBytes
	maxIn := m.maxSummaryInputTokensLocked()
	m.mu.RUnlock()
	text := renderMessagesForSummary([]llm.Message{msg}, maxTool)
	if m.EstimateTokens([]llm.Message{{Content: text}}) <= maxIn {
		return 0, false
	}
	framed := llm.Message{
		Role:       msg.Role,
		Content:    CondensedMessagePrefix + truncateForSummary(text, maxIn),
		ToolCallID: msg.ToolCallID,
	}
	return ComputeMessageTokens(framed), true
}

func writeMessageForSummary(b *strings.Builder, msg llm.Message, maxToolBytes int, toolNames map[string]string) {
	// A previous summary's state block is machine text, not conversation: the
	// flattened fallback must not make the model re-summarize it.
	content := StripStateBlock(msg.Content)
	switch msg.Role {
	case "user":
		fmt.Fprintf(b, "USER: %s\n", content)
	case "assistant":
		if content != "" {
			fmt.Fprintf(b, "ASSISTANT: %s\n", content)
		} else if msg.Refusal != "" {
			fmt.Fprintf(b, "ASSISTANT REFUSAL: %s\n", msg.Refusal)
		}
		for _, tc := range msg.ToolCalls {
			fmt.Fprintf(b, "TOOL CALL: %s(%v)\n", tc.Name, tc.Args)
		}
	case "tool":
		if maxToolBytes > 0 && len(content) > maxToolBytes {
			content = Truncate(content, maxToolBytes, TruncateOptions{
				Marker: fmt.Sprintf(" …(%d chars total)", len(msg.Content)),
			})
		}
		label := msg.ToolCallID
		if name := toolNames[msg.ToolCallID]; name != "" {
			label = name + " (" + msg.ToolCallID + ")"
		}
		fmt.Fprintf(b, "TOOL RESULT (%s): %s\n", label, content)
	}
}

// cloneMessage deep-copies the persisted parts of a message so compaction can
// preserve them verbatim. Images (vision input), CreatedAt, and Model are
// value fields that must survive: stripping them from the preserved head/tail
// would silently drop image context after the first compaction and wipe
// assistant model attribution (web UI chips) from preserved bubbles.
func cloneMessage(msg llm.Message) llm.Message {
	out := llm.Message{
		Role:           msg.Role,
		Content:        msg.Content,
		Reasoning:      msg.Reasoning,
		Refusal:        msg.Refusal,
		ToolCallID:     msg.ToolCallID,
		CreatedAt:      msg.CreatedAt,
		Model:          msg.Model,
		ArgsStabilized: msg.ArgsStabilized,
	}
	if len(msg.Images) > 0 {
		out.Images = make([]llm.ImageInput, len(msg.Images))
		copy(out.Images, msg.Images)
	}
	if len(msg.ToolCalls) > 0 {
		out.ToolCalls = make([]llm.ToolCall, len(msg.ToolCalls))
		copy(out.ToolCalls, msg.ToolCalls)
		for i := range out.ToolCalls {
			if msg.ToolCalls[i].Args != nil {
				out.ToolCalls[i].Args = make(map[string]any, len(msg.ToolCalls[i].Args))
				for k, v := range msg.ToolCalls[i].Args {
					out.ToolCalls[i].Args[k] = cloneArgValue(v)
				}
			}
			// ArgsStr is copied verbatim, so ArgsJSONValid stays truthful;
			// carrying it avoids re-stabilizing preserved tool calls next turn.
			out.ToolCalls[i].ArgsJSONValid = msg.ToolCalls[i].ArgsJSONValid
		}
	}
	return out
}

func cloneArgValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneArgValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cloneArgValue(val)
		}
		return out
	default:
		return v
	}
}

func cloneMessages(messages []llm.Message) []llm.Message {
	out := make([]llm.Message, len(messages))
	for i, msg := range messages {
		out[i] = cloneMessage(msg)
	}
	return out
}
