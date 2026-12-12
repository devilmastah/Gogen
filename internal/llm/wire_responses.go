package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

// wireItemsResponsesKey is the Message.WireItems key under which the
// Responses adapter stores the round-trip items it must replay (reasoning
// items, whose encrypted content makes a stateless Responses request valid).
const wireItemsResponsesKey = "responses"

// responsesTurn is one round's Responses API request. The request is built and
// serialized once; every recovery-ladder attempt re-issues the identical
// conversation, matching the chat adapter's roundRequest contract.
type responsesTurn struct {
	p      *OpenAIProvider
	client *openai.Client
	params responses.ResponseNewParams

	streamOnce   sync.Once
	streamBody   []byte
	streamErr    error
	fallbackOnce sync.Once
	fallbackBody []byte
	fallbackErr  error
}

func (p *OpenAIProvider) newResponsesTurn(ctx context.Context, messages []Message, allowed map[string]struct{}, tools []Tool) *responsesTurn {
	return &responsesTurn{
		p:      p,
		client: p.protocolClient(ctx, WireResponses),
		params: p.buildResponsesParams(messages, tools, allowed),
	}
}

// buildResponsesParams converts the conversation and tool set to the
// Responses request shape: system messages become instructions, history
// becomes input items, and assistant tool calls / tool results become
// function_call / function_call_output items.
func (p *OpenAIProvider) buildResponsesParams(messages []Message, tools []Tool, allowed map[string]struct{}) responses.ResponseNewParams {
	instructions, input := responsesConversation(messages, ReasoningEchoEnabled())
	params := responses.ResponseNewParams{
		Model: shared.ResponsesModel(p.currentModel()),
		Input: responses.ResponseNewParamsInputUnion{OfInputItemList: input},
		Tools: responsesTools(tools, allowed),
	}
	if instructions != "" {
		params.Instructions = param.NewOpt(instructions)
	}
	if p.promptCacheKey.Valid() {
		params.PromptCacheKey = p.promptCacheKey
	}
	// Thinking level: same policy as chat (omit unless the model declares the
	// value), mapped to the Responses reasoning effort field.
	if level := p.effectiveThinkingLevel(); level != "" {
		params.Reasoning = shared.ReasoningParam{Effort: shared.ReasoningEffort(level)}
	}
	return params
}

// effectiveThinkingLevel returns the configured level when the current model
// accepts it, else "" (omit the parameter). Shared by the dialect adapters so
// the reasoning-effort policy is identical everywhere.
func (p *OpenAIProvider) effectiveThinkingLevel() string {
	p.modelsMu.RLock()
	level := p.thinkingLevel
	p.modelsMu.RUnlock()
	if level == "" || level == "off" {
		return ""
	}
	for _, accepted := range p.acceptedReasoningEfforts() {
		if accepted == level {
			return level
		}
	}
	return ""
}

// responsesConversation converts the message history to Responses instructions
// and input items.
func responsesConversation(messages []Message, echoReasoning bool) (string, responses.ResponseInputParam) {
	var instructions []string
	input := make(responses.ResponseInputParam, 0, len(messages))
	for _, m := range messages {
		switch m.Role {
		case "system":
			if m.Content != "" {
				instructions = append(instructions, m.Content)
			}
		case "user":
			input = append(input, responsesUserItem(m))
		case "assistant":
			// Reasoning items first: they are the provider-native round-trip
			// state for this assistant turn and must precede the calls they
			// explain.
			if echoReasoning {
				for _, raw := range m.WireItems[wireItemsResponsesKey] {
					var item responses.ResponseInputItemUnionParam
					if err := json.Unmarshal(raw, &item); err == nil {
						input = append(input, item)
					}
				}
			}
			if m.Content != "" {
				input = append(input, responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleAssistant))
			}
			for i := range m.ToolCalls {
				tc := &m.ToolCalls[i]
				input = append(input, responses.ResponseInputItemParamOfFunctionCall(
					toolCallArgumentsJSON(tc), tc.ID, tc.Name))
			}
		case "tool":
			out := responses.ResponseInputItemUnionParam{}
			fo := responses.ResponseInputItemFunctionCallOutputParam{}
			fo.CallID = param.NewOpt(m.ToolCallID)
			fo.Output.OfString = param.NewOpt(m.Content)
			out.OfFunctionCallOutput = &fo
			input = append(input, out)
		}
	}
	return strings.Join(instructions, "\n\n"), input
}

