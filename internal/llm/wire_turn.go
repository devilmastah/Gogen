package llm

import (
	"context"
	"fmt"

	"gogen/internal/debuglog"
)

// streamTurn is one round's wire request in protocol-neutral form. The shared
// recovery ladder drives it; each wire adapter implements the two transports
// (and owns its request body: the chat adapter memoizes a roundRequest, the
// Responses adapter its own body).
type streamTurn interface {
	// stream performs ONE streaming request. The chat adapter additionally
	// implements the chat_template_kwargs rejection retry inside, because
	// that retry re-issues the same round without the optional llama.cpp
	// kwargs and must not be visible to the shared ladder.
	stream(ctx context.Context, h *StreamHandlers) streamAttempt
	// nonStream performs the non-streaming variant of the SAME round, for
	// the ladder's last stage.
	nonStream(ctx context.Context) (Response, error)
}

// renderedState is what one stream attempt already delivered to the client.
// The recovery ladder uses it to choose between a live and a muted retry and
// to trim recovered text against what was rendered.
type renderedState struct {
	content   string
	reasoning string
	refusal   string
	toolCalls int
	model     string
}

// any reports whether the attempt surfaced any output at all. An attempt
// that rendered nothing died during the silent pre-first-token wait, so its
// retry may deliver live; otherwise the retry must be muted and trimmed.
func (r renderedState) any() bool {
	return r.content != "" || r.reasoning != "" || r.refusal != "" || r.toolCalls > 0
}

// toolOrText reports whether the attempt emitted anything that makes the
// recovered result a "partial stream" for the agent loop's bookkeeping.
func (r renderedState) toolOrText() bool {
	return r.any()
}

// streamAttempt is the outcome of one streaming request, protocol-neutral:
// the adapter's own accumulator stays inside the adapter and is reduced to
// renderedState for the ladder.
type streamAttempt struct {
	result *StreamResult
	err    error
	// fallbackEligible marks recoverable stream failures — everything that
	// surfaces as stream.Err() on a non-grace close: transport drops and
	// read timeouts, malformed SSE payloads, mid-stream SSE error frames,
	// and HTTP statuses on the streaming POST (which arrive only after the
	// SDK's own transport-level retries are exhausted). Clean closes that
	// built no result and grace expirations are terminal.
	fallbackEligible bool
	// rendered is what this attempt already delivered, for the ladder's
	// live-vs-muted decision and the recovered-text trim.
	rendered renderedState
}

// recoverStream is the shared stream recovery ladder: after the first
// streaming attempt failed, it performs one muted streaming retry (when the
// failure is transient) and then the non-streaming fallback. Protocol-neutral:
// every dialect gets the same retry, rate-limit and trimming policy.
func (p *OpenAIProvider) recoverStream(ctx context.Context, h *StreamHandlers, turn streamTurn, at streamAttempt) (*StreamResult, error) {
	streamErr := at.err
	if permanentStreamError(streamErr) {
		// A refusal on the request's merits (context length, auth, bad
		// parameter, unknown model): retrying or re-uploading non-streaming
		// cannot succeed. Return it so the caller runs its own recovery —
		// forced compaction for an overflow — instead of paying the retry
		// backoff and a third upload first.
		debuglog.Write("llm/stream_recovery", "permanent stream refusal; skipping the recovery ladder", "", map[string]any{
			"streamError": clipErrForLog(streamErr),
		})
		return nil, fmt.Errorf("stream error: %w", wrapContextWindowError(surfaceAPIError(streamErr)))
	}
	debuglog.Write("llm/stream_recovery", "stream attempt failed; recovery ladder entered", "", map[string]any{
		"streamError": clipErrForLog(streamErr),
		"retryable":   retryableStreamError(streamErr),
		"hadPartial":  at.rendered.any(),
	})
	// trimState is the rendered text the final recovery must trim against
	// (see trimRecoveredText): attempt 1's partial output normally, or —
	// when the retry delivered live — the retry's own partial output.
	trimState := at.rendered
	// rateLimited tracks whether ANY attempt in the ladder hit a provider
	// rate limit: that changes the recovery policy below (pace to Retry-After,
	// and do not spend a non-streaming regeneration on a limit).
	rateLimited := isRateLimited(streamErr)
	if retryableStreamError(streamErr) {
		// Hosts must know so the UI can leave the bare-spinner state; the
		// reason carries how far the attempt got and the underlying cause.
		h.OnStreamRetry(streamRetryLabel("stream interrupted", at.rendered, streamErr))
		// Let a briefly-persistent failure condition (router re-dialing a
		// dead upstream, a LAN blip) clear before re-requesting.
		if waitErr := waitStreamBackoff(ctx, recoveryDelay(streamErr, 0)); waitErr != nil {
			return nil, waitErr
		}
		if at.rendered.any() {
			// Muted retry: the client has already rendered a prefix of the
			// dead attempt, so the retry cannot stream live (its tokens would
			// interleave with text from another generation). Delivery is
			// buffered and trimmed at the end by trimRecoveredState.
			if res, retryErr := p.retryStreamTurn(ctx, turn, h, at.rendered); retryErr == nil {
				debuglog.Write("llm/stream_recovery", "muted streaming retry recovered the round", "", nil)
				return res, nil
			} else {
				rateLimited = rateLimited || isRateLimited(retryErr)
				debuglog.Write("llm/stream_retry", "streaming retry failed; using non-streaming fallback", "", map[string]any{
					"streamError": clipErrForLog(streamErr),
					"retryError":  clipErrForLog(retryErr),
				})
				streamErr = fmt.Errorf("%w; streaming retry also failed: %v", streamErr, retryErr)
			}
		} else {
			// Attempt 1 rendered NOTHING (the break hit before any output):
			// there is no rendered prefix to diverge from, so muting serves
			// no purpose — the retry delivers live, exactly like a normal
			// stream, instead of a silent end-of-retry batch.
			live := turn.stream(ctx, h)
			if live.err == nil {
				debuglog.Write("llm/stream_recovery", "live streaming retry recovered the round", "", nil)
				return live.result, nil
			}
			rateLimited = rateLimited || isRateLimited(live.err)
			debuglog.Write("llm/stream_retry", "streaming retry failed; using non-streaming fallback", "", map[string]any{
				"streamError": clipErrForLog(streamErr),
				"retryError":  clipErrForLog(live.err),
			})
			streamErr = fmt.Errorf("%w; streaming retry also failed: %v", streamErr, live.err)
			trimState = live.rendered
		}
	}
	// A rate-limited round must NOT spend a non-streaming regeneration. The
	// fallback uploads the entire conversation again, and a rate limit is not
	// a transport failure that a re-request can fix.
	if rateLimited {
		debuglog.Write("llm/stream_recovery", "rate limited: skipping the non-streaming fallback", "", map[string]any{
			"streamError": clipErrForLog(streamErr),
		})
		return nil, fmt.Errorf("stream error: %w", wrapContextWindowError(surfaceAPIError(streamErr)))
	}
	// The fallback re-requests the turn non-streaming; hosts must know the
	// spinner now covers a full silent regeneration.
	h.OnStreamRetry(streamRetryLabel("non-streaming recovery", trimState, streamErr))
	// Longer wait than the streaming retry: the fallback re-requests the
	// whole turn, so it is worth giving the upstream a bigger window to
	// recover before spending a full silent regeneration on it.
	if waitErr := waitStreamBackoff(ctx, recoveryDelay(streamErr, 1)); waitErr != nil {
		return nil, waitErr
	}
	return p.handleStreamFallback(ctx, turn, h, streamErr, trimState)
}

