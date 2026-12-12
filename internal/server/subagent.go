package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gogen/internal/agent"
	"gogen/internal/contextmgr"
	sesspkg "gogen/internal/session"
	"gogen/internal/subagents"
)

// subagentSpawner implements agent.SubagentSpawner for the web server:
// children are FULL session runtimes — attachable panes with live streaming
// (D2), registered under their parent, exempt from cap eviction, with delete
// approvals routed to the parent's clients when no child client is attached
// (D6). The child runs with its own turn lock and context window; the parent
// tool call blocks until the child finishes (or the parent turn is
// cancelled, which propagates).
//
// When the spawner implements agent.ContinuableSubagentSpawner (it does) the
// subagent tool gains run_in_background and the control tools; children then
// stay registered past their main turn (held, retention-bounded) for
// messaging.
//
// The embedded Spawner owns that continuable lifecycle (admission, caps,
// retention, release, and the control tools — internal/subagents); this type
// supplies the host-specific halves through subagents.Host: runtime
// construction, turn execution, the sidebar broadcasts, and parent delivery
// (see subagent_continuable.go).
type subagentSpawner struct {
	*subagents.Spawner[*sessionRuntime]
	s *Server

	// retain bounds how long a finished continuable child stays registered
	// (0 = subagents.DefaultRetain). Tests shorten it.
	retain time.Duration
	// maxFinished caps finished continuable children per parent
	// (0 = subagents.DefaultMaxFinished).
	maxFinished int
	// maxLive overrides the user-facing per-parent cap on ACTIVE subagents
	// (0 = the configured subagent_max_concurrent limit — see
	// concurrentLimit).
	maxLive int
	// maxLiveGuard overrides the internal per-parent cap on non-finished
	// children (0 = subagents.DefaultMaxLive).
	maxLiveGuard int
}

// newSubagentSpawner wires the web host to the shared continuable lifecycle.
// The host pointer is required up front (the lifecycle calls back into it),
// so the two are constructed in this one place — NewServer and tests both use
// it, and a spawner built any other way has no lifecycle to drive.
func newSubagentSpawner(s *Server) *subagentSpawner {
	sp := &subagentSpawner{s: s}
	sp.Spawner = subagents.New[*sessionRuntime](sp)
	return sp
}

// truncateReport bounds the tool result returned to the parent agent.
func truncateReport(report string, err error) string {
	if err != nil {
		return err.Error()
	}
	return agent.TruncateSubagentReport(report)
}

// newChildRuntime creates and registers a nested child runtime for parent:
// fresh session agent (model selection, label, depth, parent link), D6
// approval forwarding, registry registration. Returns the child runtime,
// its label, and the RAW (unwrapped) job. Shared by the foreground Spawn
// and the background SpawnBackground so the two cannot drift.
//
// The factory does NOT announce the child: the subagent_started broadcast
// belongs to the caller, AFTER admission. Spawn and Fork have already
// cleared their caps when the child is created, so they announce
// immediately; SpawnBackground checks its caps after registration and must
// discard a refused child WITHOUT announcing it — an announced child that
// is then refused would leave a phantom "running" row in the parent's
// sidebar that no event ever resolves.
func (sp *subagentSpawner) newChildRuntime(ctx context.Context, parent *agent.Agent, job, model string, depth int) (*sessionRuntime, string, string, error) {
	s := sp.s
	if parent == nil {
		return nil, "", "", fmt.Errorf("subagent: parent agent is nil")
	}
	// Liveness guard only (the D6 approver re-resolves the parent by id at
	// approval time): the spawn must fail when the parent's runtime is gone.
	if _, ok := s.registry.get(parent.SessionID); !ok {
		return nil, "", "", fmt.Errorf("subagent: parent session is not live")
	}

	childID := sesspkg.NewID()
	child := s.ws.NewSessionAgent(nil, childID)
	child.SetSubagentDepth(depth + 1)
	child.SetParentID(parent.SessionID)
	runtimeCfg := s.ws.GetRuntimeConfig()
	// Model cascade (fully shared with the TUI spawner — see
	// ResolveSubagentModel/ApplySubagentModel): explicit tool argument >
	// configured subagent model > the parent's live model (unless it is
	// the workspace default the child is already seeded with). The
	// explicit argument is a hard requirement: an unselectable model
	// fails the spawn. The other tiers fall back to the default rather
	// than failing — it is already on the provider (fail open). The
	// parent tier passes the qualified selector form ("profile/id" for a
	// non-default owner) so the child selects the SAME (profile, ID) the
	// parent runs on, not a same-ID model on the default profile.
	m, src := agent.ResolveSubagentModel(model, runtimeCfg.SubagentModel, parent.CurrentModelRef().String(), s.ws.DefaultModel())
	if err := agent.ApplySubagentModel(ctx, child, m, src); err != nil {
		return nil, "", "", err
	}
	// The reasoning effort follows the same cascade as the model: the
	// configured subagent level (settings) wins; empty = inherit the
	// parent's live level. Applied AFTER the model cascade so validity is
	// resolved against the child's final model (a level it does not accept
	// is omitted — see ApplySubagentThinkingLevel).
	agent.ApplySubagentThinkingLevel(child, parent, runtimeCfg.SubagentThinkingLevel)
	label := agent.SubagentLabel(job)
	child.RenameSession(label)
	// The job wrapper applies AFTER label derivation: labels and the
	// subagent_started event keep the original job the parent wrote; only
	// the child's first message carries the wrapped job.
	rawJob := job

	childRt := newWorkspaceRuntime(child, sp.workspace())
	childRt.parentID = parent.SessionID
	childRt.nested = true
	// D6: delete approvals go to the child's own attached clients (the
	// child pane shows the modal); with none attached they route to the
	// parent's clients so a headless child can never hang an approval. The
	// parent is resolved by id at approval time (routeApprovalsTo) — the
	// runtime pointer captured here goes stale when the parent is
	// orphan-evicted and reopened while the child keeps running.
	childRt.routeApprovalsTo(s.registry, parent.SessionID)

	// Register BEFORE the turn so attach/cancel/approvals resolve. Nested
	// runtimes are cap-exempt, so register never evicts.
	s.registry.register(childID, childRt)

	// Children never push progress into the parent conversation. A run's
	// result is the foreground Spawn tool result or a compact background
	// terminal event plus get_agent_result; send_message adds one exact
	// reply. Progress remains pull-side through list_agents and the child pane.

	return childRt, label, rawJob, nil
}

