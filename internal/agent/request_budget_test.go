package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gogen/internal/contextmgr"
	"gogen/internal/llm"
)

func TestPreflightConflictingCounts(t *testing.T) {
	a, mgr, _ := newEmergencyTestAgent(t, false)
	a.appendMessage(llm.Message{Role: "user", Content: "task"})
	a.recordTurnUsage(&llm.Usage{PromptTokens: mgr.RequestLimit() - 10})
	a.appendMessage(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call", Name: "read_file"}}})
	a.appendMessage(llm.Message{Role: "tool", ToolCallID: "call", Content: textOfTokens(t, 500)})
	view := a.rebuildView()
	want := mgr.RequestLimit() - 10 + mgr.EstimateTokens(a.Messages[1:])
	if got := a.outgoingViewEstimate(view); got != want {
		t.Fatalf("cold estimate = %d, want provider count plus suffix %d", got, want)
	}
	a.ensureTokenCounts()
	if got := a.outgoingViewEstimate(view); got != want {
		t.Fatalf("warm estimate = %d, want provider count plus suffix %d", got, want)
	}
	a.recordTurnUsage(&llm.Usage{PromptTokens: 1})
	want = mgr.EstimateTokens(view) + contextmgr.EstimateToolTokens(a.llmTools())
	if got := a.outgoingViewEstimate(view); got != want {
		t.Fatalf("small provider count hid the wire payload: got %d, want %d", got, want)
	}
}

func TestPreflightProvisionalToolRoundWithThresholdZero(t *testing.T) {
	p := &countingProvider{} // no metadata
	mgr := contextmgr.NewManager(p, contextmgr.Settings{CompactReserveTokens: 2048})
	a := NewAgent(p, &Executor{WorkingDir: "."}, mgr)
	a.appendMessage(llm.Message{Role: "user", Content: "task"})
	a.appendMessage(llm.Message{Role: "assistant", Content: textOfTokens(t, 3000)})
	a.appendMessage(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call", Name: "read_file"}}})
	a.appendMessage(llm.Message{Role: "tool", ToolCallID: "call", Content: "done"})
	a.recordTurnUsage(&llm.Usage{PromptTokens: mgr.RequestLimit() + 50})
	before := mgr.SettingsSnapshot()
	view, err := a.prepareMessages(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.calls == 0 || a.outgoingViewEstimate(view) >= mgr.RequestLimit() {
		t.Fatalf("forced rescue did not make room for a reply (summaries=%d)", p.calls)
	}
	assertToolProtocol(t, view)
	if mgr.ContextLimit() != 0 || mgr.SettingsSnapshot() != before {
		t.Fatal("provisional preflight changed the configured window or budgets")
	}
}

func TestPreflightRefusesImpossibleBudgetBeforeSending(t *testing.T) {
	for _, settings := range []contextmgr.Settings{
		{ContextLimit: 1000, CompactThreshold: 0.85, CompactKeepRecentMessages: 1},
		{ContextLimit: 20000, CompactReserveTokens: 20000, CompactThreshold: 0.85},
	} {
		p := &overflowProvider{}
		mgr := contextmgr.NewManager(p, settings)
		a := NewAgent(p, &Executor{WorkingDir: "."}, mgr)
		a.appendMessage(llm.Message{Role: "user", Content: "head"})
		a.appendMessage(llm.Message{Role: "assistant", Content: textOfTokens(t, 1000)})
		_, err := a.StreamProcessInput(t.Context(), "next", nil)
		if err == nil || !strings.Contains(err.Error(), "response reserve") || llm.IsContextWindowError(err) {
			t.Fatalf("expected local budget diagnostic, got %v", err)
		}
		if p.streamCalls != 0 || p.summCalls != 0 || len(a.Messages) != 3 {
			t.Fatalf("stream calls=%d summaries=%d messages=%d", p.streamCalls, p.summCalls, len(a.Messages))
		}
	}
}

func TestPreflightBlocksToolRoundAfterFailedRescue(t *testing.T) {
	p := &overflowProvider{failSummary: true}
	a, mgr := newOverflowTestAgent(t, p)
	a.appendMessage(llm.Message{Role: "user", Content: "head"})
	a.appendMessage(llm.Message{Role: "assistant", Content: textOfTokens(t, 3000)})
	a.appendMessage(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call", Name: "read_file"}}})
	a.appendMessage(llm.Message{Role: "tool", ToolCallID: "call", Content: "done"})
	a.recordTurnUsage(&llm.Usage{PromptTokens: mgr.RequestLimit() + 1})
	_, err := a.runTurn(t.Context(), &llm.StreamHandlers{}, false)
	if err == nil || llm.IsContextWindowError(err) || p.streamCalls != 0 || p.summCalls == 0 {
		t.Fatalf("err=%v streams=%d summaries=%d", err, p.streamCalls, p.summCalls)
	}
	assertToolProtocol(t, a.Messages)
}

func TestOverflowRecoveryRequiresReserveAfterShrink(t *testing.T) {
	a, mgr, _ := newPreflightTestAgent(t)
	a.appendMessage(llm.Message{Role: "user", Content: "head"})
	a.appendMessage(llm.Message{Role: "assistant", Content: textOfTokens(t, 2000)})
	a.appendMessage(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call", Name: "read_file", ArgsStr: `{"data":"` + strings.Repeat("x", 12000) + `"}`}}})
	a.appendMessage(llm.Message{Role: "tool", ToolCallID: "call", Content: "done"})
	a.ensureTokenCounts()
	// The trailing tool group alone consumes the response reserve.
	setLimitOverEstimate(t, a, mgr, 2100)
	retry, err := a.handleOverflowError(t.Context(), nil, llm.ErrContextWindowExceeded)
	if retry || !errors.Is(err, llm.ErrContextWindowExceeded) || a.overflowRetries.Load() != 0 {
		t.Fatalf("retry=%v, err=%v, retries=%d", retry, err, a.overflowRetries.Load())
	}
	if !contextmgr.IsCompactionSummary(a.Messages[1].Content) {
		t.Fatal("fixture did not exercise the post-shrink check")
	}
	assertToolProtocol(t, a.Messages)
	if got := a.outgoingViewEstimate(a.rebuildView()); got < mgr.RequestLimit() || got >= mgr.BudgetLimit() {
		t.Fatalf("post-shrink estimate %d outside response reserve", got)
	}
}

type smartStopProbe struct {
	countingProvider
	stopped bool
}

func (p *smartStopProbe) GenerateResponseStream(_ context.Context, _ []llm.Message, _ map[string]struct{}, _ []llm.Tool, h *llm.StreamHandlers) (*llm.StreamResult, error) {
	h.OnThinkingToken(strings.Repeat("x", 4*4500))
	p.stopped = h.StopStream()
	return &llm.StreamResult{Content: "done"}, nil
}

func TestSmartCompactUsesPreparedPrompt(t *testing.T) {
	p := &smartStopProbe{}
	mgr := contextmgr.NewManager(p, contextmgr.Settings{
		ContextLimit:              20000,
		CompactReserveTokens:      4000,
		CompactThreshold:          0.85,
		CompactKeepRecentMessages: 2,
		SmartCompact:              true,
	})
	a := NewAgent(p, &Executor{WorkingDir: "."}, mgr)
	seedConversation(t, a, mgr.RequestLimit()-50)
	if _, err := a.StreamProcessInput(t.Context(), "next", nil); err != nil {
		t.Fatal(err)
	}
	if p.calls == 0 || p.stopped {
		t.Fatalf("summaries=%d, stopped=%v; stream must use the shrunken prompt", p.calls, p.stopped)
	}
}
