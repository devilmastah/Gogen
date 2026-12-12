package agent

import (
	"context"
	"strings"
	"testing"

	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/llm"
	"gogen/internal/llm/llmtest"
)

func TestSummaryStyleDoesNotChangeSystemPrompt(t *testing.T) {
	ConfigureSystemPrompt("")
	t.Cleanup(func() { ConfigureSystemPrompt("") })

	tests := []struct {
		name      string
		deepDive  bool
		threshold float64
	}{
		{"default mode", false, 0.85},
		{"deep dive with auto-compaction", true, 0.85},
		{"deep dive with auto-compaction off", true, 0},
		{"default mode with auto-compaction off", false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &Agent{Context: contextmgr.NewManager(nil, contextmgr.Settings{
				ContextLimit: 100000, CompactThreshold: tt.threshold, DeepDive: tt.deepDive,
			})}
			a.WorkingDir = t.TempDir()
			a.Messages = []llm.Message{{Role: "user", Content: "hi"}}
			got := a.systemPromptPrefix()[0].Content
			for _, advice := range []string{"When context is", "context_pin_last", "History is compacted", "Do not stop or shorten"} {
				if strings.Contains(got, advice) {
					t.Fatalf("prompt contains context advice %q", advice)
				}
			}
			a.SetDeepDive(!tt.deepDive)
			if a.systemPromptPrefix()[0].Content != got {
				t.Fatal("switching summary style changed the system prompt")
			}
		})
	}
}

// Check the session factory, wire prompt, summary prefix and token accounting together.
func TestSessionAgentContextMode(t *testing.T) {
	ConfigureSystemPrompt("")
	t.Cleanup(func() { ConfigureSystemPrompt("") })
	tests := []struct {
		name string
		mode string
		want bool
	}{
		{"deep dive", config.ContextModeDeepDive, true},
		{"default", config.DefaultContextMode, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.ContextLimit = 128000
			cfg.ContextMode = tt.mode
			exec := NewExecutor(t.TempDir())
			a := NewSessionAgent(SessionAgentOptions{
				Provider:   llmtest.NewMockProvider(),
				Executor:   exec,
				Config:     &cfg,
				WorkingDir: exec.GetWorkingDir(),
			}, nil, "context-mode-"+tt.mode)
			if got := a.Context.DeepDive(); got != tt.want {
				t.Fatalf("DeepDive = %v, want %v", got, tt.want)
			}
			a.Messages = []llm.Message{{Role: "user", Content: "hi"}}
			view := a.rebuildView()
			prefix := a.systemPromptPrefix()
			if len(view) == 0 || len(prefix) != 1 || view[0].Content != prefix[0].Content {
				t.Fatal("the view's system message and the summarization prefix differ")
			}
			if !strings.HasPrefix(view[0].Content, SystemPrompt(a.WorkingDir)) {
				t.Fatal("wire view does not start with the standard prompt")
			}
			wire, err := a.prepareMessages(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(wire) == 0 || wire[0].Content != prefix[0].Content {
				t.Fatal("the request sent to the model has a different system message")
			}
			want := a.Context.EstimateTokens(wire) + contextmgr.EstimateToolTokens(a.llmTools())
			if got := a.ContextStats(context.Background()).Snapshot.Used; got != want {
				t.Fatalf("ContextStats counts %d tokens, the sent view is %d", got, want)
			}
		})
	}
}

