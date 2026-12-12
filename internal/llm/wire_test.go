package llm

import (
	"testing"

	"gogen/internal/config"

	"github.com/openai/openai-go/v3"
)

func TestParseWireProtocol(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want WireProtocol
		ok   bool
	}{
		{"", "", false},
		{"auto", "", false},
		{"AUTO", "", false},
		{"chat-completions", WireChatCompletions, true},
		{"chat", WireChatCompletions, true},
		{" chat_completions ", WireChatCompletions, true},
		{"responses", WireResponses, true},
		{"openai-responses", WireResponses, true},
		{"messages", WireMessages, true},
		{"anthropic", WireMessages, true},
		{"generate-content", WireGenerateContent, true},
		{"gemini", WireGenerateContent, true},
		{"bogus", "", false},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, ok := ParseWireProtocol(tt.in)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("ParseWireProtocol(%q) = (%q, %v), want (%q, %v)", tt.in, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestCatalogWireHint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want WireProtocol
	}{
		{
			name: "no api field",
			raw:  `{"id":"gpt-4o","object":"model"}`,
			want: "",
		},
		{
			name: "single responses declaration",
			raw:  `{"id":"subq-savant-1.4-free","api":{"responses":{"base_url":"https://opencode.ai/inference/openai/v1"}}}`,
			want: WireResponses,
		},
		{
			name: "recommended wins over listed order",
			raw: `{"id":"m","api":{"chat-completions":{},"responses":{}},
			       "recommended_api":"responses"}`,
			want: WireResponses,
		},
		{
			name: "recommended not listed falls back to preference",
			raw: `{"id":"m","api":{"messages":{},"chat-completions":{}},
			       "recommended_api":"responses"}`,
			want: WireChatCompletions,
		},
		{
			name: "only unsupported protocols",
			raw:  `{"id":"m","api":{"embeddings":{}}}`,
			want: "",
		},
		{
			name: "bare string form",
			raw:  `{"id":"m","api":"responses"}`,
			want: WireResponses,
		},
		{
			name: "empty raw",
			raw:  "",
			want: "",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := catalogWireHint(tt.raw); got != tt.want {
				t.Fatalf("catalogWireHint = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHeuristicProtocol(t *testing.T) {
	t.Parallel()
	tests := []struct {
		baseURL string
		want    WireProtocol
	}{
		{"https://api.anthropic.com/v1", WireMessages},
		{"https://API.ANTHROPIC.COM", WireMessages},
		{"https://generativelanguage.googleapis.com/v1beta", WireGenerateContent},
		{"https://aiplatform.googleapis.com/v1", WireGenerateContent},
		{"https://api.openai.com/v1", ""},
		{"https://opencode.ai/inference/v1", ""},
		{"https://openrouter.ai/api/v1", ""},
		{"http://127.0.0.1:8080/v1", ""},
		{"", ""},
		{"not-a-url", ""},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.baseURL, func(t *testing.T) {
			t.Parallel()
			if got := heuristicProtocol(tt.baseURL); got != tt.want {
				t.Fatalf("heuristicProtocol(%q) = %q, want %q", tt.baseURL, got, tt.want)
			}
		})
	}
}

func TestResolveProtocolPrecedence(t *testing.T) {
	t.Parallel()
	const anthropic = "https://api.anthropic.com/v1"
	tests := []struct {
		name        string
		override    string
		api         string
		catalogHint string
		registry    string
		baseURL     string
		want        WireProtocol
	}{
		{"override wins over everything", "messages", "chat-completions", "responses", "generate-content", anthropic, WireMessages},
		{"profile api wins over hints", "", "responses", "chat-completions", "messages", anthropic, WireResponses},
		{"catalog hint wins over registry", "", "auto", "messages", "responses", "https://x/v1", WireMessages},
		{"registry hint wins over heuristic", "", "", "", "generate-content", anthropic, WireGenerateContent},
		{"heuristic wins over default", "", "", "", "", anthropic, WireMessages},
		{"unknown values are skipped", "bogus", "bogus", "bogus", "", "https://x/v1", WireChatCompletions},
		{"default is chat completions", "", "auto", "", "", "", WireChatCompletions},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := resolveProtocol(tt.override, tt.api, tt.catalogHint, tt.registry, tt.baseURL)
			if got != tt.want {
				t.Fatalf("resolveProtocol = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestOpenCodeProtocolBase pins the OpenCode gateway's per-protocol endpoint
// families: the chat wire base (/inference/v1, /zen/go/v1, …) is NOT where
// Responses/Messages/Gemini live.
func TestOpenCodeProtocolBase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		base     string
		protocol WireProtocol
		want     string
		ok       bool
	}{
		{"https://opencode.ai/inference/v1", WireResponses, "https://opencode.ai/inference/openai/v1", true},
		{"https://opencode.ai/zen/v1/", WireResponses, "https://opencode.ai/inference/openai/v1", true},
		{"https://opencode.ai/inference/openai/v1", WireResponses, "https://opencode.ai/inference/openai/v1", true},
		{"https://opencode.ai/inference/v1", WireMessages, "https://opencode.ai/inference/anthropic/v1", true},
		{"https://opencode.ai/inference/v1", WireGenerateContent, "https://opencode.ai/inference/google/v1beta", true},
		{"https://opencode.ai/inference/go/v1", WireResponses, "https://opencode.ai/inference/go/openai/v1", true},
		{"https://opencode.ai/inference/go/openai/v1", WireMessages, "https://opencode.ai/inference/go/anthropic/v1", true},
		{"https://opencode.ai/zen/go/v1", WireGenerateContent, "https://opencode.ai/inference/go/google/v1beta", true},
		{"https://api.openai.com/v1", WireResponses, "https://api.openai.com/v1", false},
		{"https://api.anthropic.com", WireMessages, "https://api.anthropic.com", false},
		{"", WireResponses, "", false},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.base+"|"+string(tt.protocol), func(t *testing.T) {
			t.Parallel()
			got, ok := openCodeProtocolBase(tt.base, tt.protocol)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("openCodeProtocolBase(%q, %q) = (%q, %v), want (%q, %v)", tt.base, tt.protocol, got, ok, tt.want, tt.ok)
			}
		})
	}
}

// TestWireBaseURLPicksRoutedTwin pins that the protocol endpoint follows the
// twin routing decision (Go over Zen), including when the profile is on a
// legacy spelling.
func TestWireBaseURLPicksRoutedTwin(t *testing.T) {
	t.Parallel()
	zen, goClient := openai.NewClient(), openai.NewClient()
	ref := ModelRef{Profile: DefaultProfileName, ID: "subq"}
	p := &OpenAIProvider{
		model: "subq",
		profiles: []*providerProfile{{
			name:      DefaultProfileName,
			baseURL:   openCodeZenBaseURL,
			zenStream: &zen,
			goStream:  &goClient,
		}},
		modelClient: map[ModelRef]*openai.Client{ref: &goClient},
	}
	if got := p.wireBaseURL(WireResponses); got != "https://opencode.ai/inference/go/openai/v1" {
		t.Fatalf("go-routed responses base = %q", got)
	}
	p.modelClient[ref] = &zen
	if got := p.wireBaseURL(WireMessages); got != "https://opencode.ai/inference/anthropic/v1" {
		t.Fatalf("zen-routed messages base = %q", got)
	}
	// A per-model endpoint override wins over every derivation.
	p.profiles[0].modelOverrides = map[string]config.ModelOverride{"subq": {BaseURL: "https://custom.example/v1"}}
	if got := p.wireBaseURL(WireResponses); got != "https://custom.example/v1" {
		t.Fatalf("override base = %q", got)
	}
}
