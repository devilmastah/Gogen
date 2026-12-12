package llm

import (
	"path/filepath"
	"testing"

	"gogen/internal/config"
	"gogen/internal/modelinfo"
)

// protocolProvider builds a provider with one registered profile, no
// models.dev resolver (the registry hint is not exercised here; see
// wire_test.go for the pure precedence table).
func protocolProvider(api WireProtocol, overrides map[string]config.ModelOverride, baseURL string) *OpenAIProvider {
	return &OpenAIProvider{
		modelWire: map[ModelRef]WireProtocol{},
		profiles: []*providerProfile{{
			name:           "p",
			baseURL:        baseURL,
			api:            api,
			modelOverrides: overrides,
		}},
	}
}

func TestProtocolForPrecedence(t *testing.T) {
	t.Parallel()
	ref := ModelRef{Profile: "p", ID: "m"}

	t.Run("per-model override wins over profile api", func(t *testing.T) {
		t.Parallel()
		p := protocolProvider(WireMessages, map[string]config.ModelOverride{
			"m": {API: "generate-content"},
		}, "https://x/v1")
		if got := p.protocolFor(ref); got != WireGenerateContent {
			t.Fatalf("protocolFor = %q, want %q", got, WireGenerateContent)
		}
	})

	t.Run("profile api wins over catalog hint", func(t *testing.T) {
		t.Parallel()
		p := protocolProvider(WireMessages, nil, "https://x/v1")
		p.modelWire[ModelRef{Profile: "p", ID: "m"}] = WireResponses
		if got := p.protocolFor(ref); got != WireMessages {
			t.Fatalf("protocolFor = %q, want %q", got, WireMessages)
		}
	})

	t.Run("catalog hint applies when profile is auto", func(t *testing.T) {
		t.Parallel()
		p := protocolProvider("", nil, "https://x/v1")
		p.modelWire[ModelRef{Profile: "p", ID: "m"}] = WireResponses
		if got := p.protocolFor(ref); got != WireResponses {
			t.Fatalf("protocolFor = %q, want %q", got, WireResponses)
		}
	})

	t.Run("host heuristic applies when nothing is pinned", func(t *testing.T) {
		t.Parallel()
		p := protocolProvider("", nil, "https://api.anthropic.com/v1")
		if got := p.protocolFor(ref); got != WireMessages {
			t.Fatalf("protocolFor = %q, want %q", got, WireMessages)
		}
	})

	t.Run("defaults to chat completions", func(t *testing.T) {
		t.Parallel()
		p := protocolProvider("", nil, "http://127.0.0.1:8080/v1")
		if got := p.protocolFor(ref); got != WireChatCompletions {
			t.Fatalf("protocolFor = %q, want %q", got, WireChatCompletions)
		}
	})

	t.Run("bare-ID ref normalizes onto the default profile", func(t *testing.T) {
		t.Parallel()
		p := &OpenAIProvider{modelWire: map[ModelRef]WireProtocol{}}
		p.profiles = []*providerProfile{{name: DefaultProfileName, baseURL: "https://x/v1"}}
		if got := p.protocolFor(ModelRef{ID: "m"}); got != WireChatCompletions {
			t.Fatalf("protocolFor = %q, want %q", got, WireChatCompletions)
		}
	})
}

// TestConfigOverrideBaseURLAppliesToLookup pins that a per-model endpoint pin
// also steers the endpoint-derived lookups (models.dev, /props): a model sent
// to a different host must not resolve against the profile's host.
func TestConfigOverrideBaseURLAppliesToLookup(t *testing.T) {
	t.Parallel()
	p := protocolProvider("", map[string]config.ModelOverride{
		"m": {BaseURL: "https://api.anthropic.com/v1"},
	}, "https://x/v1")
	p.modelsMu.Lock()
	got := p.ownedBaseURLLocked(ModelRef{Profile: "p", ID: "m"})
	p.modelsMu.Unlock()
	if got != "https://api.anthropic.com/v1" {
		t.Fatalf("ownedBaseURLLocked = %q, want the per-model override", got)
	}
}

// TestProtocolForUsesRegistryHintAcrossEndpointSpellings pins the models.dev
// fallback: the registry lists the OpenCode endpoint under its
// /inference/openai/v1 spelling while the profile/wire base URL is
// /inference/v1, so the hint lookup must walk the same spelling list the
// context-limit lookup uses. A registry-known, chat-capable model must keep
// chat (auto-detection never moves a working model off it).
func TestProtocolForUsesRegistryHintAcrossEndpointSpellings(t *testing.T) {
	t.Parallel()
	cache := filepath.Join(t.TempDir(), "models.json")
	writeModelsDevRegistry(t, cache, map[string]any{
		"opencode": map[string]any{
			"id":  "opencode",
			"api": "https://opencode.ai/inference/openai/v1",
			"models": map[string]any{
				"responses-only": map[string]any{
					"id":  "responses-only",
					"api": map[string]any{"responses": map[string]any{"base_url": "https://opencode.ai/inference/openai/v1"}},
				},
				"chat-model": map[string]any{
					"id":  "chat-model",
					"api": map[string]any{"chat-completions": map[string]any{"base_url": "https://opencode.ai/inference/openai/v1"}},
				},
			},
		},
	})
	p := &OpenAIProvider{
		modelWire: map[ModelRef]WireProtocol{},
		profiles:  []*providerProfile{{name: DefaultProfileName, baseURL: "https://opencode.ai/inference/v1"}},
		modelInfo: modelinfo.NewResolver(cache),
	}
	if got := p.protocolFor(ModelRef{ID: "responses-only"}); got != WireResponses {
		t.Fatalf("responses-only model = %q, want responses", got)
	}
	// A known chat-capable registry entry is authoritative: keep chat.
	if got := p.protocolFor(ModelRef{ID: "chat-model"}); got != WireChatCompletions {
		t.Fatalf("chat-capable model = %q, want chat-completions", got)
	}
}
