package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"
)

// responsesSSEServer serves one fixed SSE body for every /responses POST and
// records the request bodies it received.
func responsesSSEServer(t *testing.T, sse string) (*httptest.Server, *[]string) {
	t.Helper()
	var bodies []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	t.Cleanup(srv.Close)
	return srv, &bodies
}

func responsesProvider(t *testing.T, srv *httptest.Server) *OpenAIProvider {
	t.Helper()
	p := newTestOpenAIProvider(srv)
	p.profiles[0].api = WireResponses
	return p
}

// TestResponsesStreamTextReasoningUsage pins the basic streaming contract:
// text and reasoning arrive live, usage and the reported model land in the
// result, and the reasoning item is captured for round-trip replay.
func TestResponsesStreamTextReasoningUsage(t *testing.T) {
	t.Parallel()
	const sse = `data: {"type":"response.created","response":{"id":"r1","model":"gpt-test","status":"in_progress"}}

data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}

data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"think"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"think"}],"encrypted_content":"enc"}}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"hello "}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"world"}

data: {"type":"response.completed","response":{"id":"r1","model":"gpt-test","status":"completed","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":4}},"output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello world"}]}]}}

`
	srv, _ := responsesSSEServer(t, sse)
	p := responsesProvider(t, srv)

	var content, reasoning strings.Builder
	res, err := p.GenerateResponseStream(context.Background(),
		[]Message{{Role: "user", Content: "hi"}}, nil, nil, &StreamHandlers{
			OnToken:         func(tok string) { content.WriteString(tok) },
			OnThinkingToken: func(tok string) { reasoning.WriteString(tok) },
		})
	if err != nil {
		t.Fatalf("GenerateResponseStream: %v", err)
	}
	if res.Content != "hello world" {
		t.Fatalf("content = %q", res.Content)
	}
	if content.String() != "hello world" {
		t.Fatalf("streamed content = %q", content.String())
	}
	if res.Reasoning != "think" || reasoning.String() != "think" {
		t.Fatalf("reasoning = %q, streamed %q", res.Reasoning, reasoning.String())
	}
	if res.Model != "gpt-test" {
		t.Fatalf("model = %q", res.Model)
	}
	if res.Usage == nil || res.Usage.PromptTokens != 10 || res.Usage.CompletionTokens != 5 || res.Usage.CachedTokens != 4 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if res.FinishReason != "stop" {
		t.Fatalf("finish = %q, want stop", res.FinishReason)
	}
	items := res.WireItems[wireItemsResponsesKey]
	if len(items) != 1 || !strings.Contains(string(items[0]), `"encrypted_content":"enc"`) {
		t.Fatalf("wire items = %v", items)
	}
}

