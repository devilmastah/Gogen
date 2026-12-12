package llm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/openai/openai-go/v3/option"
)

// ContextWindow resolves the selected route's serving window. "runtime" is
// a loaded model's window, "catalog" an advertised capacity, "registry" a
// models.dev estimate. Discovery is best effort: (0, "", nil) means unknown.
// Keep this optional so LLMProvider implementations need only ModelContextLimit.
func (p *OpenAIProvider) ContextWindow(ctx context.Context) (int, string, error) {
	limit, source, _, err := p.ProbeContextWindow(ctx, false)
	return limit, source, err
}

// ProbeContextWindow also identifies routes where an advertised capacity
// need not be the serving window. The manager can request one fresh lookup
// after inference; ordinary discovery and model pickers keep their caches.
func (p *OpenAIProvider) ProbeContextWindow(ctx context.Context, afterLoad bool) (limit int, source string, selfHosted bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, modelsLimitLookupTimeout)
	defer cancel()

	p.modelsMu.RLock()
	ref := ModelRef{Profile: p.currentModelProfile, ID: p.model}.Normalized()
	prof := p.profileByNameLocked(ref.Profile)
	gen, single := p.profilesGen, len(p.profiles) == 1
	models, warm := p.cachedModelsLocked()
	p.modelsMu.RUnlock()

	// Never return a previous endpoint's answer after a concurrent switch.
	defer func() {
		p.modelsMu.RLock()
		defer p.modelsMu.RUnlock()
		current := ModelRef{Profile: p.currentModelProfile, ID: p.model}.Normalized()
		if p.profilesGen != gen || current != ref {
			limit, source, selfHosted = 0, "", false
		}
	}()

	registry, _, _, _ := p.lookupModelsDevInfo(ref)
	if prof == nil || (!ref.Valid() && !single) {
		if registry > 0 {
			return registry, "registry", false, nil
		}
		return 0, "", false, nil
	}
	// A per-model endpoint pin uses the owning profile's key, but NOT its
	// default catalog (even if it lists an identically named model).
	override := strings.TrimSpace(prof.modelOverrides[ref.ID].BaseURL)
	if override != "" && override != prof.baseURL {
		prof = buildProfileClients(providerProfile{name: prof.name, baseURL: override, apiKey: prof.apiKey}, p.sessionHdr)
		models, warm = nil, false
	}
	local, ollama := contextEndpointHints(prof.baseURL)
	// Keep the no-network registry fast path on hosted APIs. Local servers
	// can run a much smaller window than the registry even on first use.
	if !afterLoad && !warm && registry > 0 && !local && !ollama {
		return registry, "registry", false, nil
	}
	// /api/ps already gives a fresh answer for Ollama. For other local
	// routes /models may be the *only* source of loaded metadata. Bypass
	// both catalog caches before /props can consume the lookup deadline.
	if afterLoad && ref.Valid() && !ollama && prof.catalog != nil && ctx.Err() == nil {
		cached, _ := matchingContextModel(models, ref, ollama)
		owner, _ := cached["owned_by"].(string)
		if !isOllamaOwner(owner) {
			if fresh := freshContextModels(ctx, prof, ref.ID); fresh != nil {
				models = fresh
			}
		}
	} else if !warm && ctx.Err() == nil {
		if single && override == "" {
			models, _ = p.listModelsProbe(ctx)
		} else {
			models, _, _ = p.fetchModelsForProfiles(ctx, false, []*providerProfile{prof})
		}
	}
	// Retain legacy sole-model selection when there is no selection. Never
	// replace an explicit ID with an unrelated model just because it is alone.
	if !ref.Valid() && single && len(models) == 1 && models[0].model.ID != "" {
		p.modelsMu.Lock()
		if p.profilesGen == gen && p.model == "" {
			ref.ID = models[0].model.ID
			p.model = ref.ID
		}
		p.modelsMu.Unlock()
		registry, _, _, _ = p.lookupModelsDevInfo(ref)
	}
	if !ref.Valid() {
		return 0, "", false, nil
	}

	doc, listed := matchingContextModel(models, ref, ollama)
	owner, _ := doc["owned_by"].(string)
	meta, _ := doc["meta"].(map[string]any)
	probeProps := shouldProbeContextProps(local, owner, meta)
	unavailable := modelUnavailable(doc) || modelUnavailable(meta)
	selfHosted = ollama || isOllamaOwner(owner) || probeProps || unavailable || meta["n_ctx_train"] != nil
	switch strings.ToLower(owner) {
	case "local", "vllm", "lmstudio", "lm-studio", "localai", "sglang":
		selfHosted = true
	}
	switch {
	case ollama || isOllamaOwner(owner):
		if n := p.ollamaContextWindow(ctx, prof, ref.ID); n > 0 {
			return n, "runtime", true, nil
		}
	case (!listed || doc != nil) && probeProps:
		// A cached "unloaded" can predate the first turn. A fresh scoped
		// /props response may now confirm that model, but never promote
		// an unloaded catalog entry's own n_ctx.
		if warm || afterLoad || !unavailable {
			if n := p.propsContextWindow(ctx, prof, ref.ID); n > 0 {
				return n, "runtime", true, nil
			}
		}
	}
	if n, src := catalogContextWindow(doc); n > 0 {
		return n, src, selfHosted, nil
	}
	if registry > 0 {
		return registry, "registry", selfHosted, nil
	}
	return 0, "", selfHosted, nil
}