// responsesUserItem builds one user input item, including image parts.
func responsesUserItem(m Message) responses.ResponseInputItemUnionParam {
	if !m.HasImages() {
		return responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleUser)
	}
	parts := make(responses.ResponseInputMessageContentListParam, 0, 1+len(m.Images))
	if m.Content != "" {
		parts = append(parts, responses.ResponseInputContentParamOfInputText(m.Content))
	}
	for _, img := range m.Images {
		if img.DataURL == "" {
			continue
		}
		detail := img.Detail
		if detail == "" {
			detail = "auto"
		}
		part := responses.ResponseInputContentParamOfInputImage(responses.ResponseInputImageDetail(detail))
		part.OfInputImage.ImageURL = param.NewOpt(img.DataURL)
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleUser)
	}
	return responses.ResponseInputItemParamOfMessage(parts, responses.EasyInputMessageRoleUser)
}

func responsesTools(tools []Tool, allowed map[string]struct{}) []responses.ToolUnionParam {
	out := make([]responses.ToolUnionParam, 0, len(tools))
	for _, t := range tools {
		if allowed != nil {
			if _, ok := allowed[t.Name]; !ok {
				continue
			}
		}
		out = append(out, responses.ToolUnionParam{OfFunction: &responses.FunctionToolParam{
			Name:        t.Name,
			Description: param.NewOpt(t.Description),
			Parameters:  t.Parameters,
		}})
	}
	return out
}

func (t *responsesTurn) streaming() ([]byte, error) {
	t.streamOnce.Do(func() {
		t.streamBody, t.streamErr = t.params.MarshalJSON()
	})
	return t.streamBody, t.streamErr
}

func (t *responsesTurn) nonStreaming() ([]byte, error) {
	t.fallbackOnce.Do(func() {
		t.fallbackBody, t.fallbackErr = t.params.MarshalJSON()
	})
	return t.fallbackBody, t.fallbackErr
}

// stream performs one Responses streaming request with live callbacks.
func (t *responsesTurn) stream(ctx context.Context, h *StreamHandlers) streamAttempt {
	body, err := t.streaming()
	if err != nil {
		return streamAttempt{err: fmt.Errorf("serialize responses request: %w", err)}
	}
	params := responses.ResponseNewParams{Model: t.params.Model}
	stream := t.client.Responses.NewStreaming(ctx, params, option.WithRequestBody("application/json", body))
	defer stream.Close()

	// Closing the stream from a watcher unblocks Next promptly on ctx cancel
	// (important for --web Ctrl+C); same mechanism as the chat adapter.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = stream.Close()
		case <-stopWatch:
		}
	}()

	acc := newResponsesAccumulator()

	// Stall watchdog: identical contract to the chat adapter's (no surfaced
	// event for a while → OnStreamStall; informational only).
	stallAfter := streamStallAfter()
	var lastChunk atomic.Int64
	lastChunk.Store(time.Now().UnixNano())
	if stallAfter > 0 {
		onStall := h.OnStreamStall
		if onStall == nil {
			onStall = func() {}
		}
		go func() {
			ticker := time.NewTicker(stallAfter)
			defer ticker.Stop()
			for {
				select {
				case <-stopWatch:
					return
				case <-ticker.C:
					if time.Since(time.Unix(0, lastChunk.Load())) >= stallAfter {
						onStall()
					}
				}
			}
		}()
	}

	for stream.Next() {
		lastChunk.Store(time.Now().UnixNano())
		if ctx.Err() != nil {
			return streamAttempt{rendered: acc.renderedState(), err: ctx.Err()}
		}
		if acc.processEvent(stream.Current(), h) {
			break
		}
		if h.StopStream != nil && h.StopStream() {
			return acc.budgetAttempt()
		}
	}

	if err := ctx.Err(); err != nil {
		return streamAttempt{rendered: acc.renderedState(), err: err}
	}
	if err := stream.Err(); err != nil {
		return streamAttempt{rendered: acc.renderedState(), err: err, fallbackEligible: true}
	}

	res, berr := acc.buildResult()
	return streamAttempt{result: res, rendered: acc.renderedState(), err: berr, fallbackEligible: acc.failed}
}