// TestAnnotateCompactionSummaryDeepDive pins where the smart-compact pause
// note goes: never onto the session summary before the current request in
// deep dive, which stays unchanged for the rest of the turn.
func TestAnnotateCompactionSummaryDeepDive(t *testing.T) {
	session := llm.Message{Role: "assistant", Content: contextmgr.SummaryPrefix + "earlier"}
	progress := llm.Message{Role: "assistant", Content: contextmgr.ProgressSummaryPrefix + "so far"}
	req := llm.Message{Role: "user", Content: "the request"}
	tests := []struct {
		name     string
		deepDive bool
		msgs     []llm.Message
		wantAt   int
	}{
		{"default notes the summary", false, []llm.Message{{Role: "user", Content: "first"}, session, req}, 1},
		{"deep dive leaves the session summary", true, []llm.Message{{Role: "user", Content: "first"}, session, req}, -1},
		{"deep dive notes the progress summary", true, []llm.Message{{Role: "user", Content: "first"}, session, req, progress}, 3},
		{"continuation keeps progress", true, []llm.Message{req, progress, {Role: "user", Content: "yes, continue"}}, 1},
		{"continuation leaves earlier session alone", true, []llm.Message{session, req, {Role: "user", Content: "continue"}}, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &Agent{Context: contextmgr.NewManager(nil, contextmgr.Settings{ContextLimit: 100000, CompactThreshold: 0.85, DeepDive: tt.deepDive})}
			a.Messages = append([]llm.Message(nil), tt.msgs...)
			ok := a.annotateCompactionSummary("[Paused before execution]")
			if ok != (tt.wantAt >= 0) {
				t.Fatalf("annotated = %v, want %v", ok, tt.wantAt >= 0)
			}
			for i, msg := range a.Messages {
				if got := strings.Contains(msg.Content, "[Paused before execution]"); got != (i == tt.wantAt) {
					t.Fatalf("message %d carries the note = %v", i, got)
				}
			}
		})
	}
}

func TestSetDeepDive(t *testing.T) {
	a := &Agent{Context: contextmgr.NewManager(nil, contextmgr.Settings{ContextLimit: 100000, CompactThreshold: 0.85, SmartCompact: true})}
	a.SetDeepDive(true)
	if !a.Context.DeepDive() {
		t.Fatal("SetDeepDive(true) did not reach the manager")
	}
	if !a.Context.SmartCompact() || a.Context.Settings.ContextLimit != 100000 {
		t.Fatal("SetDeepDive changed other settings")
	}
	a.SetDeepDive(false)
	if a.Context.DeepDive() {
		t.Fatal("SetDeepDive(false) left deep dive on")
	}
	(&Agent{}).SetDeepDive(true)
}

func TestDeepDiveCustomTemplate(t *testing.T) {
	ConfigureSystemPrompt("Custom agent in {working_dir}")
	t.Cleanup(func() { ConfigureSystemPrompt("") })
	a := &Agent{Context: contextmgr.NewManager(nil, contextmgr.Settings{ContextLimit: 100000, CompactThreshold: 0.85, DeepDive: true})}
	a.WorkingDir = t.TempDir()
	a.Messages = []llm.Message{{Role: "user", Content: "hi"}}
	if got := a.systemPromptPrefix()[0].Content; !strings.HasPrefix(got, "Custom agent in "+a.WorkingDir) || strings.Contains(got, "History is compacted") {
		t.Fatalf("custom prompt = %q", got)
	}
}

func TestDeepDiveContinuationKeepsCondensationGuard(t *testing.T) {
	a := &Agent{Context: contextmgr.NewManager(nil, contextmgr.Settings{DeepDive: true})}
	req := llm.Message{Role: "user", Content: "Refactor without changing the schema"}
	a.Messages = []llm.Message{{Role: "user", Content: "first"}, {Role: "assistant", Content: contextmgr.SummaryPrefix + "prior"}, req}
	a.noteCondensationPublished()
	a.appendMessage(llm.Message{Role: "user", Content: "yes, continue"})
	if !a.requestKeptByCondensation() || !layoutKeptRequest(a.Messages) {
		t.Fatal("continuation lost the protected task")
	}
	a.appendMessage(req)
	if a.requestKeptByCondensation() {
		t.Fatal("repeating the substantive request must reset the guard")
	}
	a.SetDeepDive(false)
	a.noteCondensationPublished()
	a.appendMessage(llm.Message{Role: "user", Content: "yes, continue"})
	if a.requestKeptByCondensation() {
		t.Fatal("Default must still reset the guard on every user request")
	}
	a.noteCondensationPublished()
	if got := a.compactionGuards.condensationKeptRequest; got != "yes, continue" {
		t.Fatalf("Default remembered %q instead of the last user turn", got)
	}
}