func (sp *subagentSpawner) Spawn(ctx context.Context, parent *agent.Agent, job, model string, depth int) (string, error) {
	s := sp.s
	// The foreground child holds a slot of the concurrent limit for the
	// whole turn, exactly like a background child: AcquireForeground
	// reserves the slot atomically with the cap check (active children
	// against the user-facing limit, non-finished against the internal
	// guard), and the deferred release frees it on every exit path.
	ok, guardHit := sp.AcquireForeground(parent.SessionID)
	if !ok {
		return "", sp.SpawnCapError(parent.SessionID, guardHit)
	}
	defer sp.ReleaseForeground(parent.SessionID)
	childRt, label, rawJob, err := sp.newChildRuntime(ctx, parent, job, model, depth)
	if err != nil {
		return "", err
	}
	childID := childRt.agent.SessionID
	parentRt, _ := s.registry.get(parent.SessionID) // still live: registered above

	// Announce the admitted child (the sidebar row's attach target). The
	// caps were checked before the child existed, so every Spawn that gets
	// here is admitted — announce unconditionally, like Fork does below.
	parentRt.broadcast(WSMessage{
		Type:           "subagent_started",
		SessionID:      parent.SessionID,
		SubagentID:     childID,
		SubagentLabel:  label,
		SubagentJob:    truncateJob(rawJob),
		SubagentParent: parent.SessionID,
	})

	report, redirected, err := sp.runForegroundTurn(ctx, childRt, agent.FormatSubagentJob(rawJob))
	// Every foreground return is bounded by the documented subagent-report
	// cap. The generic tool-result cap may be lower, but must never be the
	// only guard for a subagent report.
	report = agent.TruncateSubagentReport(report)
	sp.finalizeForegroundChild(childRt, parentRt, label, report, err)
	if err != nil {
		return report, fmt.Errorf("subagent %s: %w", childID, err)
	}
	if redirected {
		return redirectedRunNote + report, nil
	}
	return report, nil
}

// redirectedRunNote prefixes a foreground child's result when a queued user
// message (typed into the child's pane while it ran — with Send now, or after
// the turn) took the run over: the answer that follows is the answer to the
// user's message, not necessarily the answer to the spawned job, and the parent
// model must not read it as a plain completion of its own task.
const redirectedRunNote = "Note: a queued user message took this subagent's run over; " +
	"the answer below is the final result of the extended run, not necessarily the completion of the spawned job.\n\n"

