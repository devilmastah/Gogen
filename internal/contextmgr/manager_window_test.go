package contextmgr

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gogen/internal/llm"
)

type windowFixture struct {
	stubProvider
	limit  int
	source string
	calls  int
}

func (p *windowFixture) ContextWindow(context.Context) (int, string, error) {
	p.calls++
	return p.limit, p.source, nil
}

func TestHostedCatalogWindowRemainsResolved(t *testing.T) {
	p := &windowFixture{limit: 131072, source: "catalog"}
	m := NewManager(p, Settings{ContextManagement: "auto"})
	m.EnsureContextLimit(t.Context())
	if s := m.Snapshot(nil, nil); s.Limit != 131072 || !s.LimitResolved || s.ContextSource != "catalog" {
		t.Fatalf("hosted capacity became provisional: %+v", s)
	}
}

func TestRuntimeWindowSurvivesWeakerProbes(t *testing.T) {
	p := &windowFixture{limit: 4096, source: "runtime"}
	m := NewManager(p, Settings{ContextManagement: "auto"})
	m.EnsureContextLimit(t.Context())
	for _, source := range []string{"catalog", "registry", "runtime"} {
		p.limit, p.source = 131072, source
		m.lastLimitAttempt = time.Now().Add(-time.Hour)
		m.EnsureContextLimit(t.Context())
		want := 4096
		if source == "runtime" {
			want = 131072
		}
		s := m.Snapshot(nil, nil)
		if s.Limit != want || s.ReportedLimit != want || s.ContextSource != "runtime" || m.ResolvedContextLimit() != want {
			t.Fatalf("after %s: %+v, want confirmed %d", source, s, want)
		}
	}
	if p.calls != 4 {
		t.Fatalf("got %d probes, want 4", p.calls)
	}
}

type localWindowFixture struct{ windowFixture }

func (p *localWindowFixture) ProbeContextWindow(ctx context.Context, afterLoad bool) (int, string, bool, error) {
	n, source, err := p.ContextWindow(ctx)
	return n, source, true, err
}

func TestLocalWindowProvisionalBudget(t *testing.T) {
	for _, tc := range []struct {
		mode, source string
		limit, want  int
	}{
		{"auto", "catalog", 131072, provisionalWindow},
		{"custom", "catalog", 8192, 8192},
		{"custom", "registry", 200000, provisionalWindow},
		{"auto", "registry", 4096, 4096},
		{"auto", "", 0, provisionalWindow},
	} {
		t.Run(tc.mode+"/"+tc.source, func(t *testing.T) {
			p := &localWindowFixture{windowFixture{limit: tc.limit, source: tc.source}}
			m := NewManager(p, Settings{ContextManagement: tc.mode})
			m.RestoreLimit(262144)
			m.EnsureContextLimit(t.Context())
			s := m.Snapshot(nil, nil)
			if s.LimitResolved || s.ContextSource != "fallback" || s.ReportedLimit != tc.limit || s.Limit != tc.want || s.ContextHint == "" {
				t.Fatalf("provisional snapshot: %+v", s)
			}
			if m.ResolvedContextLimit() != 0 || m.SettingsSnapshot().ContextLimit != 0 {
				t.Fatal("advertisement became a persisted or configured limit")
			}
			if m.BudgetLimit() != tc.want || m.RequestLimit() != tc.want*7/8 || m.HardLimit() != m.RequestLimit() {
				t.Fatalf("budget=%d request=%d hard=%d", m.BudgetLimit(), m.RequestLimit(), m.HardLimit())
			}
		})
	}
}