// nonStream performs the round's non-streaming Responses request.
func (t *responsesTurn) nonStream(ctx context.Context) (Response, error) {
	body, err := t.nonStreaming()
	if err != nil {
		return Response{}, fmt.Errorf("serialize responses request: %w", err)
	}
	params := responses.ResponseNewParams{Model: t.params.Model}
	resp, err := t.client.Responses.New(ctx, params, option.WithRequestBody("application/json", body))
	if err != nil {
		return Response{}, wrapContextWindowError(fmt.Errorf("openai api error: %w", surfaceAPIError(err)))
	}
	return responseFromResponses(resp)
}

// generateResponses is GenerateResponse's non-streaming path for the
// Responses dialect: one request, mapped to the neutral Response.
func (p *OpenAIProvider) generateResponses(ctx context.Context, messages []Message, allowed map[string]struct{}, tools []Tool) (Response, error) {
	params := p.buildResponsesParams(messages, tools, allowed)
	resp, err := p.protocolClient(ctx, WireResponses).Responses.New(ctx, params)
	if err != nil {
		return Response{}, wrapContextWindowError(fmt.Errorf("openai api error: %w", surfaceAPIError(err)))
	}
	return responseFromResponses(resp)
}

// responseFromResponses maps a completed Responses API response to the
// neutral Response.
func responseFromResponses(resp *responses.Response) (Response, error) {
	if resp == nil {
		return Response{}, fmt.Errorf("no response returned")
	}
	if resp.Status == responses.ResponseStatusFailed {
		msg := strings.TrimSpace(resp.Error.Message)
		if msg == "" {
			msg = "response failed"
		}
		return Response{}, fmt.Errorf("responses api: %s", msg)
	}
	out := Response{Model: string(resp.Model), Usage: usageFromResponses(resp.Usage)}
	var reasoning []string
	for i := range resp.Output {
		item := resp.Output[i]
		switch item.Type {
		case "message":
			msg := item.AsMessage()
			for _, part := range msg.Content {
				switch part.Type {
				case "output_text":
					out.Content += part.Text
				case "refusal":
					out.Refusal += part.Refusal
				}
			}
		case "reasoning":
			r := item.AsReasoning()
			for _, s := range r.Summary {
				reasoning = append(reasoning, s.Text)
			}
			if raw, err := json.Marshal(r); err == nil {
				out.WireItems = appendWireItem(out.WireItems, raw)
			}
		case "function_call":
			fc := item.AsFunctionCall()
			args, argsErr := parseToolCallArgs(fc.Arguments)
			errStr := ""
			if argsErr != nil {
				args = map[string]any{}
				errStr = argsErr.Error()
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				Index:     len(out.ToolCalls),
				ID:        fc.CallID,
				Name:      fc.Name,
				Args:      args,
				ArgsStr:   fc.Arguments,
				ArgsError: errStr,
			})
		}
	}
	out.Reasoning = strings.Join(reasoning, "\n\n")
	return out, nil
}

func usageFromResponses(u responses.ResponseUsage) *Usage {
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.TotalTokens == 0 && u.InputTokensDetails.CachedTokens == 0 {
		return nil
	}
	return &Usage{
		PromptTokens:     int(u.InputTokens),
		CompletionTokens: int(u.OutputTokens),
		TotalTokens:      int(u.TotalTokens),
		CachedTokens:     int(u.InputTokensDetails.CachedTokens),
	}
}

// appendWireItem appends one raw provider item under the Responses key.
func appendWireItem(items map[string][]json.RawMessage, raw json.RawMessage) map[string][]json.RawMessage {
	if items == nil {
		items = make(map[string][]json.RawMessage, 1)
	}
	items[wireItemsResponsesKey] = append(items[wireItemsResponsesKey], raw)
	return items
}

// responsesCall accumulates one streamed function call.
type responsesCall struct {
	index   int
	id      string
	name    string
	args    strings.Builder
	started bool
}