// foregroundQuietPoll bounds how often a foreground child runner re-probes a
// redirected child for the end of its queued turns. The probe holds the turn
// lock, so it cannot miss a queued turn that is starting; the interval only
// decides how quickly the runner notices that the last one ended.
const foregroundQuietPoll = 20 * time.Millisecond

// runForegroundTurn runs one blocking child turn and follows a run that a
// queued user message took over.
//
// A foreground child is unregistered as soon as its turn returns (it is not a
// continuable background child), so a message the user typed into the child's
// pane must be finished BEFORE that: evicting the runtime with the message
// still queued silently drops it, and a Send now makes the child's turn yield
// at a round boundary (agent.TurnYielded) — which the lifecycle reports as
// subagents.ErrYielded, NOT as a completion. Handing that sentinel to the
// parent made steering a foreground child read as a failed `subagent` call
// ("turn yielded to a queued message") even though the child was alive and had
// more work to do.
//
// redirected reports that the returned report is the queued run's final
// answer; the caller prefixes it (redirectedRunNote) so the parent model knows
// the result is the user's redirect, not its job's completion.
func (sp *subagentSpawner) runForegroundTurn(ctx context.Context, rt *sessionRuntime, prompt string) (report string, redirected bool, err error) {
	// Snapshot the pop counter BEFORE the turn: a user delivery the worker pops
	// while the run is in flight leaves the queue immediately, so the queue
	// alone cannot tell "the run was extended" from "nothing is pending".
	userTurns := rt.userDeliveries.Load()
	report, err = sp.runChildTurn(ctx, rt, prompt)
	steered := errors.Is(err, subagents.ErrYielded)
	if err != nil && !steered {
		// The run is over (cancelled, evicted, provider failure): a queued
		// message must not start a turn on the runtime the caller is about to
		// unregister — nobody would receive its output.
		stopChildRun(rt)
		return report, false, err
	}
	if !steered && !rt.hasQueuedUserTurn() && rt.userDeliveries.Load() == userTurns {
		return report, false, nil
	}
	// A queued user message extended this run (Send now yielded the turn, or
	// the message is still waiting/running): follow it to its end before the
	// runtime is unregistered, or the message is dropped with the eviction.
	//
	// Hold the runtime for the rest of the run: the turn-end orphan check would
	// otherwise evict an unwatched child between the queued turns (the hold is
	// exactly the background-child exemption). It stays held until the caller
	// unregisters the runtime, so an orphan eviction cannot land between the
	// quiet probe and the outcome flush (which would persist the child without
	// its final outcome and let the sidebar read it as interrupted).
	rt.held.Store(true)
	if waitErr := sp.waitChildRunQuiet(ctx, rt); waitErr != nil {
		return "", true, waitErr
	}
	// The queued turns are the run's newest work, so their answer is the run's
	// answer — a yielded turn returns no output at all (the model never
	// finished the round it was stopped before).
	return lastAssistantReport(rt.agent), true, nil
}