// TestResponsesStreamToolCalls pins function-call assembly and UI callbacks.
func TestResponsesStreamToolCalls(t *testing.T) {
	t.Parallel()
	const sse = `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read_file","arguments":""}}

data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"path\":"}

data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"\"a.go\"}"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"a.go\"}"}}

data: {"type":"response.completed","response":{"id":"r1","model":"gpt-test","status":"completed","output":[]}}

`
	srv, _ := responsesSSEServer(t, sse)
	p := responsesProvider(t, srv)

	var starts []string
	var argDeltas []string
	res, err := p.GenerateResponseStream(context.Background(),
		[]Message{{Role: "user", Content: "read a.go"}}, nil, nil, &StreamHandlers{
			OnToolCallStart: func(index int, id, name string) {
				starts = append(starts, fmt.Sprintf("%d:%s:%s", index, id, name))
			},
			OnToolCallArgsDelta: func(index int, id, name, delta string) {
				argDeltas = append(argDeltas, delta)
			},
		})
	if err != nil {
		t.Fatalf("GenerateResponseStream: %v", err)
	}
	if len(res.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
	tc := res.ToolCalls[0]
	if tc.ID != "call_1" || tc.Name != "read_file" || tc.ArgsStr != `{"path":"a.go"}` {
		t.Fatalf("tool call = %+v", tc)
	}
	if tc.Args["path"] != "a.go" {
		t.Fatalf("args = %+v", tc.Args)
	}
	if len(starts) != 1 || starts[0] != "0:call_1:read_file" {
		t.Fatalf("starts = %v", starts)
	}
	if strings.Join(argDeltas, "") != `{"path":"a.go"}` {
		t.Fatalf("args deltas = %v", argDeltas)
	}
	if res.FinishReason != "tool_calls" {
		t.Fatalf("finish = %q, want tool_calls", res.FinishReason)
	}
}

// TestResponsesStreamRefusal pins that refusals stay separate from content.
func TestResponsesStreamRefusal(t *testing.T) {
	t.Parallel()
	const sse = `data: {"type":"response.refusal.delta","item_id":"m1","output_index":0,"content_index":0,"delta":"cannot help"}

data: {"type":"response.completed","response":{"id":"r1","model":"gpt-test","status":"completed","output":[]}}

`
	srv, _ := responsesSSEServer(t, sse)
	p := responsesProvider(t, srv)
	res, err := p.GenerateResponseStream(context.Background(),
		[]Message{{Role: "user", Content: "hi"}}, nil, nil, &StreamHandlers{})
	if err != nil {
		t.Fatalf("GenerateResponseStream: %v", err)
	}
	if res.Content != "" || res.Refusal != "cannot help" {
		t.Fatalf("content=%q refusal=%q", res.Content, res.Refusal)
	}
}

// TestResponsesStreamFallsBackToNonStreaming pins the shared recovery ladder
// for the Responses dialect: two failed streaming attempts fall back to a
// non-streaming POST of the same round.
func TestResponsesStreamFallsBackToNonStreaming(t *testing.T) {
	t.Setenv("GOGEN_STREAM_RETRY_BACKOFF", "0")
	var streamRequests, nonStreamRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(b, "stream").Bool() {
			streamRequests.Add(1)
			w.Header().Set("x-should-retry", "false")
			http.Error(w, "upstream down", http.StatusInternalServerError)
			return
		}
		nonStreamRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"r1","model":"gpt-test","status":"completed",
		  "output":[{"type":"message","id":"m1","role":"assistant","status":"completed",
		             "content":[{"type":"output_text","text":"recovered"}]}],
		  "usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)
	}))
	defer srv.Close()
	p := responsesProvider(t, srv)

	res, err := p.GenerateResponseStream(context.Background(),
		[]Message{{Role: "user", Content: "hi"}}, nil, nil, &StreamHandlers{})
	if err != nil {
		t.Fatalf("GenerateResponseStream: %v", err)
	}
	if res.Content != "recovered" {
		t.Fatalf("content = %q", res.Content)
	}
	if streamRequests.Load() != 2 {
		t.Fatalf("stream requests = %d, want 2 (initial + retry)", streamRequests.Load())
	}
	if nonStreamRequests.Load() != 1 {
		t.Fatalf("non-stream requests = %d, want 1", nonStreamRequests.Load())
	}
}

