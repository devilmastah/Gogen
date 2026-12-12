package modelinfo

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sampleRegistryJSON is a trimmed v2 registry: one provider per queryable
// base URL, one model with graded reasoning effort and one without.
const sampleRegistryJSON = `{
  "opencode": {
    "id": "opencode",
    "models": {
      "claude-opus-4-8": {
        "id": "claude-opus-4-8",
        "name": "Claude Opus 4.8",
        "description": "Claude Opus 4.8",
        "limit": {"context": 1000000, "output": 128000},
        "capabilities": {"reasoning": {"effort": ["low", "medium", "high", "xhigh", "max"]}},
        "cost": {"text": {"input": {"price": 2, "cache": {"read": 0.1}}, "output": {"price": 10}}},
        "api": {"messages": {"base_url": "https://opencode.ai/zen/v1"}},
        "recommended_api": "messages"
      },
      "dual-model": {
        "id": "dual-model",
        "limit": {"context": 64000, "output": 8000},
        "api": {
          "chat-completions": {"base_url": "https://opencode.ai/zen/v1"},
          "responses": {"base_url": "https://opencode.ai/zen/v1"}
        },
        "recommended_api": "responses"
      }
    }
  },
  "opencode-go": {
    "id": "opencode-go",
    "models": {
      "mimo-v2.5-pro": {
        "id": "mimo-v2.5-pro",
        "limit": {"context": 1048576, "output": 128000},
        "api": {"chat-completions": {"base_url": "https://opencode.ai/zen/go/v1"}}
      }
    }
  }
}`

func sampleRegistry() registry {
	var reg registry
	if err := json.Unmarshal([]byte(sampleRegistryJSON), &reg); err != nil {
		panic(err)
	}
	return reg
}

func writeRegistry(t *testing.T, path string, reg registry) {
	t.Helper()
	b, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func waitReady(t *testing.T, r *Resolver, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.RLock()
		ready := r.data != nil && !r.refreshing
		r.mu.RUnlock()
		if ready {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for registry to load")
}

func waitFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st, err := os.Stat(path); err == nil && st.Size() > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for cache file %s", path)
}

func TestResolveContextLimitFromDiskCache(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "models.json")
	writeRegistry(t, cache, sampleRegistry())

	r := NewResolver(cache)
	r.client = &http.Client{Timeout: 50 * time.Millisecond}
	r.url = "http://127.0.0.1:1" // unreachable; must not be needed

	start := time.Now()
	lim, err := r.ResolveContextLimit("https://opencode.ai/zen/v1/", "claude-opus-4-8")
	if err != nil {
		t.Fatalf("ResolveContextLimit: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("disk lookup blocked for %v", time.Since(start))
	}
	if lim.Context != 1000000 {
		t.Fatalf("Context=%d, want 1000000", lim.Context)
	}
}

func TestResolveContextLimitUsesStaleMemoryWithoutBlocking(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Second)
		_ = json.NewEncoder(w).Encode(sampleRegistry())
	}))
	defer srv.Close()

	r := NewResolver("")
	r.url = srv.URL
	r.client = &http.Client{Timeout: 50 * time.Millisecond}
	r.mu.Lock()
	r.setDataLocked(sampleRegistry())
	r.fetchedAt = time.Now().Add(-cacheTTL - time.Second) // force stale
	r.mu.Unlock()

	start := time.Now()
	lim, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ResolveContextLimit: %v", err)
	}
	if lim.Context != 1000000 {
		t.Fatalf("Context=%d, want 1000000", lim.Context)
	}
	if elapsed > time.Second {
		t.Fatalf("stale lookup blocked for %v; want immediate return", elapsed)
	}
}

func TestWarmThenResolve(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(sampleRegistry())
	}))
	defer srv.Close()

	dir := t.TempDir()
	cache := filepath.Join(dir, "models.json")
	r := NewResolver(cache)
	r.url = srv.URL

	// Cold resolve must not block on network.
	start := time.Now()
	_, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8")
	if err == nil {
		t.Fatal("expected miss before registry is loaded")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cold miss blocked for %v", time.Since(start))
	}

	r.Warm()
	waitReady(t, r, 5*time.Second)
	waitFile(t, cache, 5*time.Second)

	lim, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8")
	if err != nil {
		t.Fatalf("ResolveContextLimit: %v", err)
	}
	if lim.Context != 1000000 || lim.Output != 128000 {
		t.Fatalf("got %+v", lim)
	}

	// Further lookups must be memory-only (no additional fetches).
	warmHits := hits.Load()
	if warmHits < 1 {
		t.Fatal("expected at least one registry fetch to populate cache")
	}
	for i := 0; i < 50; i++ {
		if _, err := r.ResolveContextLimit("https://opencode.ai/zen/go/v1", "mimo-v2.5-pro"); err != nil {
			t.Fatal(err)
		}
	}
	if n := hits.Load(); n != warmHits {
		t.Fatalf("lookups re-fetched registry: hits %d → %d", warmHits, n)
	}
}