// responsesAccumulator accumulates Responses stream events into the neutral
// StreamResult, mirroring the chat accumulator's contract (content/reasoning/
// refusal kept separate, tool calls assembled from deltas, text-format
// recovery when the provider never emitted structured calls).
type responsesAccumulator struct {
	content   strings.Builder
	reasoning strings.Builder
	refusal   strings.Builder
	// reasoningSource dedupes providers that emit both summary and full
	// reasoning text for the same item: the first source wins.
	reasoningSource string
	calls           map[int]*responsesCall
	order           []int
	wireItems       map[string][]json.RawMessage
	wireIDs         map[string]bool
	model           string
	usage           *Usage
	finish          string
	streamErr       error
	// failed marks a response.failed / error event: a mid-stream provider
	// failure that is worth the recovery ladder (parity with chat's
	// mid-stream SSE error frames, which surface as stream errors).
	failed bool
	done   bool
}

func newResponsesAccumulator() *responsesAccumulator {
	return &responsesAccumulator{calls: make(map[int]*responsesCall, 4)}
}

func (a *responsesAccumulator) renderedState() renderedState {
	return renderedState{
		content:   a.content.String(),
		reasoning: a.reasoning.String(),
		refusal:   a.refusal.String(),
		toolCalls: len(a.order),
		model:     a.model,
	}
}

// call returns (creating if needed) the accumulator for one output index.
func (a *responsesAccumulator) call(index int) *responsesCall {
	c := a.calls[index]
	if c == nil {
		c = &responsesCall{index: index}
		a.calls[index] = c
		a.order = append(a.order, index)
	}
	return c
}

func emitResponsesCallStart(c *responsesCall, h *StreamHandlers) {
	if c.started || c.name == "" || h.OnToolCallStart == nil {
		return
	}
	c.started = true
	h.OnToolCallStart(c.index, c.id, c.name)
}

func emitResponsesArgsDelta(c *responsesCall, delta string, h *StreamHandlers) {
	if delta == "" || h.OnToolCallArgsDelta == nil {
		return
	}
	h.OnToolCallArgsDelta(c.index, c.id, c.name, delta)
}