// retryStreamTurn runs ONE additional streaming attempt with live-delivery
// callbacks muted, and on success delivers only the text the client has not
// already rendered: the suffix beyond the first attempt's partial output, via
// trimRecoveredText. Tokens cannot be delivered live during the retry: a
// fresh generation matches the already-rendered prefix only until it
// diverges, and the trim contract forbids splicing two divergent generations
// into one bubble. Tool-call UI callbacks stay muted too.
func (p *OpenAIProvider) retryStreamTurn(ctx context.Context, turn streamTurn, h *StreamHandlers, first renderedState) (*StreamResult, error) {
	quiet := ensureStreamCallbacks(&StreamHandlers{})
	at := turn.stream(ctx, quiet)
	if at.err != nil {
		return nil, at.err
	}
	result := at.result
	reasoning := trimRecoveredText(first.reasoning, result.Reasoning)
	content := trimRecoveredText(first.content, result.Content)
	refusal := trimRecoveredText(first.refusal, result.Refusal)
	if reasoning != "" {
		h.OnThinkingToken(reasoning)
	}
	if content != "" {
		h.OnToken(content)
	} else if refusal != "" {
		h.OnToken(refusal)
	}
	if result.Model == "" {
		result.Model = first.model
	}
	result.PartialStream = first.toolOrText()
	return result, nil
}

// handleStreamFallback is the last stage of the stream recovery ladder: the
// streaming attempt AND the muted streaming retry both failed, so it attempts
// a non-streaming request to recover partial results.
func (p *OpenAIProvider) handleStreamFallback(ctx context.Context, turn streamTurn, h *StreamHandlers, streamErr error, rendered renderedState) (*StreamResult, error) {
	// Deliberately NOT firing OnStreamEnd / OnRecoverPartialStream here: the
	// agent loop owns those and fires them exactly once when it finalizes the
	// round (see the chat path's original contract).
	resp, fbErr := turn.nonStream(ctx)
	if fbErr != nil {
		debuglog.Write("llm/stream_recovery", "non-streaming fallback failed", "", map[string]any{
			"streamError":   clipErrForLog(streamErr),
			"fallbackError": clipErrForLog(fbErr),
		})
		// Classify the STREAM error (the primary cause): a context-window
		// refusal that also fails the fallback must reach the agent run loop
		// still classified.
		return nil, fmt.Errorf("stream error: %w (non-streaming fallback also failed: %v)", wrapContextWindowError(surfaceAPIError(streamErr)), surfaceAPIError(fbErr))
	}
	// Re-render only the suffix beyond what the failed stream already
	// emitted, so the live bubble does not show the recovered text twice.
	reasoning := trimRecoveredText(rendered.reasoning, resp.Reasoning)
	content := trimRecoveredText(rendered.content, resp.Content)
	refusal := trimRecoveredText(rendered.refusal, resp.Refusal)
	if reasoning != "" {
		h.OnThinkingToken(reasoning)
	}
	if content != "" {
		h.OnToken(content)
	} else if refusal != "" {
		h.OnToken(refusal)
	}
	model := resp.Model
	if model == "" {
		model = rendered.model
	}
	logFallbackResponse(model, streamErr, resp)
	debuglog.Write("llm/stream_recovery", "non-streaming fallback recovered the round", "", map[string]any{
		"streamError": clipErrForLog(streamErr),
		"model":       model,
	})
	return &StreamResult{
		Content:       resp.Content,
		Reasoning:     resp.Reasoning,
		Refusal:       resp.Refusal,
		ToolCalls:     resp.ToolCalls,
		Usage:         resp.Usage,
		PartialStream: rendered.toolOrText(),
		Model:         model,
		WireItems:     resp.WireItems,
	}, nil
}