func TestResolveContextLimitUnavailableNoCache(t *testing.T) {
	r := NewResolver("")
	r.url = "http://127.0.0.1:1"
	r.client = &http.Client{Timeout: 2 * time.Second} // would hurt if Resolve waited

	start := time.Now()
	_, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error when registry unavailable and no cache")
	}
	// Must not wait on the HTTP client timeout; allow slow CI scheduling.
	if elapsed > time.Second {
		t.Fatalf("cold miss blocked for %v; must not wait on network", elapsed)
	}
}

// TestRefreshFailBackoff verifies that after a failed registry fetch, further
// lookups within the failBackoff window do not start another network attempt.
// Regression guard: the backoff branch used to be dead code because lastFail
// was reset before the check, so every lookup re-probed a dead endpoint.
func TestRefreshFailBackoff(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	r := NewResolver("")
	r.url = srv.URL
	r.client = &http.Client{Timeout: 2 * time.Second}

	// First lookup misses (no data, no disk cache) and kicks off a failing fetch.
	if _, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8"); err == nil {
		t.Fatal("expected miss before registry is loaded")
	}

	// Wait until the failing fetch has completed and recorded lastFail.
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.RLock()
		failed := !r.lastFail.IsZero() && !r.refreshing
		r.mu.RUnlock()
		if failed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for failed fetch to record backoff")
		}
		time.Sleep(5 * time.Millisecond)
	}
	hitsAfterFirst := hits.Load()
	if hitsAfterFirst == 0 {
		t.Fatal("expected the first fetch to hit the server")
	}

	// A second lookup inside the backoff window must NOT start another fetch.
	if _, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8"); err == nil {
		t.Fatal("expected miss (registry still not loaded)")
	}
	time.Sleep(100 * time.Millisecond)
	if n := hits.Load(); n != hitsAfterFirst {
		t.Fatalf("fail backoff not honored: hits %d → %d", hitsAfterFirst, n)
	}
}

func TestProviderID(t *testing.T) {
	r := NewResolver("")
	r.mu.Lock()
	r.setDataLocked(sampleRegistry())
	r.mu.Unlock()

	id, ok := r.ProviderID("https://opencode.ai/zen/v1/")
	if !ok || id != "opencode" {
		t.Fatalf("got %q ok=%v", id, ok)
	}
	if _, ok := r.ProviderID("https://example.com/v1"); ok {
		t.Fatal("expected no match")
	}
}

func TestNormalizeURL(t *testing.T) {
	if got := normalizeURL(" https://x/v1/ "); got != "https://x/v1" {
		t.Fatalf("got %q", got)
	}
}

func TestResolveReasoningEfforts(t *testing.T) {
	r := NewResolver("")
	r.mu.Lock()
	r.setDataLocked(sampleRegistry())
	r.mu.Unlock()

	// effort-type option → values in registry order, alongside limit/cost.
	lim, cost, efforts, desc, err := r.Resolve("https://opencode.ai/zen/v1", "claude-opus-4-8")
	if err != nil {
		t.Fatal(err)
	}
	if lim.Context != 1000000 {
		t.Fatalf("Context=%d, want 1000000", lim.Context)
	}
	if cost == nil {
		t.Fatal("expected non-nil cost")
	}
	want := []string{"low", "medium", "high", "xhigh", "max"}
	if !slices.Equal(efforts, want) {
		t.Fatalf("efforts = %v, want %v", efforts, want)
	}
	if desc != "Claude Opus 4.8" {
		t.Fatalf("description = %q, want %q", desc, "Claude Opus 4.8")
	}

	// toggle-only model → no effort control (empty slice, no error).
	_, _, efforts, _, err = r.Resolve("https://opencode.ai/zen/go/v1", "mimo-v2.5-pro")
	if err != nil {
		t.Fatal(err)
	}
	if len(efforts) != 0 {
		t.Fatalf("toggle-only model efforts = %v, want empty", efforts)
	}

	// Unknown model / provider → error.
	if _, _, _, _, err := r.Resolve("https://opencode.ai/zen/v1", "nope"); err == nil {
		t.Fatal("expected error for unknown model")
	}
	if _, _, _, _, err := r.Resolve("https://example.com/v1", "claude-opus-4-8"); err == nil {
		t.Fatal("expected error for unknown provider")
	}
}

