package server

import (
	"os"
	"strings"
	"testing"
	"time"

	"gogen/internal/config"
	"gogen/internal/projectfile"
)

// TestToolOutputCapModes pins the shared-executor bound: Auto and Custom
// without a max_tool_result_bytes pin never honor a leftover manual number.
func TestToolOutputCapModes(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.Config
		want int
	}{
		{
			name: "auto ignores configured bytes",
			cfg:  config.Config{ContextManagement: "auto", MaxToolResultBytes: 1024},
			want: config.DefaultMaxToolResultBytes,
		},
		{
			name: "custom without pin uses default",
			cfg: config.Config{
				ContextManagement:  "custom",
				ContextOverrides:   "compact_threshold",
				MaxToolResultBytes: 1024,
			},
			want: config.DefaultMaxToolResultBytes,
		},
		{
			name: "custom pin passes configured bytes",
			cfg: config.Config{
				ContextManagement:  "custom",
				ContextOverrides:   "max_tool_result_bytes",
				MaxToolResultBytes: 4096,
			},
			want: 4096,
		},
		{
			name: "custom pin may be zero (unbounded)",
			cfg: config.Config{
				ContextManagement:  "custom",
				ContextOverrides:   "max_tool_result_bytes",
				MaxToolResultBytes: 0,
			},
			want: 0,
		},
		{
			name: "manual passes configured bytes",
			cfg:  config.Config{ContextManagement: "manual", MaxToolResultBytes: 8192},
			want: 8192,
		},
		{
			name: "legacy empty mode is manual",
			cfg:  config.Config{MaxToolResultBytes: 2048},
			want: 2048,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := toolOutputCap(&tt.cfg); got != tt.want {
				t.Fatalf("toolOutputCap = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestRuntimeContextManagementViaWS drives mode/pin/limit live updates through
// a real WebSocket: SetConfiguredLimit pins only outside Auto, RestoreLimit
// survives unrelated budget edits, Custom pins keep adaptive MaxToolResultBytes
// for unpinned keys, and the overlay persists.
func TestRuntimeContextManagementViaWS(t *testing.T) {
	dir := t.TempDir()
	stub := newBlockingStub()
	s, a, _ := newContinuationServer(t, stub, dir)
	srv := startWSServer(t, s)
	defer srv.Close()

	conn := dialWS(t, srv, "/ws")
	defer conn.Close()
	drainHandshake(t, conn)

	// newContinuationServer seeds a manual pin. Clear it so RestoreLimit can
	// warm-start a provider-restored window.
	a.Context.SetConfiguredLimit(0)
	a.Context.RestoreLimit(64000)
	if snap := a.Context.Snapshot(nil, nil); !snap.LimitResolved || snap.Limit != 64000 || snap.ContextSource != "restored" {
		t.Fatalf("restored snapshot = %+v, want restored 64000", snap)
	}

	// Unrelated budget edit keeps the restored window (not a manual pin).
	if err := conn.WriteJSON(WSMessage{
		Type:             "config",
		ConfigFields:     []string{"compactThreshold"},
		CompactThreshold: 0.7,
	}); err != nil {
		t.Fatalf("send compactThreshold: %v", err)
	}
	readUntil(t, conn, 5*time.Second, func(m WSMessage) bool {
		return len(m.ConfigFields) == 0 && m.CompactThreshold == 0.7
	})
	if snap := a.Context.Snapshot(nil, nil); !snap.LimitResolved || snap.Limit != 64000 || snap.ContextSource != "restored" {
		t.Fatalf("after compactThreshold edit snapshot = %+v, want restored 64000", snap)
	}

	// Explicit limit pin under Manual: SetConfiguredLimit, not RestoreLimit.
	if err := conn.WriteJSON(WSMessage{
		Type:               "config",
		ConfigFields:       []string{"contextManagement", "contextLimit"},
		ContextManagement:  "manual",
		ContextLimitConfig: 20000,
	}); err != nil {
		t.Fatalf("send manual pin: %v", err)
	}
	cfg := readUntil(t, conn, 5*time.Second, func(m WSMessage) bool {
		return len(m.ConfigFields) == 0 && m.ContextManagement == "manual" && m.ContextLimitConfig == 20000
	})
	if cfg.ContextLimit != 20000 || cfg.ContextSource != "manual" || cfg.ProvisionalLimit != 0 {
		t.Fatalf("live manual budget = %d (%s), provisional %d", cfg.ContextLimit, cfg.ContextSource, cfg.ProvisionalLimit)
	}
	snap := a.Context.Snapshot(nil, nil)
	if !snap.LimitResolved || snap.Limit != 20000 || snap.ContextSource != "manual" {
		t.Fatalf("manual pin snapshot = %+v, want manual 20000", snap)
	}
	// A later restore must not override an explicit pin.
	a.Context.RestoreLimit(99999)
	if got := a.Context.Snapshot(nil, nil).Limit; got != 20000 {
		t.Fatalf("RestoreLimit overrode manual pin: %d", got)
	}

	// Auto: configured limit is retained in the overlay but does not pin the
	// live window; adaptive MaxToolResultBytes replaces a leftover manual cap.
	if err := conn.WriteJSON(WSMessage{
		Type:               "config",
		ConfigFields:       []string{"contextManagement", "contextLimit", "maxToolResultBytes"},
		ContextManagement:  "auto",
		ContextLimitConfig: 20000,
		MaxToolResultBytes: 1024,
	}); err != nil {
		t.Fatalf("send auto: %v", err)
	}
	cfg = readUntil(t, conn, 5*time.Second, func(m WSMessage) bool {
		return len(m.ConfigFields) == 0 && m.ContextManagement == "auto"
	})
	if cfg.ContextLimit != 0 || cfg.ProvisionalLimit != a.Context.BudgetLimit() || cfg.ReserveTokens != a.Context.EffectiveSettings().CompactReserveTokens {
		t.Fatalf("live auto budget = %d, provisional %d, reserve %d", cfg.ContextLimit, cfg.ProvisionalLimit, cfg.ReserveTokens)
	}
	if live := s.ws.GetRuntimeConfig(); live.ContextLimit != 20000 || live.MaxToolResultBytes != 1024 {
		t.Fatalf("auto overlay = limit %d bytes %d, want retained 20000/1024", live.ContextLimit, live.MaxToolResultBytes)
	}
	if snap := a.Context.Snapshot(nil, nil); snap.LimitResolved {
		t.Fatalf("auto mode still resolved: %+v", snap)
	}
	eff := a.Context.EffectiveSettings()
	if eff.MaxToolResultBytes == 1024 {
		t.Fatalf("auto EffectiveSettings kept manual bytes %d", eff.MaxToolResultBytes)
	}
	live := s.ws.GetRuntimeConfig()
	if toolOutputCap(&live) != config.DefaultMaxToolResultBytes {
		t.Fatalf("auto toolOutputCap = %d, want default", toolOutputCap(&live))
	}

	// Custom: pin only compact_threshold; max_tool_result_bytes stays adaptive
	// and the shared executor still uses the default (not the leftover 1024).
	if err := conn.WriteJSON(WSMessage{
		Type:               "config",
		ConfigFields:       []string{"contextManagement", "contextOverrides", "compactThreshold", "maxToolResultBytes"},
		ContextManagement:  "custom",
		ContextOverrides:   "compact_threshold",
		CompactThreshold:   0.5,
		MaxToolResultBytes: 1024,
	}); err != nil {
		t.Fatalf("send custom: %v", err)
	}
	readUntil(t, conn, 5*time.Second, func(m WSMessage) bool {
		return len(m.ConfigFields) == 0 && m.ContextManagement == "custom" && m.ContextOverrides == "compact_threshold"
	})
	settings := a.Context.SettingsSnapshot()
	if settings.ContextOverrides != "compact_threshold" || settings.CompactThreshold != 0.5 {
		t.Fatalf("custom settings = %+v, want pinned threshold", settings)
	}
	eff = a.Context.EffectiveSettings()
	if eff.CompactThreshold != 0.5 {
		t.Fatalf("pinned threshold lost: %v", eff.CompactThreshold)
	}
	if eff.MaxToolResultBytes == 1024 {
		t.Fatalf("unpinned MaxToolResultBytes stayed at configured 1024; got adaptive %d", eff.MaxToolResultBytes)
	}
	live = s.ws.GetRuntimeConfig()
	if toolOutputCap(&live) != config.DefaultMaxToolResultBytes {
		t.Fatalf("custom unpinned toolOutputCap = %d, want default", toolOutputCap(&live))
	}

	// Pinning max_tool_result_bytes must honor the configured value (incl. on the executor).
	if err := conn.WriteJSON(WSMessage{
		Type:               "config",
		ConfigFields:       []string{"contextOverrides", "maxToolResultBytes"},
		ContextOverrides:   "compact_threshold,max_tool_result_bytes",
		MaxToolResultBytes: 4096,
	}); err != nil {
		t.Fatalf("send pin bytes: %v", err)
	}
	readUntil(t, conn, 5*time.Second, func(m WSMessage) bool {
		return len(m.ConfigFields) == 0 && strings.Contains(m.ContextOverrides, "max_tool_result_bytes")
	})
	eff = a.Context.EffectiveSettings()
	if eff.MaxToolResultBytes != 4096 || eff.CompactThreshold != 0.5 {
		t.Fatalf("pinned bytes/threshold = %d/%v, want 4096/0.5", eff.MaxToolResultBytes, eff.CompactThreshold)
	}
	live = s.ws.GetRuntimeConfig()
	if toolOutputCap(&live) != 4096 {
		t.Fatalf("pinned toolOutputCap = %d, want 4096", toolOutputCap(&live))
	}

	data, err := os.ReadFile(projectfile.DefaultSavePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`context_management: custom`,
		`context_overrides: compact_threshold,max_tool_result_bytes`,
		`max_tool_result_bytes: 4096`,
		`compact_threshold: 0.5`,
	} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("expected %q in persisted config:\n%s", want, data)
		}
	}
}

// TestRuntimeContextOverridesNormalizeViaWS accepts a messy pin list and
// rejects unknown keys without mutating the overlay.
func TestRuntimeContextOverridesNormalizeViaWS(t *testing.T) {
	dir := t.TempDir()
	s, _, _ := newContinuationServer(t, newBlockingStub(), dir)
	srv := startWSServer(t, s)
	defer srv.Close()

	conn := dialWS(t, srv, "/ws")
	defer conn.Close()
	drainHandshake(t, conn)

	if err := conn.WriteJSON(WSMessage{
		Type:             "config",
		ConfigFields:     []string{"contextOverrides"},
		ContextOverrides: " SMART_COMPACT, compact_threshold,smart_compact ",
	}); err != nil {
		t.Fatalf("send overrides: %v", err)
	}
	cfg := readUntil(t, conn, 5*time.Second, func(m WSMessage) bool {
		return len(m.ConfigFields) == 0 && m.ContextOverrides == "compact_threshold,smart_compact"
	})
	if cfg.ContextOverrides != "compact_threshold,smart_compact" {
		t.Fatalf("normalized push = %q", cfg.ContextOverrides)
	}
	if got := s.ws.GetRuntimeConfig().ContextOverrides; got != "compact_threshold,smart_compact" {
		t.Fatalf("overlay overrides = %q", got)
	}

	before := s.ws.GetRuntimeConfig().ContextOverrides
	if err := conn.WriteJSON(WSMessage{
		Type:             "config",
		ConfigFields:     []string{"contextOverrides"},
		ContextOverrides: "context_limit",
	}); err != nil {
		t.Fatalf("send bad overrides: %v", err)
	}
	resp := readUntil(t, conn, 5*time.Second, func(m WSMessage) bool { return m.Type == "notice" })
	if resp.Kind != "settings" || resp.Success {
		t.Fatalf("bad overrides notice = %+v", resp)
	}
	if got := s.ws.GetRuntimeConfig().ContextOverrides; got != before {
		t.Fatalf("rejected overrides mutated overlay: %q -> %q", before, got)
	}
}