// processEvent folds one stream event into the accumulator. It returns true
// when the stream is terminal (completed/incomplete/failed/error).
func (a *responsesAccumulator) processEvent(ev responses.ResponseStreamEventUnion, h *StreamHandlers) bool {
	switch ev.Type {
	case "response.output_item.added":
		item := ev.AsResponseOutputItemAdded()
		if item.Item.Type == "function_call" {
			fc := item.Item.AsFunctionCall()
			c := a.call(int(item.OutputIndex))
			if fc.ID != "" {
				c.id = fc.ID
			}
			if fc.CallID != "" {
				c.id = fc.CallID
			}
			if fc.Name != "" {
				c.name = fc.Name
			}
			emitResponsesCallStart(c, h)
		}
	case "response.function_call_arguments.delta":
		d := ev.AsResponseFunctionCallArgumentsDelta()
		c := a.call(int(d.OutputIndex))
		if c.id == "" {
			c.id = d.ItemID
		}
		emitResponsesCallStart(c, h)
		c.args.WriteString(d.Delta)
		emitResponsesArgsDelta(c, d.Delta, h)
	case "response.function_call_arguments.done":
		d := ev.AsResponseFunctionCallArgumentsDone()
		c := a.call(int(d.OutputIndex))
		if c.id == "" {
			c.id = d.ItemID
		}
		if d.Arguments != "" {
			// Authoritative full arguments blob: providers may stream deltas
			// and then re-send the complete JSON here.
			if c.args.Len() == 0 {
				c.args.WriteString(d.Arguments)
				emitResponsesCallStart(c, h)
				emitResponsesArgsDelta(c, d.Arguments, h)
			}
		}
	case "response.output_item.done":
		item := ev.AsResponseOutputItemDone()
		switch item.Item.Type {
		case "function_call":
			fc := item.Item.AsFunctionCall()
			c := a.call(int(item.OutputIndex))
			if fc.ID != "" {
				c.id = fc.ID
			}
			if fc.CallID != "" {
				c.id = fc.CallID
			}
			if fc.Name != "" {
				c.name = fc.Name
			}
			emitResponsesCallStart(c, h)
			if c.args.Len() == 0 && fc.Arguments != "" {
				c.args.WriteString(fc.Arguments)
				emitResponsesArgsDelta(c, fc.Arguments, h)
			}
		case "reasoning":
			r := item.Item.AsReasoning()
			a.captureReasoning(r)
			// Some gateways only deliver the reasoning text in the final
			// item; fill the display buffer when no deltas arrived.
			if a.reasoning.Len() == 0 {
				var parts []string
				for _, s := range r.Summary {
					if s.Text != "" {
						parts = append(parts, s.Text)
					}
				}
				for _, c := range r.Content {
					if c.Text != "" {
						parts = append(parts, c.Text)
					}
				}
				if text := strings.Join(parts, "\n\n"); text != "" {
					a.reasoning.WriteString(text)
					h.OnThinkingToken(text)
				}
			}
		case "message":
			msg := item.Item.AsMessage()
			if a.content.Len() == 0 {
				var text strings.Builder
				for _, part := range msg.Content {
					if part.Type == "output_text" {
						text.WriteString(part.Text)
					}
				}
				if text.Len() > 0 {
					a.content.WriteString(text.String())
					h.OnToken(text.String())
				}
			}
		}
	case "response.output_text.delta":
		d := ev.AsResponseOutputTextDelta()
		a.content.WriteString(d.Delta)
		h.OnToken(d.Delta)
	case "response.refusal.delta":
		d := ev.AsResponseRefusalDelta()
		a.refusal.WriteString(d.Delta)
	case "response.reasoning_summary_text.delta":
		d := ev.AsResponseReasoningSummaryTextDelta()
		if a.reasoningSource == "" || a.reasoningSource == "summary" {
			a.reasoningSource = "summary"
			a.reasoning.WriteString(d.Delta)
			h.OnThinkingToken(d.Delta)
		}
	case "response.reasoning_text.delta":
		d := ev.AsResponseReasoningTextDelta()
		if a.reasoningSource == "" || a.reasoningSource == "summary" {
			a.reasoningSource = "summary"
			a.reasoning.WriteString(d.Delta)
			h.OnThinkingToken(d.Delta)
		}
	case "response.completed":
		r := ev.AsResponseCompleted()
		a.finishResponse(r.Response, h)
		a.finish = "stop"
		a.done = true
		return true
	case "response.incomplete":
		r := ev.AsResponseIncomplete()
		a.finishResponse(r.Response, h)
		a.finish = "length"
		a.done = true
		return true
	case "response.failed":
		r := ev.AsResponseFailed()
		a.finishResponse(r.Response, h)
		msg := strings.TrimSpace(r.Response.Error.Message)
		if msg == "" {
			msg = "response failed"
		}
		a.streamErr = fmt.Errorf("responses api: %s", msg)
		a.failed = true
		a.done = true
		return true
	case "error":
		e := ev.AsError()
		msg := strings.TrimSpace(e.Message)
		if msg == "" {
			msg = "stream error"
		}
		a.streamErr = fmt.Errorf("responses api: %s", msg)
		a.failed = true
		a.done = true
		return true
	}
	return false
}

// captureReasoning stores one reasoning item for round-trip replay, deduping
// by item ID (the same item may be reported by output_item.done and again in
// the terminal response output).
func (a *responsesAccumulator) captureReasoning(r responses.ResponseReasoningItem) {
	if r.ID != "" {
		if a.wireIDs == nil {
			a.wireIDs = make(map[string]bool, 2)
		}
		if a.wireIDs[r.ID] {
			return
		}
		a.wireIDs[r.ID] = true
	}
	if raw, err := json.Marshal(r); err == nil {
		a.wireItems = appendWireItem(a.wireItems, raw)
	}
}

// nextFreeIndex returns the first call index not in use, for function calls
// that only appear in the terminal output (never streamed as deltas).
func (a *responsesAccumulator) nextFreeIndex() int {
	for i := 0; ; i++ {
		if _, ok := a.calls[i]; !ok {
			return i
		}
	}
}