// TestLegacyV1CacheIsRefetched pins the upgrade path: a disk cache written by
// a gogen that fetched the v1 document (provider-level api, no per-model api)
// parses into the current types but yields no index. It must be treated as
// unusable and replaced by a fetch, not served as an empty registry for the
// whole cache TTL.
func TestLegacyV1CacheIsRefetched(t *testing.T) {
	v1Cache := `{"opencode":{"id":"opencode","api":"https://opencode.ai/zen/v1",
	  "models":{"claude-opus-4-8":{"id":"claude-opus-4-8","limit":{"context":1000000}}}}}`
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(sampleRegistryJSON))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cache := filepath.Join(dir, "models.json")
	if err := os.WriteFile(cache, []byte(v1Cache), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewResolver(cache)
	r.url = srv.URL
	r.client = &http.Client{Timeout: 2 * time.Second}

	r.Warm()
	waitSettled(t, r, &hits, 1, 5*time.Second)

	lim, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8")
	if err != nil {
		t.Fatalf("resolve after refetch: %v", err)
	}
	if lim.Context != 1000000 {
		t.Fatalf("Context=%d, want 1000000", lim.Context)
	}
}

// TestProtocol pins the conservative auto-detection policy: only a model that
// CANNOT be served over chat completions is routed to another dialect; a
// chat-capable model always reports "" so auto-detection never moves an
// existing working model off the chat path.
func TestProtocol(t *testing.T) {
	r := NewResolver("")
	r.mu.Lock()
	r.setDataLocked(sampleRegistry())
	r.mu.Unlock()

	tests := []struct {
		name      string
		base      string
		model     string
		want      string
		wantKnown bool
	}{
		{"non-chat model reports its dialect", "https://opencode.ai/zen/v1", "claude-opus-4-8", "messages", true},
		{"chat-capable model keeps chat", "https://opencode.ai/zen/v1", "dual-model", "", true},
		{"chat-only provider", "https://opencode.ai/zen/go/v1", "mimo-v2.5-pro", "", true},
		{"unknown model", "https://opencode.ai/zen/v1", "nope", "", false},
		{"unknown base URL", "https://example.com/v1", "claude-opus-4-8", "", false},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, known := r.Protocol(tt.base, tt.model)
			if got != tt.want || known != tt.wantKnown {
				t.Fatalf("Protocol(%q, %q) = (%q, %v), want (%q, %v)", tt.base, tt.model, got, known, tt.want, tt.wantKnown)
			}
		})
	}
}

// TestReasoningEffortsSkipsNullValues pins the JSON-null handling: models.dev
// effort values arrays may contain null entries, which decode to "" and must
// be skipped rather than surfaced as accepted values.
func TestReasoningEffortsSkipsNullValues(t *testing.T) {
	var m modelEntry
	raw := `{"id":"x","capabilities":{"reasoning":{"effort":["none",null,"low"]}}}`
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	got := m.ReasoningEfforts()
	want := []string{"none", "low"}
	if !slices.Equal(got, want) {
		t.Fatalf("efforts = %v, want %v", got, want)
	}
}

func TestCachePath(t *testing.T) {
	dir := t.TempDir()
	got := CachePath(dir)
	want := filepath.Join(dir, ".gogen", "models.json")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if CachePath("") != filepath.Join(".", ".gogen", "models.json") {
		t.Fatalf("empty working dir: %q", CachePath(""))
	}
}

func TestSetCachePathClearsMemory(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old", "models.json")
	newPath := filepath.Join(dir, "new", "models.json")

	r := NewResolver(oldPath)
	r.mu.Lock()
	r.setDataLocked(sampleRegistry())
	r.mu.Unlock()

	r.SetCachePath(newPath)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cachePath != newPath {
		t.Fatalf("cachePath=%q, want %q", r.cachePath, newPath)
	}
	if r.data != nil || r.byBase != nil || !r.fetchedAt.IsZero() {
		t.Fatal("expected in-memory registry cleared for new project path")
	}
}

