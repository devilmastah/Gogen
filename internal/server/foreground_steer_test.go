package server

// Tests for the foreground (blocking) subagent runner when a queued USER
// message takes the run over. A foreground child is unregistered as soon as
// its run returns, and its runtime is a normal session the user can open as a
// pane — so the user can type into it and press Send now, exactly like a
// background child. The run must finish those queued turns before it is
// reported/unregistered: the steering yield is not a completion and not an
// error.

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gogen/internal/agent"
	"gogen/internal/llm"
	llmtest "gogen/internal/llm/llmtest"
	"gogen/internal/steerq"
)

// foregroundProvider streams an answer keyed on the last user message, with a
// first round that blocks until release (or cancellation). firstReply builds
// the blocking round's result — a tool call when the caller needs a second
// round to exist (the only place a yield can stop the turn).
func foregroundProvider(firstReply func() *llm.StreamResult, steered *atomic.Bool) (llm.LLMProvider, chan struct{}, chan struct{}) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	p := llmtest.NewMockProvider()
	p.OnStream = func(ctx context.Context, msgs []llm.Message, _ *llm.StreamHandlers) (*llm.StreamResult, error) {
		last := ""
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" {
				last = msgs[i].Content
				break
			}
		}
		switch {
		case strings.Contains(last, "change of plan"):
			return &llm.StreamResult{Content: "redirected as asked"}, nil
		case steered != nil && steered.Load():
			// A round the yield must prevent: it would only run if the
			// steered turn continued past the round boundary.
			return &llm.StreamResult{Content: "should not run"}, nil
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return firstReply(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return p, entered, release
}

// waitForChildID waits until a child runtime other than the parent is
// registered and returns its id and runtime.
func waitForChildID(t *testing.T, s *Server, parentID string) (string, *sessionRuntime) {
	t.Helper()
	var childID string
	waitFor(t, 5*time.Second, func() bool {
		for _, id := range s.registry.activeIDs() {
			if id != parentID {
				childID = id
				return true
			}
		}
		return false
	})
	rt, ok := s.registry.get(childID)
	if !ok {
		t.Fatalf("child runtime %s not registered", childID)
	}
	return childID, rt
}

// TestForegroundChildSteerReturnsTheRedirectedAnswer is the reported bug: the
// user steers a running FOREGROUND subagent (queued message + Send now). The
// child's turn yields at the round boundary, the queued message runs, and the
// parent's `subagent` call must return the redirected run's answer — not the
// internal yield sentinel rendered as a failed tool call.
func TestForegroundChildSteerReturnsTheRedirectedAnswer(t *testing.T) {
	var steered atomic.Bool
	provider, entered, release := foregroundProvider(func() *llm.StreamResult {
		// A tool call keeps the turn alive after the round in flight, which is
		// where the yield stops it.
		return &llm.StreamResult{ToolCalls: []llm.ToolCall{{
			ID: "t1", Name: "list_files", Args: map[string]any{"path": "."},
		}}}
	}, &steered)
	s, a := newContinuableServer(t, func() llm.LLMProvider { return provider })
	sp := continuableSpawner(t, s)
	keepParentPaneAttached(t, s)

	type result struct {
		report string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := sp.Spawn(context.Background(), a, "long job", "", 0)
		done <- result{report, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("child turn never entered the provider")
	}

	// The user opens the child pane, types, and presses Send now.
	childID, rt := waitForChildID(t, s, a.SessionID)
	if !rt.enqueueUserTurn("q1", "change of plan", nil) {
		t.Fatal("user message was refused")
	}
	if got := rt.sendNow("q1"); got != steerq.SendNowRecorded {
		t.Fatalf("sendNow = %v, want SendNowRecorded", got)
	}
	steered.Store(true)
	close(release)

	var res result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("foreground spawn did not return")
	}
	if res.err != nil {
		t.Fatalf("steered foreground spawn = %v, want the redirected run's answer", res.err)
	}
	if strings.Contains(res.report, "yielded") {
		t.Fatalf("the internal yield sentinel leaked into the tool result: %q", res.report)
	}
	if !strings.Contains(res.report, "redirected as asked") {
		t.Fatalf("report = %q, want the redirected run's answer", res.report)
	}
	if strings.Contains(res.report, "should not run") {
		t.Fatalf("the yielded turn ran another round: %q", res.report)
	}
	// The parent model is told why the answer is not the job's completion.
	if !strings.Contains(res.report, "queued user message") {
		t.Fatalf("report = %q, want the redirection note", res.report)
	}
	// The run is a normal completion for the sidebar, and the runtime is gone
	// (a foreground child does not outlive its tool call).
	if _, ok := s.registry.get(childID); ok {
		t.Fatal("a finished foreground child must be unregistered")
	}
	if info := s.ws.Store.Info(s.ws.GetWorkingDir(), childID); info == nil || info.SubagentStatus != "success" {
		t.Fatalf("saved child outcome = %+v, want success", info)
	}
	// The user's message is in the child's transcript, with its answer.
	sawSteer, sawAnswer := false, false
	for _, m := range rt.agent.SnapshotMessages() {
		switch {
		case m.Role == "user" && strings.Contains(m.Content, "change of plan"):
			sawSteer = true
		case m.Role == "assistant" && strings.Contains(m.Content, "redirected as asked"):
			sawAnswer = true
		}
	}
	if !sawSteer || !sawAnswer {
		t.Fatalf("steered message/answer missing from the child transcript (steer=%v answer=%v)", sawSteer, sawAnswer)
	}
}

// TestForegroundChildQueuedMessageRunsBeforeEviction pins the un-steered half
// of the same contract: a message typed into the child while it ran (no Send
// now) used to be dropped when the foreground runner evicted the runtime. It
// now runs before the run is reported, and the run's final answer is the answer
// to the user's message.
func TestForegroundChildQueuedMessageRunsBeforeEviction(t *testing.T) {
	provider, entered, release := foregroundProvider(func() *llm.StreamResult {
		// The turn ends on this round (no tool calls): the queued message
		// drains at the natural terminal boundary instead of a yield.
		return &llm.StreamResult{Content: "main report"}
	}, nil)
	s, a := newContinuableServer(t, func() llm.LLMProvider { return provider })
	sp := continuableSpawner(t, s)
	keepParentPaneAttached(t, s)

	done := make(chan error, 1)
	var report string
	go func() {
		var err error
		report, err = sp.Spawn(context.Background(), a, "long job", "", 0)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("child turn never entered the provider")
	}
	childID, rt := waitForChildID(t, s, a.SessionID)
	if !rt.enqueueUserTurn("q1", "change of plan", nil) {
		t.Fatal("user message was refused")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("spawn = %v, want the extended run's answer", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("foreground spawn did not return")
	}
	if !strings.Contains(report, "redirected as asked") {
		t.Fatalf("report = %q, want the queued message's answer", report)
	}
	if _, ok := s.registry.get(childID); ok {
		t.Fatal("a finished foreground child must be unregistered")
	}
	if info := s.ws.Store.Info(s.ws.GetWorkingDir(), childID); info == nil || info.SubagentStatus != "success" {
		t.Fatalf("saved child outcome = %+v, want success", info)
	}
}

// TestForegroundChildCancelWhileRedirected pins cancellation of the wait: the
// parent tool call going away stops the child's redirected turn, so nothing
// outlives the tool call that owns it.
func TestForegroundChildCancelWhileRedirected(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	p := llmtest.NewMockProvider()
	// The first round asks for a tool (so the yield has a round boundary to stop
	// at); the redirected turn blocks until the test cancels it.
	p.OnStream = func(ctx context.Context, msgs []llm.Message, _ *llm.StreamHandlers) (*llm.StreamResult, error) {
		last := ""
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" {
				last = msgs[i].Content
				break
			}
		}
		if strings.Contains(last, "change of plan") {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return &llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID: "t1", Name: "list_files", Args: map[string]any{"path": "."},
			}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	provider := llm.LLMProvider(p)
	s, a := newContinuableServer(t, func() llm.LLMProvider { return provider })
	sp := continuableSpawner(t, s)
	keepParentPaneAttached(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := sp.Spawn(ctx, a, "long job", "", 0)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("child turn never entered the provider")
	}
	childID, rt := waitForChildID(t, s, a.SessionID)
	if !rt.enqueueUserTurn("q1", "change of plan", nil) {
		t.Fatal("user message was refused")
	}
	if got := rt.sendNow("q1"); got != steerq.SendNowRecorded {
		t.Fatalf("sendNow = %v, want SendNowRecorded", got)
	}
	close(release) // the round in flight ends: the turn yields into the wait
	// Cancel once the REDIRECTED turn is the one running (the queued item left
	// the queue and a turn is active), so the wait path is the one exercised.
	waitFor(t, 5*time.Second, func() bool {
		active, _ := rt.turnState()
		return active && !rt.hasPendingDeliveries()
	})
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("spawn after cancel = %v, want a context cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("foreground spawn did not return after cancel")
	}
	if _, ok := s.registry.get(childID); ok {
		t.Fatal("the child runtime must be unregistered after the cancelled wait")
	}
	// The cancelled turn's own cleanup flush must land before the test's temp
	// dir goes away: wait for the turn lock to be free (the turn's goroutine
	// defers its release last).
	waitFor(t, 5*time.Second, func() bool {
		if !rt.turnMu.TryLock() {
			return false
		}
		rt.releaseTurn()
		return true
	})
}

// TestForegroundChildCloseWhileRedirected pins the other terminal path: closing
// the child's pane (or deleting it) while the extended run is waiting aborts it
// and reports the failure — a closed session must not read as a completed run.
func TestForegroundChildCloseWhileRedirected(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	p := llmtest.NewMockProvider()
	// The first round asks for a tool (so the yield has a round boundary to stop
	// at); the redirected turn blocks until the pane is closed.
	p.OnStream = func(ctx context.Context, msgs []llm.Message, _ *llm.StreamHandlers) (*llm.StreamResult, error) {
		last := ""
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" {
				last = msgs[i].Content
				break
			}
		}
		if strings.Contains(last, "change of plan") {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return &llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID: "t1", Name: "list_files", Args: map[string]any{"path": "."},
			}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s, a := newContinuableServer(t, func() llm.LLMProvider { return p })
	sp := continuableSpawner(t, s)
	keepParentPaneAttached(t, s)

	done := make(chan error, 1)
	go func() {
		_, err := sp.Spawn(context.Background(), a, "long job", "", 0)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("child turn never entered the provider")
	}
	childID, rt := waitForChildID(t, s, a.SessionID)
	if !rt.enqueueUserTurn("q1", "change of plan", nil) {
		t.Fatal("user message was refused")
	}
	if got := rt.sendNow("q1"); got != steerq.SendNowRecorded {
		t.Fatalf("sendNow = %v, want SendNowRecorded", got)
	}
	close(release)
	// Close once the REDIRECTED turn is the one running (the queued item left
	// the queue and a turn is active), so the wait path is the one exercised.
	waitFor(t, 5*time.Second, func() bool {
		active, _ := rt.turnState()
		return active && !rt.hasPendingDeliveries()
	})
	s.registry.closeRuntime(rt)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("spawn after close = %v, want a closed-session failure", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("foreground spawn did not return after the close")
	}
	if _, ok := s.registry.get(childID); ok {
		t.Fatal("the closed child runtime must be unregistered")
	}
}

// TestLastAssistantReport covers the report extraction used after a yield: the
// yielded turn itself ends on an empty assistant message when it stopped on a
// tool call, so the last NON-EMPTY assistant message is the run's answer.
func TestLastAssistantReport(t *testing.T) {
	a := agent.NewAgent(llmtest.NewMockProvider(), agent.NewExecutor(t.TempDir()), nil)
	a.Messages = []llm.Message{
		{Role: "user", Content: "job"},
		{Role: "assistant", Content: "kept work"},
		{Role: "assistant", Content: ""}, // the yielded round: tool calls only
	}
	if got := lastAssistantReport(a); got != "kept work" {
		t.Fatalf("lastAssistantReport = %q, want the last non-empty answer", got)
	}
	if got := lastAssistantReport(nil); got != "" {
		t.Fatalf("lastAssistantReport(nil) = %q, want empty", got)
	}
}
