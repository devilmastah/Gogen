package llm

import (
	"encoding/json"
	"math"
	"strings"
)

var contextFields = []string{
	"context_window",
	"context_length",
	"max_context_length",
	"max_context_tokens",
	"max_model_len",
	"max_sequence_length",
}

func parseContextLimitFromJSON(raw string) int {
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return 0
	}
	limit, _ := catalogContextWindow(doc)
	return limit
}

// catalogContextWindow is shared with ListModels. Only the loaded model's
// meta.n_ctx describes a serving slot; n_ctx_train and generation limits
// (max_tokens, limit.output, n_predict, ...) never size requests.
func catalogContextWindow(doc map[string]any) (int, string) {
	meta, _ := doc["meta"].(map[string]any)
	if !modelUnavailable(doc) && !modelUnavailable(meta) {
		if n := jsonNumberToInt(meta["n_ctx"]); n > 0 {
			return n, "runtime"
		}
		if n := jsonNumberToInt(doc["n_ctx"]); n > 0 {
			return n, "catalog"
		}
	}
	for _, fields := range []map[string]any{doc, meta} {
		if n := contextLimitFromMap(fields); n > 0 {
			return n, "catalog"
		}
		limit, _ := fields["limit"].(map[string]any)
		if n := jsonNumberToInt(limit["context"]); n > 0 {
			return n, "catalog"
		}
	}
	return 0, ""
}

// llama.cpp router status can be either a string or {"value":"unloaded"}.
func modelUnavailable(doc map[string]any) bool {
	if doc["loaded"] == false || doc["is_loaded"] == false {
		return true
	}
	for _, k := range []string{"status", "state"} {
		v := doc[k]
		if status, ok := v.(map[string]any); ok {
			v = status["value"]
		}
		state, _ := v.(string)
		switch strings.ToLower(strings.TrimSpace(state)) {
		case "unloaded", "not_loaded", "loading", "unloading", "failed", "error", "stopped":
			return true
		}
	}
	return false
}

func contextLimitFromMap(doc map[string]any) int {
	for _, key := range contextFields {
		if limit := jsonNumberToInt(doc[key]); limit > 0 {
			return limit
		}
	}
	return 0
}

func jsonNumberToInt(v any) int {
	switch n := v.(type) {
	case float64:
		if n <= 0 || n > float64(math.MaxInt) || math.Trunc(n) != n {
			return 0
		}
		return int(n)
	case int:
		if n <= 0 {
			return 0
		}
		return n
	case int64:
		if n <= 0 || n > int64(math.MaxInt) {
			return 0
		}
		return int(n)
	case json.Number:
		i, err := n.Int64()
		if err != nil || i <= 0 || i > int64(math.MaxInt) {
			return 0
		}
		return int(i)
	default:
		return 0
	}
}