// TestSetCachePathConcurrentWithRefresh is a regression guard for a data race
// on Resolver.cachePath: the background refresh goroutine read cachePath
// unlocked in writeDiskCache while SetCachePath wrote it under r.mu. A project
// switch (SetModelInfoCacheDir) overlapping a registry refresh hit this. Run
// under -race; the old code tripped the detector on the unlock-then-write path.
func TestSetCachePathConcurrentWithRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(sampleRegistry())
	}))
	defer srv.Close()

	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, "a", "models.json"),
		filepath.Join(dir, "b", "models.json"),
	}
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	r := NewResolver(paths[0])
	r.url = srv.URL
	r.client = &http.Client{Timeout: 2 * time.Second}

	// Hammer SetCachePath while refreshes persist to the (changing) path.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				r.SetCachePath(paths[i%len(paths)])
			}
		}
	}()

	// SetCachePath clears in-memory data, so each call lets refreshAsync start
	// a new fetch whose writeDiskCache overlaps the writes above.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		r.refreshAsync()
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()

	// Let the last refresh finish fetching AND persisting (refreshing clears
	// only after writeDiskCache) so the temp cache dirs are quiescent before
	// t.TempDir's RemoveAll — otherwise the writer races the cleanup with
	// "directory not empty".
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.RLock()
		done := !r.refreshing
		r.mu.RUnlock()
		if done {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("background refresh did not quiesce")
}

// ResolveContextLimit is a test-only shorthand for the limit half of Resolve.
func (r *Resolver) ResolveContextLimit(baseURL, modelID string) (Limit, error) {
	lim, _, _, _, err := r.Resolve(baseURL, modelID)
	return lim, err
}

// waitSettled waits until the resolver holds data, has no refresh in flight,
// and the test server has served exactly want requests.
func waitSettled(t *testing.T, r *Resolver, hits *atomic.Int32, want int32, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.RLock()
		loaded, refreshing := r.data != nil, r.refreshing
		r.mu.RUnlock()
		if loaded && !refreshing && hits.Load() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.mu.RLock()
	loaded, refreshing := r.data != nil, r.refreshing
	r.mu.RUnlock()
	t.Fatalf("timed out waiting for %d fetch(es): loaded=%v refreshing=%v hits=%d",
		want, loaded, refreshing, hits.Load())
}

// readFileEventually polls path until its content equals want (or the timeout
// expires) and returns the last content read.
func readFileEventually(t *testing.T, path string, want []byte, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		b, err := os.ReadFile(path)
		if err == nil && bytes.Equal(b, want) {
			return b
		}
		if time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("cache file %s: %v", path, err)
			}
			return b
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestWarmUsesFreshDiskCacheWithoutNetwork is the P7.1 regression guard: a
// fresh process whose .gogen/models.json is younger than cacheTTL must not
// re-download the registry. Warm used to call refreshAsync directly, which on
// empty memory downloaded unconditionally and never looked at the disk cache,
// so every restart re-fetched api.json even when the cache was seconds old.
func TestWarmUsesFreshDiskCacheWithoutNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(sampleRegistry())
	}))
	defer srv.Close()

	dir := t.TempDir()
	cache := filepath.Join(dir, "models.json")
	writeRegistry(t, cache, sampleRegistry()) // mtime = now → fresh

	r := NewResolver(cache)
	r.url = srv.URL
	r.client = &http.Client{Timeout: 2 * time.Second}

	r.Warm()
	waitSettled(t, r, &hits, 0, 5*time.Second)

	lim, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8")
	if err != nil {
		t.Fatalf("resolve from fresh disk cache: %v", err)
	}
	if lim.Context != 1000000 {
		t.Fatalf("Context=%d, want 1000000", lim.Context)
	}

	// Give a (wrongly) started background fetch time to reach the server.
	time.Sleep(200 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("Warm with a fresh disk cache issued %d registry request(s), want 0", n)
	}
}

