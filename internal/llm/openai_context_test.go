package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gogen/internal/config"
)

func checkWindow(t *testing.T, p *OpenAIProvider, want int, source string) {
	t.Helper()
	if got, src, err := p.ContextWindow(t.Context()); err != nil || got != want || src != source {
		t.Fatalf("ContextWindow = (%d, %q, %v), want (%d, %q, nil)", got, src, err, want, source)
	}
}

func TestContextWindowOllamaColdAndAfterLoad(t *testing.T) {
	var loaded atomic.Bool
	var catalogs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer local" {
			t.Errorf("unexpected request %s %s or wrong key", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/proxy/v1/models":
			catalogs.Add(1)
			fmt.Fprint(w, `{"data":[{"id":"org/m:latest","owned_by":"library","context_length":131072}]}`)
		case "/proxy/api/ps":
			if !loaded.Load() {
				fmt.Fprint(w, `{"models":[{"name":"m","context_length":1},{"model":"org/m:7b","context_length":2}]}`)
				return
			}
			fmt.Fprint(w, `{"models":[{"name":"org/m-extra","context_length":3},{"model":"org/m:latest","context_length":4096}]}`)
		default:
			t.Errorf("unrelated probe: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	base := srv.URL + "/proxy/v1/"
	reg := effortRegistryAt(t, base, map[string][]string{"org/m": nil})
	p := NewOpenAIProviderWithResolver("local", "org/m", base, t.TempDir(), reg)
	if n, _, _, _ := p.lookupModelsDevInfo(p.CurrentModelRef()); n != 200000 {
		t.Fatalf("registry fixture limit = %d", n)
	}
	if n, src, local, err := p.ProbeContextWindow(t.Context(), false); err != nil || n != 131072 || src != "catalog" || !local {
		t.Fatalf("cold probe = (%d, %q, %t, %v)", n, src, local, err)
	}
	loaded.Store(true)
	if n, src, _, err := p.ProbeContextWindow(t.Context(), true); err != nil || n != 4096 || src != "runtime" || catalogs.Load() != 1 {
		t.Fatalf("loaded probe = (%d, %q, %v), catalog requests = %d", n, src, err, catalogs.Load())
	}
	if n, err := p.ModelContextLimit(t.Context()); err != nil || n != 4096 || p.ModelName() != "org/m" {
		t.Fatalf("legacy result = (%d, %v), model %q", n, err, p.ModelName())
	}
}

func TestContextWindowAdvertisementScope(t *testing.T) {
	for _, tc := range []struct {
		owner, source string
		selfHosted    bool
	}{
		{"openai", "catalog", false},
		{"hosted", "registry", false},
		{"llama.cpp", "registry", true},
		{"strata", "catalog", true},
		{"vllm", "catalog", true},
	} {
		t.Run(tc.owner, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/props" && (tc.owner == "llama.cpp" || tc.owner == "strata") {
					http.NotFound(w, r)
					return
				}
				if r.URL.Path != "/v1/models" {
					t.Errorf("unexpected probe %s", r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				entry := ""
				if tc.source == "catalog" {
					entry = `,"context_length":65536`
				}
				fmt.Fprintf(w, `{"data":[{"id":"m","owned_by":%q%s}]}`, tc.owner, entry)
			}))
			defer srv.Close()
			base := srv.URL + "/v1"
			p := NewOpenAIProviderWithResolver("test", "m", base, t.TempDir(), effortRegistryAt(t, base, map[string][]string{"m": nil}))
			n, src, local, err := p.ProbeContextWindow(t.Context(), false)
			if err != nil || n <= 0 || src != tc.source || local != tc.selfHosted {
				t.Fatalf("probe = (%d, %q, %t, %v)", n, src, local, err)
			}
			checkWindow(t, p, n, src)
		})
	}
}

func TestContextWindowOnlyQueriesSelectedRoute(t *testing.T) {
	const id = "org/m +&v"
	unrelated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("queried unrelated profile: %s", r.URL)
		http.NotFound(w, r)
	}))
	defer unrelated.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer second" || r.Header.Get(SessionHeaderName) != "" {
			t.Errorf("incorrectly scoped request: %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tenant/v1/models":
			fmt.Fprintf(w, `{"data":[{"id":"another","meta":{"n_ctx":1}},{"id":%q,"owned_by":"llamacpp","meta":{"n_ctx":65536,"n_ctx_train":200000}}]}`, id)
		case "/tenant/props":
			if q := r.URL.Query(); q.Get("model") != id || q.Get("autoload") != "false" {
				t.Errorf("bad props query: %s", r.URL)
			}
			fmt.Fprint(w, `{"total_slots":4,"chat_template_caps":{"supports_preserve_reasoning":true},"default_generation_settings":{"n_ctx":8192,"n_predict":512}}`)
		default:
			t.Errorf("unexpected path: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	base := srv.URL + "/tenant/v1"
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprintf("override=%t", override), func(t *testing.T) {
			second := ProviderProfile{Name: "local", BaseURL: base, APIKey: "second"}
			if override {
				second.BaseURL = unrelated.URL
				second.ModelOverrides = map[string]config.ModelOverride{id: {BaseURL: base}}
			}
			p := NewOpenAIProviderWithProfiles([]ProviderProfile{
				{Name: "default", BaseURL: unrelated.URL, APIKey: "first"}, second,
			}, id, t.TempDir(), effortRegistryAt(t, base, map[string][]string{id: nil}))
			p.SetSessionID("session")
			if err := p.SetModelRef(ModelRef{Profile: "local", ID: id}); err != nil {
				t.Fatal(err)
			}
			checkWindow(t, p, 8192, "runtime")
			if !p.templateSupportsPreserveReasoning(t.Context()) {
				t.Fatal("capability probe did not follow the same route")
			}
		})
	}
}

func TestContextWindowMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, entry, props string
		want               int
		source             string
	}{
		{"strata", `{"id":"m","owned_by":"strata","context_length":65536,"meta":{"n_ctx":4096,"n_ctx_train":131072}}`, `{}`, 4096, "runtime"},
		{"unloaded", `{"id":"m","owned_by":"llamacpp","status":{"value":"unloaded"},"meta":{"n_ctx":1024},"limit":{"context":32768}}`, "", 32768, "catalog"},
		{"not loaded", `{"id":"m","loaded":false,"meta":{"n_ctx":1024,"n_ctx_train":131072}}`, "", 0, ""},
		{"wrong props model", `{"id":"m","owned_by":"llama.cpp","max_context_length":16384}`, `{"model":"other","default_generation_settings":{"n_ctx":512}}`, 16384, "catalog"},
		{"unloaded props", `{"id":"m","owned_by":"strata"}`, `{"status":"unloaded","default_generation_settings":{"n_ctx":512}}`, 0, ""},
		{"no generation caps", `{"id":"m","owned_by":"llamacpp","max_tokens":500,"limit":{"output":200},"meta":{"n_ctx_train":131072}}`, `{"n_ctx_train":200000,"default_generation_settings":{"n_predict":512}}`, 0, ""},
		{"hosted", `{"id":"m","owned_by":"openai","limit":{"context":65536,"output":1024}}`, "", 65536, "catalog"},
		{"wrong sole model", `{"id":"other","owned_by":"llamacpp","meta":{"n_ctx":2048}}`, "", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1/models":
					fmt.Fprintf(w, `{"data":[%s]}`, tc.entry)
				case r.URL.Path == "/props" && tc.props != "":
					fmt.Fprint(w, tc.props)
				default:
					t.Errorf("unexpected probe: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			p := NewOpenAIProvider("test", "m", srv.URL+"/v1", t.TempDir())
			checkWindow(t, p, tc.want, tc.source)
			if p.ModelName() != "m" {
				t.Fatalf("discovery changed selected model to %q", p.ModelName())
			}
		})
	}
}

func TestContextWindowRegistryFallbackAndSoleSelection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected probe: %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"only","owned_by":"hosted"}]}`)
	}))
	defer srv.Close()
	base := srv.URL + "/v1"
	p := NewOpenAIProviderWithResolver("test", "", base, t.TempDir(), effortRegistryAt(t, base, map[string][]string{"only": nil}))
	checkWindow(t, p, 200000, "registry")
	if p.ModelName() != "only" {
		t.Fatalf("sole model not selected: %q", p.ModelName())
	}
}

func TestContextWindowCloudRegistrySkipsNetwork(t *testing.T) {
	const base = "https://hosted.example/v1"
	// Inject a local catalog client. A regression can only reach the fixture.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected cold cloud catalog fetch %s", r.URL)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	p := NewOpenAIProviderWithResolver("test", "m", srv.URL+"/v1", t.TempDir(), effortRegistryAt(t, base, map[string][]string{"m": nil}))
	p.profiles[0].baseURL = base
	checkWindow(t, p, 200000, "registry")
}

func TestContextWindowRejectsStaleRoute(t *testing.T) {
	var p *OpenAIProvider
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/props" {
			_ = p.SetModel("another")
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":2048}}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"m","owned_by":"llamacpp","context_length":8192}]}`)
	}))
	defer srv.Close()
	p = NewOpenAIProvider("test", "m", srv.URL+"/v1", t.TempDir())
	checkWindow(t, p, 0, "")
}

func TestContextWindowProbeDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"m","owned_by":"llamacpp","context_length":8192}]}`)
	}))
	defer srv.Close()
	p := NewOpenAIProvider("test", "m", srv.URL+"/v1", t.TempDir())
	if _, err := p.ListModels(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	n, src, err := p.ContextWindow(ctx)
	if n != 8192 || src != "catalog" || err != nil || time.Since(start) > time.Second {
		t.Fatalf("deadline fallback: (%d, %q, %v) after %s", n, src, err, time.Since(start))
	}
}