// waitChildRunQuiet blocks until the child has finished the turns a queued
// message started: no turn running, an empty delivery queue, and no delivery
// worker mid-handoff. The probe runs under the turn lock (see
// sessionRuntime.childRunQuiet), so a queued turn that is starting cannot be
// mistaken for a finished run.
//
// ctx cancellation stops the child's in-flight turn and reports the context
// error, exactly like a cancelled foreground turn: nothing may outlive the tool
// call that owns it.
func (sp *subagentSpawner) waitChildRunQuiet(ctx context.Context, rt *sessionRuntime) error {
	ticker := time.NewTicker(foregroundQuietPoll)
	defer ticker.Stop()
	for {
		if rt.evicted.Load() {
			return fmt.Errorf("the subagent session was closed before its queued message finished")
		}
		if rt.childRunQuiet() {
			return nil
		}
		select {
		case <-ctx.Done():
			stopChildRun(rt)
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// stopChildRun aborts the child's redirected run when the parent tool call went
// away. The runtime is marked RETIRING first (the delivery worker re-checks that
// flag after it wins the turn lock, so no queued turn can start behind the
// cancel; evicted is the wrong claim here — it would make the orphan sweep
// delete the child's session before the outcome is flushed), then the turn lock
// is drained: drainTurnLock's per-slice cancelInFlight stops a turn that is
// already running, and the lock wait covers the worker's pop→start handoff — a
// single cancelInFlight can land BEFORE the next turn registered its cancel
// handle, leaving it running with the server-owned context foreground
// deliveries use.
func stopChildRun(rt *sessionRuntime) {
	if rt.evicted.Load() || rt.retiring.Swap(true) {
		// Already claimed (evicted, or retiring): whoever claimed it owns the
		// drain.
		return
	}
	rt.drainTurnLock(wsStreamDrainWait)
}

// childRunQuiet reports whether the child's redirected run is over: no turn
// running, an empty delivery queue, and no delivery worker mid-handoff.
//
// The probe holds turnMu — the lock the delivery worker must win to start the
// next queued turn — and re-checks the queue under it, so the worker's
// pop→start handoff reads as busy (the lock is held, or the queue is empty but
// the worker is still finishing). That is the same handoff window Release and
// drainTurnLock exist for.
func (rt *sessionRuntime) childRunQuiet() bool {
	if !rt.turnMu.TryLock() {
		return false
	}
	defer rt.releaseTurn()
	if active, _ := rt.turnState(); active {
		return false
	}
	return !rt.hasPendingDeliveries() && !rt.deliverWorker.Load()
}

// lastAssistantReport returns the child's most recent non-empty assistant
// message — the final answer of the run that took over after a yield (the
// yielded turn itself ends on an empty message when it stopped on a tool call).
func lastAssistantReport(a *agent.Agent) string {
	if a == nil {
		return ""
	}
	msgs := a.SnapshotMessages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "assistant" {
			continue
		}
		if strings.TrimSpace(msgs[i].Content) != "" {
			return msgs[i].Content
		}
	}
	return ""
}

// sweepOrphanedChild removes the child's saved file when a concurrent
// DELETE of the parent won the race against a child write that landed
// after it: the runtime was evicted as part of the delete cascade and the
// parent's file is gone, so the write resurrected the child as an
// invisible orphan (excluded from the flat list/prune/latest). Best
// effort — the delete/eviction paths' own sweeps cover the window before
// this check runs.
func (sp *subagentSpawner) sweepOrphanedChild(rt *sessionRuntime, parentID, childID string) {
	if sp.s.ws.Store == nil {
		return // no persistence: no file to resurrect
	}
	if rt.evicted.Load() && sp.s.ws.Store.Info(sp.s.ws.GetWorkingDir(), parentID) == nil {
		_ = sp.s.ws.Store.Delete(sp.s.ws.GetWorkingDir(), childID)
	}
}

// finalizeForegroundChild runs the shared post-turn epilogue for a
// foreground child (Spawn and Fork), in a fixed order that encodes the
// persistence/orphan contract: the outcome flush may resurrect the
// child's file after a concurrent parent DELETE, so the orphan sweep runs
// AFTER the flush; the registry removal, the detach notification and the
// finished broadcast then run exactly once, here, so the contract has a
// single definition.
func (sp *subagentSpawner) finalizeForegroundChild(rt, parentRt *sessionRuntime, label string, report string, err error) {
	rt.agent.FinishSubagentOutcome(report, err)
	sp.sweepOrphanedChild(rt, parentRt.agent.SessionID, rt.agent.SessionID)

	// The child is persisted by its turn (doPersist); unregistering keeps
	// the registry clean — the saved session stays attachable via the
	// sidebar row (ensureSessionRuntime reloads it).
	sp.s.registry.remove(rt.agent.SessionID)
	// Attached child panes must close: the runtime is gone, and a message
	// sent to it would be silently dropped (the evicted guard). Same
	// notification as the eviction path — the session stays in the saved
	// list and reopens from the store.
	rt.broadcast(WSMessage{Type: "session_detached", SessionID: rt.agent.SessionID})
	parentRt.broadcast(WSMessage{
		Type:            "subagent_finished",
		SessionID:       parentRt.agent.SessionID,
		SubagentID:      rt.agent.SessionID,
		SubagentLabel:   label,
		SubagentParent:  parentRt.agent.SessionID,
		SubagentSuccess: err == nil,
		SubagentSummary: truncateReport(report, err),
	})
}

// routeApprovalsTo wires the D6 delete-approval routing for a nested
// child: delete approvals go to the child's own attached clients (the
// child pane shows the modal); with none attached they route to the
// parent's clients so a headless child can never hang an approval. The
// parent is resolved by id AT APPROVAL TIME (nestedDeleteApprover), never
// via the runtime pointer captured at spawn: the parent can be
// orphan-evicted while its background child keeps running and later
// reopened as a fresh runtime under the same id, and an approval routed to
// the dead pointer would wait forever. An approval nobody can answer is
// denied fail-closed instead of being parked.
func (rt *sessionRuntime) routeApprovalsTo(reg *sessionRegistry, parentID string) {
	rt.approverOverride = reg.nestedDeleteApprover(rt, parentID)
	rt.commandApproverOverride = reg.nestedCommandApprover(rt, parentID)
}

// workspace returns the workspace a child runtime follows (approval hold,
// join_queued), or nil for a spawner built without a server.
func (sp *subagentSpawner) workspace() *Workspace {
	if sp.s != nil {
		return sp.s.ws
	}
	return nil
}

// runChildTurn runs one full agent turn on the child runtime: the child's
// stream handles are registered so the Cancel button on an attached child
// pane works, events broadcast to the child's clients (live transcript when
// attached), and the parent context propagates cancellation. The turn
// skeleton itself (evicted check, turn-active lifecycle, stream handlers,
// error tail) is shared with startTurn via runTurnBody. The child's own
// turnMu serializes against attach/approval handlers.
func (sp *subagentSpawner) runChildTurn(parentCtx context.Context, rt *sessionRuntime, job string) (string, error) {
	// Derive the run directly from the supplied owner context. Foreground
	// callers pass the parent tool context, so cancellation propagates without
	// a relay goroutine; background callers pass their child-owned context,
	// which intentionally survives the spawning tool call. Installed before
	// stream registration, so an already-cancelled context is observed even
	// if the provider has not started.
	runCtx, runCancel := context.WithCancel(parentCtx)
	defer runCancel()

	type turnResult struct {
		out string
		err error
	}
	resCh := make(chan turnResult, 1)
	go func() {
		// Panic guard registered FIRST so it runs LAST, after the stream and
		// turn-lock cleanup below. It also ANSWERS resCh: a silent recovery
		// would leave the parent turn parked on the receive (or on the drain
		// after its own cancellation) forever, so the panic becomes the
		// child's tool result. resCh is buffered, so reporting cannot block
		// even when the parent has already given up.
		defer func() {
			if r := recover(); r != nil {
				logRecoveredPanic("subagent child turn", r)
				resCh <- turnResult{err: fmt.Errorf("child agent turn panicked: %v", r)}
			}
		}()
		// Lock FIRST, then register the stream handles: holding turnMu proves
		// the previous turn's stream has fully ended (end() precedes the turn
		// unlock), which is the invariant that makes begin() safe from
		// clobbering live handles — registering before the lock let a
		// send_message to this new child start a turn that overwrote the
		// handles the job had just installed.
		defer rt.releaseTurn()
		defer rt.stream.end()
		rt.turnMu.Lock()
		errCh := rt.stream.begin(runCancel)
		defer func() { errCh <- nil }()
		// Child turn options: no owner connection, no positioned token
		// frames, no error log/hook (the parent sees the error as the tool
		// result), no persist warning/usage frame (the spawner flushes the
		// outcome).
		out, err := rt.runTurnBody(runCtx, job, nil, turnOpts{})
		if err == nil && rt.agent.TurnYielded() {
			// The parent steered this run: the turn stopped at a round boundary
			// with its work flushed, and the queued message runs next. Report it
			// as the lifecycle's "no completion" sentinel instead of an empty
			// successful run.
			err = subagents.ErrYielded
		}
		if errors.Is(err, errTurnEvicted) {
			// The runtime was released while we waited for the lock
			// (close/delete/release evict without holding turnMu): nothing
			// to stream to. The defers above still run, so the stream's
			// cancel handle is cleared (begin already ran) and
			// cancelInFlight's errCh wait is released instead of blocking
			// until the drain timeout. The caller's evicted check handles
			// the rest.
			err = fmt.Errorf("child runtime was released while starting")
		}
		resCh <- turnResult{out: out, err: err}
	}()

	select {
	case res := <-resCh:
		// Cancel the child context so the watcher used by an earlier
		// implementation (or a provider retaining the context) observes the
		// terminal transition. Background ownership is supplied by runCtx.
		runCancel()
		// A cancelled parent turn surfaces as a child error; translate it
		// so the parent agent sees a clear reason.
		if parentCtx.Err() != nil && res.err == nil {
			return res.out, parentCtx.Err()
		}
		return res.out, res.err
	case <-parentCtx.Done():
		runCancel()
		<-resCh // let the child unwind (bounded by its own turn)
		return "", parentCtx.Err()
	}
}

func truncateJob(job string) string {
	return contextmgr.Truncate(job, 200, contextmgr.TruncateOptions{Marker: "…"})
}