// servedRegistryJSON carries fields the Go structs do not model — an unknown
// provider field, an unknown model field, a top-level "_meta" pseudo-provider
// and a provider without an "api" field. Persisting it verbatim is the P7.1
// requirement; a json.Marshal of the parsed registry would drop all of them.
const servedRegistryJSON = `{
  "_meta": {"version": 7},
  "opencode": {
    "id": "opencode",
    "unknown_provider_field": {"keep": "me"},
    "models": {
      "claude-opus-4-8": {
        "id": "claude-opus-4-8",
        "limit": {"context": 1000000, "output": 128000},
        "api": {"messages": {"base_url": "https://opencode.ai/zen/v1"}},
        "unknown_model_field": ["keep", "me"]
      }
    }
  },
  "future-provider": {
    "id": "future-provider",
    "name": "no api field yet",
    "models": {}
  }
}`

// TestStaleDiskCacheFetchesOnceAndStoresRawBytes covers the other half of
// P7.1: a cache older than cacheTTL is refreshed exactly once, and the new
// bytes are written verbatim (no lossy re-marshal).
func TestStaleDiskCacheFetchesOnceAndStoresRawBytes(t *testing.T) {
	served := []byte(servedRegistryJSON)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(served)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cache := filepath.Join(dir, "models.json")
	writeRegistry(t, cache, sampleRegistry())
	stale := time.Now().Add(-cacheTTL - time.Hour)
	if err := os.Chtimes(cache, stale, stale); err != nil {
		t.Fatal(err)
	}

	r := NewResolver(cache)
	r.url = srv.URL
	r.client = &http.Client{Timeout: 2 * time.Second}

	r.Warm()
	waitSettled(t, r, &hits, 1, 5*time.Second)

	// Exactly one fetch: the freshly written cache must not be re-downloaded.
	time.Sleep(200 * time.Millisecond)
	if n := hits.Load(); n != 1 {
		t.Fatalf("registry requests = %d, want exactly 1", n)
	}

	got := readFileEventually(t, cache, served, 2*time.Second)
	if !bytes.Equal(got, served) {
		t.Fatalf("cache content is not the raw response:\n got: %s\nwant: %s", got, served)
	}
	for _, field := range []string{`"_meta"`, `"unknown_provider_field"`, `"unknown_model_field"`, `"future-provider"`} {
		if !bytes.Contains(got, []byte(field)) {
			t.Fatalf("cache dropped unmodelled field %s: %s", field, got)
		}
	}

	lim, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8")
	if err != nil {
		t.Fatalf("resolve after refresh: %v", err)
	}
	if lim.Context != 1000000 || lim.Output != 128000 {
		t.Fatalf("got %+v, want context=1000000 output=128000", lim)
	}

	// A provider/model without an api base URL is never indexed under the
	// empty base URL.
	if _, ok := r.ProviderID(""); ok {
		t.Fatal("provider without an api base URL was indexed under an empty base URL")
	}
}

// TestDiskLoadAgesRegistryFromFileMTime pins the mtime-derived fetchedAt: data
// read from disk must carry the cache file's age, not "just fetched", or a
// restart would treat any cache as fresh-but-about-to-expire.
func TestDiskLoadAgesRegistryFromFileMTime(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(sampleRegistry())
	}))
	defer srv.Close()

	dir := t.TempDir()
	cache := filepath.Join(dir, "models.json")
	writeRegistry(t, cache, sampleRegistry())
	want := time.Now().Add(-3 * time.Minute) // well inside cacheTTL
	if err := os.Chtimes(cache, want, want); err != nil {
		t.Fatal(err)
	}

	r := NewResolver(cache)
	r.url = srv.URL
	r.client = &http.Client{Timeout: 2 * time.Second}

	r.Warm()
	waitSettled(t, r, &hits, 0, 5*time.Second)

	r.mu.RLock()
	got := r.fetchedAt
	r.mu.RUnlock()

	if d := got.Sub(want); d > time.Second || d < -time.Second {
		t.Fatalf("fetchedAt = %v, want ~%v (cache mtime), delta %v", got, want, d)
	}
	if age := time.Since(got); age < time.Minute {
		t.Fatalf("fetchedAt is only %v old; disk data was stamped as freshly fetched", age)
	}
}

