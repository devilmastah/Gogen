package config

import "testing"

func TestNormalizeContextOverrides(t *testing.T) {
	const all = "compact_threshold,compact_keep_recent_messages,max_tool_result_bytes,compact_reserve_tokens,smart_compact"
	for raw, want := range map[string]string{
		"":  "",
		" ": "",
		all: all,
		" SMART_COMPACT, compact_threshold,smart_compact ":                           "compact_threshold,smart_compact",
		"compact_reserve_tokens, max_tool_result_bytes,compact_keep_recent_messages": "compact_keep_recent_messages,max_tool_result_bytes,compact_reserve_tokens",
	} {
		if got, err := NormalizeContextOverrides(raw); err != nil || got != want {
			t.Errorf("NormalizeContextOverrides(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"context_limit", "context_mode", "compact_threshold,typo", "smart_compact,,compact_threshold"} {
		if got, err := NormalizeContextOverrides(raw); err == nil || got != "" {
			t.Errorf("accepted invalid overrides %q as %q", raw, got)
		}
	}
}

func TestToolOutputCap(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want int
	}{
		{"auto ignores configured", Config{ContextManagement: ContextManagementAuto, MaxToolResultBytes: 1024}, DefaultMaxToolResultBytes},
		{"custom unpinned ignores configured", Config{ContextManagement: ContextManagementCustom, MaxToolResultBytes: 1024}, DefaultMaxToolResultBytes},
		{"custom pin keeps configured", Config{ContextManagement: ContextManagementCustom, ContextOverrides: "max_tool_result_bytes", MaxToolResultBytes: 4096}, 4096},
		{"manual keeps configured", Config{ContextManagement: ContextManagementManual, MaxToolResultBytes: 8192}, 8192},
		{"manual unbounded", Config{ContextManagement: ContextManagementManual, MaxToolResultBytes: 0}, 0},
		{"empty mode is legacy manual", Config{MaxToolResultBytes: 2048}, 2048},
	}
	for _, tt := range cases {
		if got := tt.cfg.ToolOutputCap(); got != tt.want {
			t.Fatalf("%s: ToolOutputCap = %d, want %d", tt.name, got, tt.want)
		}
	}
}