func TestLocalWindowModeAndPinChanges(t *testing.T) {
	p := &localWindowFixture{windowFixture{limit: 65536, source: "catalog"}}
	m := NewManager(p, Settings{})
	m.EnsureContextLimit(t.Context())
	for _, mode := range []string{"", "auto", "manual", "custom"} {
		s := m.SettingsSnapshot()
		s.ContextManagement = mode
		m.UpdateSettings(s)
		want := 65536
		if mode == "auto" || mode == "custom" {
			want = provisionalWindow
		}
		if m.BudgetLimit() != want || p.calls != 1 {
			t.Fatalf("mode %q: budget=%d calls=%d", mode, m.BudgetLimit(), p.calls)
		}
	}
	m.SetConfiguredLimit(131072)
	m.EnsureContextLimit(t.Context())
	m.InvalidateContextLimit()
	if s := m.Snapshot(nil, nil); s.Limit != 131072 || s.ContextSource != "manual" || s.ReportedLimit != 0 || p.calls != 2 {
		t.Fatalf("pin after invalidation: %+v, %d calls", s, p.calls)
	}
}

func TestInvalidateContextLimitRejectsInFlightProbe(t *testing.T) {
	p := &blockingLimitProvider{entered: make(chan struct{}), release: make(chan struct{})}
	m := NewManager(p, Settings{ContextManagement: "auto"})
	m.RestoreLimit(65536)
	m.InvalidateContextLimit()
	if m.ResolvedContextLimit() != 0 {
		t.Fatal("restored limit survived invalidation")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.EnsureContextLimit(t.Context())
	}()
	select {
	case <-p.entered:
	case <-done:
		t.Fatal("invalidated limit did not trigger a new probe")
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not start")
	}
	m.InvalidateContextLimit()
	close(p.release)
	<-done
	if m.BudgetLimit() != provisionalWindow || m.ResolvedContextLimit() != 0 || !m.lastLimitAttempt.IsZero() {
		t.Fatalf("stale route survived: %+v", m.Snapshot(nil, nil))
	}
}

func TestLocalWindowRefreshAfterInference(t *testing.T) {
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("multi=%t", multi), func(t *testing.T) {
			var requests, props atomic.Int32
			var loaded atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/v1/models":
					requests.Add(1)
					if loaded.Load() {
						fmt.Fprint(w, `{"data":[{"id":"other","meta":{"n_ctx":1}},{"id":"m","owned_by":"strata","meta":{"n_ctx":6144}}]}`)
					} else {
						fmt.Fprint(w, `{"data":[{"id":"m","owned_by":"strata","status":"unloaded","context_length":131072,"meta":{"n_ctx":65536}}]}`)
					}
				case "/props":
					props.Add(1)
					if q := r.URL.Query(); q.Get("model") != "m" || q.Get("autoload") != "false" {
						t.Errorf("bad props query %s", r.URL)
					}
					http.NotFound(w, r)
				default:
					t.Errorf("unrelated probe %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			profiles := []llm.ProviderProfile{{Name: "default", BaseURL: srv.URL + "/v1"}}
			if multi {
				profiles = append(profiles, llm.ProviderProfile{Name: "other", BaseURL: srv.URL + "/unrelated"})
			}
			// No models.dev resolver or external endpoints. The single-profile
			// case also exercises the provider's merged catalog cache.
			var p llm.OpenAIProvider
			p.SetEndpointCatalog(llm.NewEndpointCatalog())
			if err := p.SetProfiles(profiles); err != nil {
				t.Fatal(err)
			}
			if err := p.SetModel("m"); err != nil {
				t.Fatal(err)
			}
			m := NewManager(&p, Settings{ContextManagement: "auto"})
			m.EnsureContextLimit(t.Context())
			if m.BudgetLimit() != provisionalWindow || m.ResolvedContextLimit() != 0 || requests.Load() != 1 {
				t.Fatalf("cold probe: %+v, %d requests", m.Snapshot(nil, nil), requests.Load())
			}
			loaded.Store(true)
			for range 3 {
				m.NoteInference()
				m.EnsureContextLimit(t.Context())
			}
			if m.ResolvedContextLimit() != 6144 || requests.Load() != 2 || props.Load() > 1 {
				t.Fatalf("loaded probe: %+v, %d catalogs, %d props", m.Snapshot(nil, nil), requests.Load(), props.Load())
			}
		})
	}
}
