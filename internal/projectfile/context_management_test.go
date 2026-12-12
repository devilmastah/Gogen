package projectfile

import (
	"strings"
	"testing"

	"gogen/internal/config"
)

func clearContextEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"CONTEXT_MANAGEMENT", "CONTEXT_OVERRIDES", "CONTEXT_LIMIT", "COMPACT_THRESHOLD",
		"COMPACT_KEEP_RECENT_MESSAGES", "KEEP_RECENT_MESSAGES", "MAX_TOOL_RESULT_BYTES",
		"COMPACT_RESERVE_TOKENS", "SMART_COMPACT",
	} {
		unsetEnvFor(t, setting{env: "GOGEN_" + key})
	}
}

func loadContextConfig(t *testing.T, body string) *config.Config {
	t.Helper()
	pf, err := ParseConfigFile("gogen.conf", body)
	if err != nil {
		t.Fatal(err)
	}
	return Merge(pf, FlagOverrides{})
}

func roundTripContext(t *testing.T, cfg *config.Config) *config.Config {
	t.Helper()
	body, err := buildConfigYAML(cfg, WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !yamlHasKey(body, "context_management") || !yamlHasKey(body, "context_overrides") {
		t.Fatal("missing context mode or explicit overrides marker")
	}
	got := loadContextConfig(t, body)
	if got.ContextManagement != cfg.ContextManagement || got.ContextOverrides != cfg.ContextOverrides ||
		got.ContextLimit != cfg.ContextLimit || got.CompactThreshold != cfg.CompactThreshold ||
		got.CompactKeepRecentMessages != cfg.CompactKeepRecentMessages || got.MaxToolResultBytes != cfg.MaxToolResultBytes ||
		got.CompactReserveTokens != cfg.CompactReserveTokens || got.SmartCompact != cfg.SmartCompact {
		t.Fatalf("raw context settings changed after saving mode %q, pins %q (reloaded mode %q, pins %q)",
			cfg.ContextManagement, cfg.ContextOverrides, got.ContextManagement, got.ContextOverrides)
	}
	return got
}

func TestContextManagementCompatibility(t *testing.T) {
	clearContextEnv(t)
	for _, pf := range []*ProjectFile{nil, {Guidelines: "instructions only"}} {
		cfg := Merge(pf, FlagOverrides{})
		if cfg.ContextManagement != "auto" || cfg.ContextLimit != 0 || cfg.ContextOverrides != "" {
			t.Fatal("new configurations should start in Auto with detection and no pins")
		}
		roundTripContext(t, cfg)
	}
	for _, body := range []string{"openai_model: local", "context_limit: 0", "context_limit: 131072"} {
		cfg := loadContextConfig(t, body)
		if cfg.ContextManagement != "manual" || cfg.ContextOverrides != "" ||
			(cfg.ContextLimit == 131072) != strings.Contains(body, "131072") {
			t.Fatalf("%q: mode %q, limit %d, pins %q", body, cfg.ContextManagement, cfg.ContextLimit, cfg.ContextOverrides)
		}
		roundTripContext(t, cfg)
	}
}

func TestContextManagementExplicitZeros(t *testing.T) {
	clearContextEnv(t)
	const zeros = `context_limit: 0
compact_threshold: 0
compact_keep_recent_messages: 0
max_tool_result_bytes: 0
compact_reserve_tokens: 0
smart_compact: off
`
	for _, tc := range []struct{ prefix, mode, pins string }{
		{"", "manual", ""},
		{"context_management: custom\n", "custom", "compact_threshold,compact_keep_recent_messages,max_tool_result_bytes,compact_reserve_tokens,smart_compact"},
		{"context_management: custom\ncontext_overrides: \"\"\n", "custom", ""},
		{"context_management: custom\ncontext_overrides: SMART_COMPACT, compact_threshold\n", "custom", "compact_threshold,smart_compact"},
		{"context_management: auto\n", "auto", ""},
	} {
		cfg := loadContextConfig(t, tc.prefix+zeros)
		if cfg.ContextManagement != tc.mode || cfg.ContextOverrides != tc.pins || cfg.ContextLimit != 0 ||
			cfg.CompactThreshold != 0 || cfg.CompactKeepRecentMessages != 0 || cfg.MaxToolResultBytes != 0 ||
			cfg.CompactReserveTokens != 0 || cfg.SmartCompact != "off" {
			t.Fatalf("%q: mode %q, pins %q or zero values not preserved", tc.prefix, cfg.ContextManagement, cfg.ContextOverrides)
		}
		roundTripContext(t, cfg)
	}
}

func TestContextManagementSwitchModes(t *testing.T) {
	clearContextEnv(t)
	cfg := loadContextConfig(t, "context_management: Custom\ncontext_limit: 131072\ncompact_threshold: 0.85\n")
	if cfg.ContextManagement != "custom" || cfg.ContextLimit != 131072 || cfg.ContextOverrides != "compact_threshold" {
		t.Fatalf("pin equal to current default was lost or limit was included: %q", cfg.ContextOverrides)
	}
	for _, mode := range []string{"custom", "manual", "auto", "custom"} {
		cfg.ContextManagement = mode
		cfg = roundTripContext(t, cfg)
	}
	cfg.ContextOverrides = ""
	cfg = roundTripContext(t, cfg)
	cfg.ContextLimit = 0
	roundTripContext(t, cfg)
}

func TestContextManagementEnv(t *testing.T) {
	clearContextEnv(t)
	t.Setenv("GOGEN_COMPACT_THRESHOLD", "0")
	cfg := Merge(nil, FlagOverrides{})
	if cfg.ContextManagement != "manual" || cfg.CompactThreshold != 0 {
		t.Fatal("env-only legacy threshold must still disable compaction")
	}
	t.Setenv("GOGEN_CONTEXT_MANAGEMENT", " CUSTOM ")
	t.Setenv("GOGEN_CONTEXT_LIMIT", "65536")
	t.Setenv("GOGEN_KEEP_RECENT_MESSAGES", "0")
	const file = "context_management: manual\ncontext_limit: 4096\ncompact_threshold: 0.5\nsmart_compact: on\n"
	cfg = loadContextConfig(t, file)
	if cfg.ContextManagement != "custom" || cfg.ContextLimit != 65536 || cfg.CompactThreshold != 0 ||
		cfg.CompactKeepRecentMessages != 0 || cfg.ContextOverrides != "compact_threshold,compact_keep_recent_messages,smart_compact" {
		t.Fatalf("env/file inference: mode %q, limit %d, pins %q", cfg.ContextManagement, cfg.ContextLimit, cfg.ContextOverrides)
	}
	t.Setenv("GOGEN_CONTEXT_OVERRIDES", " SMART_COMPACT, compact_threshold ")
	cfg = loadContextConfig(t, file+"context_overrides: compact_reserve_tokens\n")
	if cfg.ContextOverrides != "compact_threshold,smart_compact" {
		t.Fatalf("env override list = %q", cfg.ContextOverrides)
	}
	t.Setenv("GOGEN_CONTEXT_OVERRIDES", "")
	if got := loadContextConfig(t, file+"context_overrides: compact_threshold\n").ContextOverrides; got != "" {
		t.Fatalf("empty env marker should clear pins, got %q", got)
	}
	clearContextEnv(t)
	roundTripContext(t, cfg)
}

func TestInvalidContextSettings(t *testing.T) {
	for _, body := range []string{"context_management: typo", "context_overrides: context_limit"} {
		if _, err := ParseConfigFile("gogen.conf", body); err == nil {
			t.Errorf("accepted invalid config: %s", body)
		}
	}
	cfg := config.Defaults()
	cfg.ContextOverrides = "context_limit"
	if _, err := buildConfigYAML(&cfg, WriteOptions{}); err == nil {
		t.Fatal("writer accepted a context_limit pin in the CSV")
	}
	t.Setenv("GOGEN_CONTEXT_MANAGEMENT", "typo")
	t.Setenv("GOGEN_CONTEXT_OVERRIDES", "typo")
	got := loadContextConfig(t, "context_management: custom\ncontext_overrides: compact_threshold\n")
	if got.ContextManagement != "custom" || got.ContextOverrides != "compact_threshold" {
		t.Fatal("invalid env should not erase valid file settings")
	}
}