// TestResponsesRequestShape pins the request conversion: system messages →
// instructions, assistant tool calls → function_call items, tool results →
// function_call_output items, tools, reasoning effort, and reasoning-item
// echo from Message.WireItems.
func TestResponsesRequestShape(t *testing.T) {
	t.Parallel()
	const sse = `data: {"type":"response.completed","response":{"id":"r1","model":"gpt-test","status":"completed","output":[]}}

`
	srv, bodies := responsesSSEServer(t, sse)
	p := responsesProvider(t, srv)
	p.modelsMu.Lock()
	p.thinkingLevel = "high"
	p.modelsMu.Unlock()

	rawItem := []byte(`{"type":"reasoning","id":"rs_9","summary":[{"type":"summary_text","text":"old"}]}`)
	messages := []Message{
		{Role: "system", Content: "be helpful"},
		{Role: "user", Content: "question"},
		{Role: "assistant", Content: "answer", Reasoning: "old thinking", WireItems: map[string][]json.RawMessage{
			wireItemsResponsesKey: {rawItem},
		}, ToolCalls: []ToolCall{{ID: "call_1", Name: "read_file", ArgsStr: `{"path":"a.go"}`}}},
		{Role: "tool", ToolCallID: "call_1", Content: "file body"},
	}
	tools := []Tool{{Type: "function", Name: "read_file", Description: "read", Parameters: map[string]any{"type": "object"}}}

	if _, err := p.GenerateResponseStream(context.Background(), messages, nil, tools, &StreamHandlers{}); err != nil {
		t.Fatalf("GenerateResponseStream: %v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("requests = %d", len(*bodies))
	}
	body := (*bodies)[0]
	if got := gjson.Get(body, "instructions").String(); got != "be helpful" {
		t.Fatalf("instructions = %q", got)
	}
	if got := gjson.Get(body, "model").String(); got != "test-model" {
		t.Fatalf("model = %q", got)
	}
	if got := gjson.Get(body, "reasoning.effort").String(); got != "high" {
		t.Fatalf("reasoning.effort = %q", got)
	}
	if got := gjson.Get(body, "tools.0.name").String(); got != "read_file" {
		t.Fatalf("tools = %s", gjson.Get(body, "tools").Raw)
	}
	// Input order: user, echoed reasoning item, assistant text,
	// function_call, function_call_output.
	if got := gjson.Get(body, "input.#").Int(); got != 5 {
		t.Fatalf("input item count = %d: %s", got, gjson.Get(body, "input").Raw)
	}
	if got := gjson.Get(body, "input.0.role").String(); got != "user" {
		t.Fatalf("input.0 = %s", gjson.Get(body, "input.0").Raw)
	}
	if got := gjson.Get(body, "input.1.type").String(); got != "reasoning" {
		t.Fatalf("input.1 = %s", gjson.Get(body, "input.1").Raw)
	}
	if got := gjson.Get(body, "input.2.role").String(); got != "assistant" {
		t.Fatalf("input.2 = %s", gjson.Get(body, "input.2").Raw)
	}
	if got := gjson.Get(body, "input.3.type").String(); got != "function_call" {
		t.Fatalf("input.3 = %s", gjson.Get(body, "input.3").Raw)
	}
	if got := gjson.Get(body, "input.4.type").String(); got != "function_call_output" {
		t.Fatalf("input.4 = %s", gjson.Get(body, "input.4").Raw)
	}
	if got := gjson.Get(body, "input.4.call_id").String(); got != "call_1" {
		t.Fatalf("call_id = %q", got)
	}
	if got := gjson.Get(body, "input.4.output").String(); got != "file body" {
		t.Fatalf("output = %q", got)
	}
}

// TestResponsesTerminalOnly pins the gateways that stream no deltas at all:
// text, reasoning and several function calls must still be recovered from the
// terminal response output, with distinct call indices.
func TestResponsesTerminalOnly(t *testing.T) {
	t.Parallel()
	const sse = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"model\":\"gpt-test\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"m1\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]},{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"why\"}],\"encrypted_content\":\"e\"},{\"type\":\"function_call\",\"id\":\"fc1\",\"call_id\":\"c1\",\"name\":\"first\",\"arguments\":\"{\\\"x\\\":1}\"},{\"type\":\"function_call\",\"id\":\"fc2\",\"call_id\":\"c2\",\"name\":\"second\",\"arguments\":\"{\\\"y\\\":2}\"}],\"usage\":{\"input_tokens\":1,\"output_tokens\":2,\"total_tokens\":3}}}\n\n"

	srv, _ := responsesSSEServer(t, sse)
	p := responsesProvider(t, srv)
	res, err := p.GenerateResponseStream(context.Background(),
		[]Message{{Role: "user", Content: "go"}}, nil, nil, &StreamHandlers{})
	if err != nil {
		t.Fatalf("GenerateResponseStream: %v", err)
	}
	if res.Content != "done" || res.Reasoning != "why" {
		t.Fatalf("content=%q reasoning=%q", res.Content, res.Reasoning)
	}
	if len(res.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
	if res.ToolCalls[0].Name != "first" || res.ToolCalls[0].Args["x"] != float64(1) {
		t.Fatalf("call 0 = %+v", res.ToolCalls[0])
	}
	if res.ToolCalls[1].Name != "second" || res.ToolCalls[1].Args["y"] != float64(2) {
		t.Fatalf("call 1 = %+v", res.ToolCalls[1])
	}
	if res.ToolCalls[0].Index == res.ToolCalls[1].Index {
		t.Fatalf("tool call indices collide: %+v", res.ToolCalls)
	}
	if len(res.WireItems[wireItemsResponsesKey]) != 1 {
		t.Fatalf("wire items = %v", res.WireItems)
	}
}

// TestResponsesReasoningEchoDisabled pins the configurable round-trip state:
// with reasoning echo off, captured wire items are not replayed.
func TestResponsesReasoningEchoDisabled(t *testing.T) {
	t.Setenv("GOGEN_REASONING_ECHO", "off")
	const sse = `data: {"type":"response.completed","response":{"id":"r1","model":"gpt-test","status":"completed","output":[]}}

`
	srv, bodies := responsesSSEServer(t, sse)
	p := responsesProvider(t, srv)
	rawItem := []byte(`{"type":"reasoning","id":"rs_9","summary":[]}`)
	messages := []Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", Content: "a", WireItems: map[string][]json.RawMessage{wireItemsResponsesKey: {rawItem}}},
		{Role: "user", Content: "q2"},
	}
	if _, err := p.GenerateResponseStream(context.Background(), messages, nil, nil, &StreamHandlers{}); err != nil {
		t.Fatalf("GenerateResponseStream: %v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("requests = %d", len(*bodies))
	}
	for _, item := range gjson.Get((*bodies)[0], "input").Array() {
		if item.Get("type").String() == "reasoning" {
			t.Fatalf("reasoning item replayed with echo off: %s", item.Raw)
		}
	}
}
