package server

import (
	"encoding/json"
	"strings"
	"testing"

	"gogen/internal/agent"
	"gogen/internal/contextmgr"
)

// TestApplyContextStatsWireFormat pins the context-stats wire contract the
// web badge relies on: usedTokens is ALWAYS emitted (0 for a fresh session)
// so clients can distinguish "0 used" from "no context data at all", while
// contextLimit stays omitempty (0 = unknown window size). An unresolved
// budget is exposed as provisionalLimit instead of masquerading as the
// serving window.
func TestApplyContextStatsWireFormat(t *testing.T) {
	tests := []struct {
		name      string
		snap      contextmgr.ContextSnapshot
		wantLimit int
		wantProv  int
		wantUsed  int
		wantJSON  []string // substrings that must appear in the marshaled message
		notInJSON []string // substrings that must not appear
	}{
		{
			name: "fresh session: limit known, used zero",
			snap: contextmgr.ContextSnapshot{
				Limit: 200000, LimitResolved: true, MessageCount: 0,
				ContextSource: "manual", ReserveTokens: 1000,
			},
			wantLimit: 200000,
			wantUsed:  0,
			wantJSON:  []string{`"contextLimit":200000`, `"usedTokens":0`, `"contextSource":"manual"`, `"reserveTokens":1000`},
			notInJSON: []string{`"provisionalLimit"`},
		},
		{
			name: "mid-session: both set",
			snap: contextmgr.ContextSnapshot{
				Limit: 200000, LimitResolved: true, Used: 1234, MessageCount: 3, Percent: 0.006,
				ContextSource: "provider", UsageSource: "api", ReportedLimit: 200000, ReserveTokens: 2048,
			},
			wantLimit: 200000,
			wantUsed:  1234,
			wantJSON: []string{
				`"contextLimit":200000`, `"usedTokens":1234`, `"usedPercent":0.006`,
				`"contextSource":"provider"`, `"usageSource":"api"`, `"reportedLimit":200000`,
			},
			notInJSON: []string{`"provisionalLimit"`},
		},
		{
			name:      "no context manager: limit unknown, used zero",
			snap:      contextmgr.ContextSnapshot{MessageCount: 0},
			wantLimit: 0,
			wantUsed:  0,
			wantJSON:  []string{`"usedTokens":0`, `"reserveTokens":0`},
			notInJSON: []string{`"contextLimit"`, `"provisionalLimit"`},
		},
		{
			name: "unresolved limit: provisional only",
			snap: contextmgr.ContextSnapshot{
				Limit: 16384, MessageCount: 0,
				ContextSource: "fallback", ContextHint: "Window unknown. Using a provisional budget until the provider reports a limit.",
				ReserveTokens: 2048,
			},
			wantLimit: 0,
			wantProv:  16384,
			wantUsed:  0,
			wantJSON: []string{
				`"usedTokens":0`, `"provisionalLimit":16384`,
				`"contextSource":"fallback"`, `"contextHint":"Window unknown`,
			},
			notInJSON: []string{`"contextLimit"`, `"usedPercent"`},
		},
		{
			name: "manual override reports provider window separately",
			snap: contextmgr.ContextSnapshot{
				Limit: 131072, LimitResolved: true, Used: 10, Percent: 0.000076,
				ContextSource: "manual", ReportedLimit: 65536, ReserveTokens: 0,
				ContextHint: "The configured window exceeds the reported 65536 tokens. The configured limit takes precedence.",
			},
			wantLimit: 131072,
			wantUsed:  10,
			wantJSON: []string{
				`"contextLimit":131072`, `"reportedLimit":65536`, `"reserveTokens":0`,
				`"contextHint":"The configured window exceeds`,
			},
			notInJSON: []string{`"provisionalLimit"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var msg WSMessage
			applyContextStats(&msg, agent.TurnContext{Snapshot: tt.snap}, nil)
			if msg.ContextLimit != tt.wantLimit {
				t.Fatalf("ContextLimit = %d, want %d", msg.ContextLimit, tt.wantLimit)
			}
			if msg.ProvisionalLimit != tt.wantProv {
				t.Fatalf("ProvisionalLimit = %d, want %d", msg.ProvisionalLimit, tt.wantProv)
			}
			if msg.UsedTokens != tt.wantUsed {
				t.Fatalf("UsedTokens = %d, want %d", msg.UsedTokens, tt.wantUsed)
			}
			if msg.ContextSource != tt.snap.ContextSource {
				t.Fatalf("ContextSource = %q, want %q", msg.ContextSource, tt.snap.ContextSource)
			}
			if msg.ContextHint != tt.snap.ContextHint {
				t.Fatalf("ContextHint = %q, want %q", msg.ContextHint, tt.snap.ContextHint)
			}
			if msg.ReportedLimit != tt.snap.ReportedLimit {
				t.Fatalf("ReportedLimit = %d, want %d", msg.ReportedLimit, tt.snap.ReportedLimit)
			}
			if msg.UsageSource != tt.snap.UsageSource {
				t.Fatalf("UsageSource = %q, want %q", msg.UsageSource, tt.snap.UsageSource)
			}
			if msg.ReserveTokens != tt.snap.ReserveTokens {
				t.Fatalf("ReserveTokens = %d, want %d", msg.ReserveTokens, tt.snap.ReserveTokens)
			}
			if tt.wantLimit > 0 && msg.UsedPercent != tt.snap.Percent {
				t.Fatalf("UsedPercent = %v, want %v", msg.UsedPercent, tt.snap.Percent)
			}
			if tt.wantProv > 0 && msg.UsedPercent != 0 {
				t.Fatalf("provisional UsedPercent = %v, want 0", msg.UsedPercent)
			}
			b, err := json.Marshal(msg)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			for _, sub := range tt.wantJSON {
				if !strings.Contains(string(b), sub) {
					t.Errorf("marshaled message missing %s: %s", sub, b)
				}
			}
			for _, sub := range tt.notInJSON {
				if strings.Contains(string(b), sub) {
					t.Errorf("marshaled message should not contain %s: %s", sub, b)
				}
			}
		})
	}
}