// finishResponse captures the terminal response's model/usage/output. The
// output is authoritative for tool-call arguments and reasoning items that a
// gateway did not stream.
func (a *responsesAccumulator) finishResponse(resp responses.Response, h *StreamHandlers) {
	if resp.Model != "" {
		a.model = string(resp.Model)
	}
	if u := usageFromResponses(resp.Usage); u != nil {
		a.usage = u
	}
	for i := range resp.Output {
		item := resp.Output[i]
		switch item.Type {
		case "reasoning":
			r := item.AsReasoning()
			a.captureReasoning(r)
			if a.reasoning.Len() == 0 {
				// Terminal-only gateway: the reasoning never streamed as
				// deltas, so surface it from the completed output.
				var parts []string
				for _, s := range r.Summary {
					if s.Text != "" {
						parts = append(parts, s.Text)
					}
				}
				for _, c := range r.Content {
					if c.Text != "" {
						parts = append(parts, c.Text)
					}
				}
				if text := strings.Join(parts, "\n\n"); text != "" {
					a.reasoning.WriteString(text)
					h.OnThinkingToken(text)
				}
			}
		case "message":
			// Terminal-only gateways never stream output_text deltas: take
			// the message text (and refusal) from the completed output.
			msg := item.AsMessage()
			for _, part := range msg.Content {
				switch part.Type {
				case "output_text":
					if a.content.Len() == 0 && part.Text != "" {
						a.content.WriteString(part.Text)
						h.OnToken(part.Text)
					}
				case "refusal":
					if a.refusal.Len() == 0 {
						a.refusal.WriteString(part.Refusal)
					}
				}
			}
		case "function_call":
			fc := item.AsFunctionCall()
			index := -1
			for idx, c := range a.calls {
				if c.id == fc.CallID || (fc.ID != "" && c.id == fc.ID) {
					index = idx
					break
				}
			}
			if index < 0 {
				index = a.nextFreeIndex()
			}
			c := a.call(index)
			if fc.CallID != "" {
				c.id = fc.CallID
			}
			if fc.Name != "" {
				c.name = fc.Name
			}
			// The terminal output carries the authoritative arguments blob.
			// Prefer it when nothing was streamed or the streamed copy is not
			// complete JSON (a truncated/duplicated delta stream).
			if fc.Arguments != "" && (c.args.Len() == 0 || !toolArgsFullyReceived(c.args.String())) {
				c.args.Reset()
				c.args.WriteString(fc.Arguments)
			}
		}
	}
}

func (a *responsesAccumulator) budgetAttempt() streamAttempt {
	rendered := a.renderedState()
	res, err := a.buildResult()
	if err != nil || res == nil {
		res = &StreamResult{FinishReason: "budget"}
	}
	res.BudgetStop = true
	if res.FinishReason == "" {
		res.FinishReason = "budget"
	}
	return streamAttempt{result: res, rendered: rendered}
}

func (a *responsesAccumulator) buildResult() (*StreamResult, error) {
	if a.streamErr != nil {
		return nil, a.streamErr
	}
	var toolCalls []ToolCall
	// Deterministic order: output order, not map iteration.
	for _, index := range a.order {
		c := a.calls[index]
		if c == nil || c.name == "" {
			continue
		}
		argsStr := c.args.String()
		args := map[string]any{}
		argsErr := ""
		if strings.TrimSpace(argsStr) != "" {
			parsed, parseErr := parseToolCallArgs(argsStr)
			if parseErr != nil {
				argsErr = parseErr.Error()
			} else {
				args = parsed
			}
		}
		toolCalls = append(toolCalls, ToolCall{
			Index:     c.index,
			ID:        c.id,
			Name:      c.name,
			Args:      args,
			ArgsStr:   argsStr,
			ArgsError: argsErr,
		})
	}
	content := a.content.String()
	if len(toolCalls) == 0 && (a.reasoning.Len() > 0 || content != "") {
		// Same text-format recovery as the chat adapter: a provider that
		// never emitted structured calls may have written them inline.
		contentCalls := extractToolCallsFromText(content)
		reasoningCalls := extractToolCallsFromTextMode(a.reasoning.String(), false)
		extracted := append(contentCalls, reasoningCalls...)
		if len(extracted) > 0 {
			renumberExtractedToolCalls(extracted)
			toolCalls = extracted
		}
	}
	if !a.done && content == "" && a.refusal.Len() == 0 && a.reasoning.Len() == 0 && len(toolCalls) == 0 {
		return nil, fmt.Errorf("stream ended without a terminal response event")
	}
	finish := a.finish
	if finish == "" {
		if len(toolCalls) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	} else if finish == "stop" && len(toolCalls) > 0 {
		finish = "tool_calls"
	}
	return &StreamResult{
		Content:      content,
		Reasoning:    a.reasoning.String(),
		Refusal:      a.refusal.String(),
		ToolCalls:    toolCalls,
		Usage:        a.usage,
		Model:        a.model,
		FinishReason: finish,
		WireItems:    a.wireItems,
	}, nil
}