// TestNoCachePathPersistsNothing pins the "no disk cache" contract that
// callers rely on to keep a throwaway directory free of background writes:
// the TUI test harness builds its providers over a t.TempDir() with
// NewResolver("") precisely so the detached refresh goroutine has no file to
// write. A cache write landing while t.TempDir's RemoveAll walks the tree is
// the Windows "The directory is not empty" failure.
//
// The regression guarded here is the empty path silently falling back to the
// default cache location: CachePath("") is ./.gogen/models.json, so the test
// runs from a scratch working directory and asserts no .gogen shows up there.
// The wait is on the resolver's own completion signal (refreshing is cleared
// only AFTER the disk write), so the negative assertion is race-free.
func TestNoCachePathPersistsNothing(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(sampleRegistry())
	}))
	defer srv.Close()

	r := NewResolver("")
	r.url = srv.URL
	r.client = &http.Client{Timeout: 2 * time.Second}
	r.Warm()
	waitSettled(t, r, &hits, 1, 5*time.Second)

	if _, err := os.Stat(filepath.Join(work, ".gogen")); !os.IsNotExist(err) {
		t.Fatalf("resolver with no cache path wrote %s (stat err = %v)",
			filepath.Join(work, ".gogen"), err)
	}
	// The fetched registry is installed in memory all the same.
	if lim, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8"); err != nil || lim.Context != 1000000 {
		t.Fatalf("resolve after refresh = %+v, %v", lim, err)
	}
}

// TestOfflineSuppressesTheDefaultRegistryDownload pins the test-binary opt-out:
// with Offline set, a resolver whose endpoint is the DEFAULT registry never
// starts a request, answers "not found" from memory, and does not leave a
// half-open refresh behind. A resolver with an explicit URL (this package's own
// tests) keeps fetching, so the opt-out cannot hide a broken fetch path.
func TestOfflineSuppressesTheDefaultRegistryDownload(t *testing.T) {
	var calls atomic.Int32
	counting := func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("{}")),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	}

	Offline()
	t.Cleanup(func() { offlineRegistry.Store(false) })

	t.Run("default endpoint never dials", func(t *testing.T) {
		r := NewResolver("")
		r.client = &http.Client{Transport: roundTripperFunc(counting)}

		if _, err := r.ResolveContextLimit("https://opencode.ai/zen/v1", "claude-opus-4-8"); err == nil {
			t.Fatal("offline resolver resolved a limit from an empty registry")
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if calls.Load() > 0 {
				t.Fatalf("offline resolver issued %d request(s) to the registry", calls.Load())
			}
			time.Sleep(5 * time.Millisecond)
		}
		r.mu.RLock()
		refreshing := r.refreshing
		r.mu.RUnlock()
		if refreshing {
			t.Fatal("offline refresh left the in-flight flag set")
		}
	})

	t.Run("explicit URL still fetches", func(t *testing.T) {
		r := NewResolver("")
		r.url = "https://registry.test/api.json"
		r.client = &http.Client{Transport: roundTripperFunc(counting)}
		r.mu.Lock()
		r.refreshing = false
		r.mu.Unlock()

		r.refreshAsync()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if calls.Load() > 0 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("a resolver with an explicit URL must still fetch while Offline is set")
	})
}

// roundTripperFunc adapts a function to http.RoundTripper.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestFetchRemoteBoundsRegistryDownload pins the read bound on the registry
// download: the body is parsed and then kept verbatim in memory for the disk
// cache, so an endpoint that answers with an endless (or simply enormous) body
// must be refused instead of buffered to the process heap limit. A refused
// fetch is an error, which leaves the caller's existing cache in place.
func TestFetchRemoteBoundsRegistryDownload(t *testing.T) {
	// registryPayload pads a minimal valid registry out to size with trailing
	// whitespace (json.Unmarshal accepts it).
	registryPayload := func(size int) []byte {
		const base = `{"example":{"id":"example","models":{}}}`
		out := make([]byte, size)
		copy(out, base)
		for i := len(base); i < size; i++ {
			out[i] = ' '
		}
		return out
	}
	tests := []struct {
		name    string
		size    int
		wantErr bool
	}{
		{name: "registry under the cap is parsed", size: 1 << 10},
		{name: "registry over the cap is refused", size: registryMaxBytes + 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := registryPayload(tt.size)
			r := NewResolver("")
			r.url = "https://registry.example/api.json"
			r.client = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{},
					Body:          io.NopCloser(bytes.NewReader(payload)),
					ContentLength: int64(len(payload)),
				}, nil
			})}
			_, raw, err := r.fetchRemote()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error for a %d-byte registry", tt.size)
				}
				if !strings.Contains(err.Error(), "exceeds") {
					t.Fatalf("error = %v, want an oversized-response error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchRemote: %v", err)
			}
			if len(raw) != tt.size {
				t.Fatalf("raw registry = %d bytes, want %d", len(raw), tt.size)
			}
		})
	}
}