// Stop at the selected entry and never publish a partial picker/routing
// cache. A failed refresh leaves the earlier advertisement available.
func freshContextModels(ctx context.Context, prof *providerProfile, id string) []catalogModel {
	pager := prof.catalog.Models.ListAutoPaging(ctx, option.WithMaxRetries(0))
	var models []catalogModel
	for pager.Next() {
		model := pager.Current()
		models = append(models, catalogModel{model: model, profile: prof.name})
		if model.ID == id {
			break
		}
	}
	if pager.Err() != nil {
		return nil
	}
	return models
}

// listed distinguishes a missing catalog (a local /props-only server) from
// a catalog listing a different model (whose /props may ignore ?model).
func matchingContextModel(models []catalogModel, ref ModelRef, ollama bool) (doc map[string]any, listed bool) {
	var raw string
	for _, cm := range models {
		if cm.profile != ref.Profile {
			continue
		}
		listed = true
		if cm.model.ID == ref.ID {
			raw = cm.model.RawJSON()
			break
		}
		if (ollama || isOllamaOwner(cm.model.OwnedBy)) && ollamaModelMatches(cm.model.ID, ref.ID) {
			raw = cm.model.RawJSON()
		}
	}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &doc)
	}
	return doc, listed
}

func shouldProbeContextProps(local bool, owner string, meta map[string]any) bool {
	switch strings.ToLower(owner) {
	case "llamacpp", "llama.cpp", "llama-cpp", "strata":
		return true
	}
	return local && (owner == "" || meta["n_ctx"] != nil || meta["n_ctx_train"] != nil)
}

func contextEndpointHints(baseURL string) (local, ollama bool) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return false, false
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	local = host == "localhost" || ip.IsLoopback() || ip.IsPrivate() || strings.HasSuffix(host, ".local")
	switch host {
	case "llamacpp", "llama.cpp", "llama-cpp", "llama-server", "strata":
		local = true // common service names on container networks
	}
	return local, u.Port() == "11434" || host == "ollama"
}

func isOllamaOwner(owner string) bool {
	return strings.EqualFold(owner, "library") || strings.EqualFold(owner, "ollama")
}

func ollamaModelMatches(a, b string) bool {
	// Only an omitted tag aliases :latest. Preserve namespaces, registry
	// ports and explicit version tags; never prefix-match a model family.
	untagged := func(id string) bool {
		return strings.LastIndex(id, ":") <= strings.LastIndex(id, "/")
	}
	return a == b || (untagged(a) && a+":latest" == b) || (untagged(b) && b+":latest" == a)
}

func (p *OpenAIProvider) ollamaContextWindow(ctx context.Context, prof *providerProfile, id string) int {
	base := llamaEndpointBase(prof.baseURL)
	if base == "" {
		return 0
	}
	status, body, err := p.propsRequest(ctx, http.MethodGet, base+"/api/ps", prof.apiKey, "")
	var ps struct {
		Models []map[string]any `json:"models"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &ps) != nil {
		return 0
	}
	var alias int
	for _, m := range ps.Models {
		name, _ := m["model"].(string)
		if name == "" {
			name, _ = m["name"].(string)
		}
		if n := jsonNumberToInt(m["context_length"]); n > 0 && !modelUnavailable(m) {
			if name == id {
				return n
			}
			if ollamaModelMatches(name, id) {
				alias = n
			}
		}
	}
	return alias
}

func (p *OpenAIProvider) propsContextWindow(ctx context.Context, prof *providerProfile, id string) int {
	target := llamaPropsURL(prof.baseURL, id)
	if target == "" {
		return 0
	}
	status, body, err := p.propsRequest(ctx, http.MethodGet, target, prof.apiKey, "")
	var props map[string]any
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &props) != nil || modelUnavailable(props) {
		return 0
	}
	// Single-model servers may ignore ?model. Reject a conflicting explicit
	// identity; model_path is a filesystem path, not the wire alias.
	for _, key := range []string{"id", "model", "model_id", "model_alias"} {
		if name, _ := props[key].(string); name != "" && name != id {
			return 0
		}
	}
	settings, _ := props["default_generation_settings"].(map[string]any)
	return jsonNumberToInt(settings["n_ctx"])
}
