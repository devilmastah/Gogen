package llm

import (
	"net/url"
	"strings"

	"gogen/internal/config"

	"github.com/tidwall/gjson"
)

// WireProtocol identifies the wire dialect an endpoint speaks. Every dialect
// is served by one wire adapter (request construction + stream decoding);
// everything above that seam — the stream recovery ladder, tool-call
// assembly, usage accounting, error classification — is protocol-neutral, so
// features are implemented once instead of per dialect.
type WireProtocol string

const (
	// WireChatCompletions is the OpenAI chat completions API, the historical
	// (and still default) dialect.
	WireChatCompletions WireProtocol = "chat-completions"
	// WireResponses is the OpenAI Responses API.
	WireResponses WireProtocol = "responses"
	// WireMessages is the Anthropic Messages API.
	WireMessages WireProtocol = "messages"
	// WireGenerateContent is Google's generateContent/streamGenerateContent.
	WireGenerateContent WireProtocol = "generate-content"
)

// wirePreferenceOrder is the tie-breaker for catalog entries that advertise
// more than one dialect: chat completions first (the historically proven
// path), then the newer OpenAI dialect, then the other vendors. A model's
// "recommended_api" overrides this order when the catalog carries one.
var wirePreferenceOrder = []WireProtocol{
	WireChatCompletions,
	WireResponses,
	WireMessages,
	WireGenerateContent,
}

// ParseWireProtocol resolves a config-supplied dialect name. It accepts the
// canonical names plus the aliases users and providers actually write
// (normalized by config.NormalizeProviderAPI), and treats ""/"auto" as "not
// pinned" (ok=false). An unknown value also reports ok=false: a typo must
// not route a model to a dialect it cannot speak.
func ParseWireProtocol(s string) (WireProtocol, bool) {
	canonical, ok := config.NormalizeProviderAPI(s)
	if !ok || canonical == config.ProviderAPIAuto {
		return "", false
	}
	return WireProtocol(canonical), true
}

// catalogWireHint extracts the wire dialect a catalog entry declares for
// itself. OpenAI-compatible catalogs usually carry none; OpenCode's /models
// list (the models.dev v2 model shape) carries
//
//	{"api": {"responses": {...}, "chat-completions": {...}},
//	 "recommended_api": "responses"}
//
// The recommended dialect wins when it is also listed in the api map;
// otherwise the first supported dialect in wirePreferenceOrder is used.
// Returns "" when the entry declares nothing usable.
func catalogWireHint(rawJSON string) WireProtocol {
	if strings.TrimSpace(rawJSON) == "" {
		return ""
	}
	api := gjson.Get(rawJSON, "api")
	if !api.IsObject() {
		// Some catalogs spell it as a bare protocol string.
		if s := strings.TrimSpace(api.String()); s != "" {
			if p, ok := ParseWireProtocol(s); ok {
				return p
			}
		}
		return ""
	}
	listed := make(map[WireProtocol]struct{}, 4)
	api.ForEach(func(key, _ gjson.Result) bool {
		if p, ok := ParseWireProtocol(key.String()); ok {
			listed[p] = struct{}{}
		}
		return true
	})
	if len(listed) == 0 {
		return ""
	}
	if rec, ok := ParseWireProtocol(gjson.Get(rawJSON, "recommended_api").String()); ok {
		if _, present := listed[rec]; present {
			return rec
		}
	}
	for _, p := range wirePreferenceOrder {
		if _, present := listed[p]; present {
			return p
		}
	}
	return ""
}

// heuristicProtocol guesses the dialect of well-known direct endpoints when
// neither the profile nor the catalog pins one. Unknown hosts return "",
// meaning "fall back to chat completions" (the historical behavior), so a
// misdetection can never make an endpoint that works today stop working.
func heuristicProtocol(baseURL string) WireProtocol {
	host := strings.ToLower(hostOfURL(baseURL))
	switch {
	case host == "api.anthropic.com":
		return WireMessages
	case host == "generativelanguage.googleapis.com",
		host == "aiplatform.googleapis.com":
		return WireGenerateContent
	}
	return ""
}

// wireBaseURL resolves the endpoint a non-chat protocol is served from. Most
// providers use their profile base URL with the protocol's path appended, but
// the OpenCode gateway exposes each protocol family under its own base
// (/inference[/go]/openai/v1, /anthropic/v1, /google/v1beta), not under the
// chat wire endpoint. Unknown shapes fall back to the profile base.
func openCodeProtocolBase(base string, protocol WireProtocol) (string, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if trimmed == "" || !isOpencodeURL(trimmed) {
		return base, false
	}
	goTwin := strings.Contains(trimmed, "/go/") || strings.HasSuffix(trimmed, "/go")
	root := "https://opencode.ai/inference"
	if goTwin {
		root += "/go"
	}
	switch protocol {
	case WireResponses:
		return root + "/openai/v1", true
	case WireMessages:
		return root + "/anthropic/v1", true
	case WireGenerateContent:
		return root + "/google/v1beta", true
	}
	return base, false
}

// hostOfURL returns the lowercased host of an absolute URL, or "" when it
// cannot be parsed (a relative path or a test placeholder).
func hostOfURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// resolveProtocol applies the dialect precedence for one model reference:
//
//  1. the per-model override (the settings UI's per-model switcher),
//  2. the profile's explicit api setting,
//  3. the provider catalog's per-model hint,
//  4. the models.dev registry's per-model hint (see modelinfo.Protocol: only
//     models that cannot be served over chat completions),
//  5. a host heuristic for well-known direct endpoints,
//  6. chat completions (the historical default).
//
// All hints are raw strings so the resolution stays testable without
// constructing a provider; an invalid value in any layer is ignored —
// resolution never fails, it degrades to the next layer.
func resolveProtocol(override, api, catalogHint, registryHint string, baseURL string) WireProtocol {
	if p, ok := ParseWireProtocol(override); ok {
		return p
	}
	if p, ok := ParseWireProtocol(api); ok {
		return p
	}
	if p, ok := ParseWireProtocol(catalogHint); ok {
		return p
	}
	if p, ok := ParseWireProtocol(registryHint); ok {
		return p
	}
	if p := heuristicProtocol(baseURL); p != "" {
		return p
	}
	return WireChatCompletions
}
