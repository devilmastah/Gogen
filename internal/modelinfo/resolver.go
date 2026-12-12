// Package modelinfo resolves a model's context window size, pricing,
// accepted reasoning-effort values, description, and wire protocol from the
// models.dev registry (v2), given only a provider base URL — no
// provider-specific code required. Designed to slot into gogen's internal/llm
// package.
//
// The full registry JSON is downloaded at most once per cacheTTL; a restart
// reuses the on-disk cache while it is younger than that. Lookups are pure
// in-memory / disk-cache matches and never block on the network.
// Test binaries call Offline so no unit test reaches the public registry.
package modelinfo

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gogen/internal/ioutil"
)

const (
	// registryURL is the models.dev v2 registry. v2 is what carries the
	// per-model wire protocol declarations ("api" + "recommended_api") that
	// automatic dialect detection needs; the v1 document has no such field.
	// v1 was also strictly a subset for the fields gogen consumes: v2 was
	// verified to carry every v1 provider base URL and to agree on every
	// overlapping model's context limit, reasoning-effort set and price.
	registryURL = "https://models.dev/experimental/v2.0/api.json"
	// registryMaxBytes caps the registry download (see fetchRemote). The real
	// v2 registry is ~13 MiB; anything past this is not a registry.
	registryMaxBytes = 32 << 20
	// cacheTTL is how long a loaded registry — in memory, or on disk via the
	// cache file's mtime — counts as fresh. models.dev only changes when a
	// provider adds a model or a price, so 6h picks up new entries within a
	// working day while turning "one download per process start" into a
	// handful of downloads per day.
	//
	// This TTL and the mtime-based fetchedAt belong together: with the former
	// 5 minutes, stamping disk-loaded data with the file's mtime would make
	// restarts MORE eager to re-download (any cache older than 5 minutes would
	// look stale), not less. The longer TTL is what makes mtime-stamping pay
	// off — a cache written seconds ago is reused instead of re-fetched.
	cacheTTL = 6 * time.Hour
	// fetchTimeout bounds background network I/O only — Resolve never waits
	// on it. Larger than the v1 timeout because the v2 document is roughly
	// twice the size; a slow link must not turn every warm-up into a failure.
	fetchTimeout = 15 * time.Second
	// failBackoff avoids hammering models.dev (or re-entering refresh) after a miss.
	failBackoff = 30 * time.Second
)

// Limit holds token limits for a single model.
type Limit struct {
	Context int `json:"context"`
	Output  int `json:"output"`
}

// Cost holds per-token pricing for a model (USD per 1M tokens).
type Cost struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	CacheRead float64 `json:"cache_read"`
}

// apiEntry is one wire-protocol entry of a v2 model: the endpoint that serves
// that protocol for the model.
type apiEntry struct {
	BaseURL string `json:"base_url"`
}

// supportedProtocols gates Protocol to the wire dialects gogen implements.
var supportedProtocols = map[string]bool{
	"chat-completions": true,
	"responses":        true,
	"messages":         true,
	"generate-content": true,
}

// protocolPreference is the deterministic order used when a model declares
// several protocols and none is recommended.
var protocolPreference = []string{"chat-completions", "responses", "messages", "generate-content"}

// modelEntry is one v2 registry model. Only the fields gogen consumes are
// modelled; the raw registry body is cached verbatim, so unmodelled fields
// survive on disk.
type modelEntry struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Limit       Limit  `json:"limit"`
	// Reference: capabilities.reasoning.effort (v1's reasoning_options array
	// was replaced by this shape; the effort sets were verified identical for
	// every overlapping model).
	Capabilities struct {
		Reasoning struct {
			Effort []string `json:"effort"`
		} `json:"reasoning"`
	} `json:"capabilities"`
	// Reference: cost.text.input.price / cost.text.output.price /
	// cost.text.input.cache.read (v1 had the flat cost.input/output/cache_read).
	Cost struct {
		Text struct {
			Input struct {
				Price float64 `json:"price"`
				Cache struct {
					Read float64 `json:"read"`
				} `json:"cache"`
			} `json:"input"`
			Output struct {
				Price float64 `json:"price"`
			} `json:"output"`
		} `json:"text"`
	} `json:"cost"`
	// API declares the protocols the model speaks, each with its endpoint.
	API            map[string]apiEntry `json:"api"`
	RecommendedAPI string              `json:"recommended_api"`
}

// ReasoningEfforts returns the accepted reasoning_effort string values
// declared by the model's reasoning capability, in registry order. Null
// entries decode to "" and are skipped. Models with no effort control (toggle
// or budget only) yield an empty slice.
func (m modelEntry) ReasoningEfforts() []string {
	var out []string
	for _, v := range m.Capabilities.Reasoning.Effort {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// cost converts the nested v2 pricing to the flat public form.
func (m modelEntry) cost() *Cost {
	return &Cost{
		Input:     m.Cost.Text.Input.Price,
		Output:    m.Cost.Text.Output.Price,
		CacheRead: m.Cost.Text.Input.Cache.Read,
	}
}

// protocols returns the wire protocols the model declares, recommended first,
// restricted to the dialects gogen implements.
func (m modelEntry) protocols() []string {
	var out []string
	seen := make(map[string]bool, len(m.API))
	if supportedProtocols[m.RecommendedAPI] {
		if _, listed := m.API[m.RecommendedAPI]; listed {
			out = append(out, m.RecommendedAPI)
			seen[m.RecommendedAPI] = true
		}
	}
	for _, p := range protocolPreference {
		if seen[p] {
			continue
		}
		if _, listed := m.API[p]; listed {
			out = append(out, p)
		}
	}
	return out
}

type providerEntry struct {
	ID     string                `json:"id"`
	Name   string                `json:"name"`
	Models map[string]modelEntry `json:"models"`
}

// registry is the full models.dev response: map of providerID -> providerEntry.
type registry map[string]providerEntry

// Resolver fetches the models.dev registry once and answers lookups from memory.
type Resolver struct {
	mu   sync.RWMutex
	data registry
	// byBase indexes the registry the way callers query it: normalized
	// endpoint base URL → model ID → entry. A v2 model carries one endpoint
	// per protocol; every one of them indexes the same entry, so a configured
	// profile base URL matches whichever protocol it was copied from.
	byBase map[string]map[string]modelEntry
	// baseProvider maps a normalized base URL to the provider that declared
	// it (first provider ID in sorted order), for error messages and
	// diagnostics.
	baseProvider map[string]string
	fetchedAt    time.Time
	cachePath    string // optional on-disk cache, e.g. <project>/.gogen/models.json
	client       *http.Client
	refreshing   bool
	lastFail     time.Time
	url          string // empty means registryURL; overridden in tests
}

// offlineRegistry disables the DEFAULT registry download process-wide; see
// Offline.
var offlineRegistry atomic.Bool

// Offline stops every Resolver in this process from downloading the models.dev
// registry: they answer from the on-disk cache when it is fresh and otherwise
// miss, exactly as they would against an unreachable registry. A resolver
// pointed at an explicit URL (the tests in this package) is unaffected.
//
// Test binaries call this first. A unit test must not depend on the public
// registry, and every provider a test builds otherwise started its own ~13 MB
// download and parse — under the race detector that parsing dominated the run
// (four concurrent catalog unmarshals were in flight when a CI test binary hit
// its timeout). Call before creating resolvers.
func Offline() { offlineRegistry.Store(true) }

// CachePath returns <workingDir>/.gogen/models.json for a project-local
// models.dev registry cache.
func CachePath(workingDir string) string {
	if workingDir == "" {
		workingDir = "."
	}
	return filepath.Join(workingDir, ".gogen", "models.json")
}

// NewResolver creates a Resolver. cachePath may be empty to disable disk caching.
func NewResolver(cachePath string) *Resolver {
	return &Resolver{
		cachePath: cachePath,
		client:    &http.Client{Timeout: fetchTimeout},
	}
}

// SetCachePath updates the on-disk cache location. Existing in-memory data is
// cleared so the next lookup loads from the new path (or a background fetch).
func (r *Resolver) SetCachePath(path string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cachePath == path {
		return
	}
	r.cachePath = path
	r.data = nil
	r.byBase = nil
	r.baseProvider = nil
	r.fetchedAt = time.Time{}
	r.lastFail = time.Time{}
}

// Warm populates the registry, preferring the on-disk cache: a cache younger
// than cacheTTL is loaded and NO network request is made, so a restarting
// process reuses the cache it wrote moments ago. Only a missing, unreadable or
// stale cache starts a background fetch. Safe to call multiple times;
// concurrent refreshes coalesce. Call at startup so lookups hit memory soon.
func (r *Resolver) Warm() {
	if r == nil {
		return
	}
	// load() never performs network I/O inline and never waits on it: the
	// "not loaded yet" error only means a background refresh is in flight, so
	// it is expected (and irrelevant) here.
	_ = r.load()
}

// setDataLocked installs a registry that was just fetched from the network and
// rebuilds the base-URL index. Caller must hold r.mu for writing.
func (r *Resolver) setDataLocked(data registry) {
	r.setDataAtLocked(data, time.Now())
}

// setDataAtLocked is setDataLocked with an explicit fetch time, used for
// data read from the disk cache: fetchedAt comes from the cache file's mtime,
// so a restart inherits the age of the cache instead of pretending it was just
// downloaded.
// Caller must hold r.mu for writing.
func (r *Resolver) setDataAtLocked(data registry, fetchedAt time.Time) {
	r.data = data
	r.fetchedAt = fetchedAt
	r.lastFail = time.Time{}
	r.byBase = make(map[string]map[string]modelEntry, len(data))
	r.baseProvider = make(map[string]string, len(data))

	// Deterministic provider order: a (base URL, model) pair declared by two
	// providers must resolve the same way in every process. The first
	// provider ID in sorted order wins.
	ids := make([]string, 0, len(data))
	for id := range data {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := data[id]
		if p.ID == "" {
			p.ID = id
		}
		for modelID, m := range p.Models {
			if m.ID == "" {
				m.ID = modelID
			}
			for _, api := range m.API {
				base := normalizeURL(api.BaseURL)
				if base == "" {
					continue
				}
				models := r.byBase[base]
				if models == nil {
					models = make(map[string]modelEntry, 32)
					r.byBase[base] = models
				}
				if _, exists := models[modelID]; !exists {
					models[modelID] = m
				}
				if _, exists := r.baseProvider[base]; !exists {
					r.baseProvider[base] = p.ID
				}
			}
		}
	}
}

// load ensures r.data is populated from memory or disk. It never performs
// network I/O; a missing cache kicks off a background refresh and returns an
// error so the caller can fall back immediately.
func (r *Resolver) load() error {
	r.mu.RLock()
	if r.data != nil {
		stale := time.Since(r.fetchedAt) >= cacheTTL
		r.mu.RUnlock()
		if stale {
			r.refreshAsync()
		}
		return nil
	}
	r.mu.RUnlock()

	r.mu.Lock()
	if r.data != nil {
		stale := time.Since(r.fetchedAt) >= cacheTTL
		r.mu.Unlock()
		if stale {
			r.refreshAsync()
		}
		return nil
	}

	if diskData, diskMTime, diskErr := r.readDiskCache(); diskErr == nil && usableRegistry(diskData) {
		// fetchedAt follows the file's mtime: refreshAsync below then only
		// fetches when the cache is actually older than cacheTTL.
		r.setDataAtLocked(diskData, diskMTime)
		r.mu.Unlock()
		r.refreshAsync()
		return nil
	}
	r.mu.Unlock()

	r.refreshAsync()
	return fmt.Errorf("model registry not loaded yet")
}

// refreshAsync downloads the registry at most once at a time. Failures leave
// existing data untouched and apply failBackoff before the next attempt.
func (r *Resolver) refreshAsync() {
	// Offline (see Offline): a test binary must never reach the public
	// registry. Only the default endpoint is suppressed — a resolver pointed at
	// an explicit URL is a test's own business.
	if r.url == "" && offlineRegistry.Load() {
		return
	}
	r.mu.Lock()
	if r.refreshing {
		r.mu.Unlock()
		return
	}
	if r.data != nil && time.Since(r.fetchedAt) < cacheTTL {
		r.mu.Unlock()
		return
	}
	// Respect the fail-backoff window after a failed fetch so a dead endpoint
	// is not re-probed on every lookup (data present but stale included).
	if !r.lastFail.IsZero() && time.Since(r.lastFail) < failBackoff {
		r.mu.Unlock()
		return
	}
	r.lastFail = time.Time{}
	r.refreshing = true
	r.mu.Unlock()

	go func() {
		data, raw, err := r.fetchRemote()
		if err == nil && !usableRegistry(data) {
			// A response that parses but cannot answer any lookup (an empty
			// document, or a v1-shaped rollback) is a failed fetch: keeping
			// it would blank the registry for a whole TTL.
			err = fmt.Errorf("models.dev registry has no usable model api entries")
		}

		r.mu.Lock()
		if err != nil {
			r.refreshing = false
			r.lastFail = time.Now()
			r.mu.Unlock()
			return
		}
		r.setDataLocked(data)
		cachePath := r.cachePath
		r.mu.Unlock()
		// Persist outside the lock and clear the flag only AFTER the write:
		// refreshing is the completion signal callers (and tests) poll, so it
		// must not report the refresh done while its disk write is still in
		// flight.
		r.writeDiskCache(cachePath, raw)
		r.mu.Lock()
		r.refreshing = false
		r.mu.Unlock()
	}()
}

func (r *Resolver) endpoint() string {
	if r.url != "" {
		return r.url
	}
	return registryURL
}

// fetchRemote downloads the registry, returning both the parsed registry and
// the raw response body so the disk cache can store the registry verbatim.
func (r *Resolver) fetchRemote() (registry, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, r.endpoint(), nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("models.dev returned status %d", resp.StatusCode)
	}
	// Bound the download: the response is parsed and kept verbatim in memory
	// for the disk cache, so an unbounded registry (a broken or hostile
	// endpoint, a proxy error page that never ends) would exhaust the heap.
	// 32 MiB is ~2.5x the real v2 registry. An oversized response is a real
	// error, and the caller keeps whatever cache it already has.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, registryMaxBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read models.dev registry: %w", err)
	}
	if len(raw) > registryMaxBytes {
		return nil, nil, fmt.Errorf("models.dev registry response exceeds %d bytes; refusing to parse it", registryMaxBytes)
	}
	var reg registry
	if err := json.Unmarshal(raw, &reg); err != nil {
		return nil, nil, err
	}
	return reg, raw, nil
}

// readDiskCache reads the cache returned by writeDiskCache, also returning the
// file's mtime so the caller can age the loaded registry (see setDataAtLocked).
func (r *Resolver) readDiskCache() (registry, time.Time, error) {
	if r.cachePath == "" {
		return nil, time.Time{}, fmt.Errorf("no cache path configured")
	}
	f, err := os.Open(r.cachePath)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	// Stat the open file, not the path: atomic writes rename a fresh file into
	// place, so the handle guarantees bytes and mtime belong to one version.
	st, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, time.Time{}, err
	}
	var reg registry
	if err := json.Unmarshal(b, &reg); err != nil {
		return nil, time.Time{}, err
	}
	return reg, st.ModTime(), nil
}

// writeDiskCache persists the raw registry response at cachePath. The path is
// passed explicitly rather than read from r.cachePath so callers outside the
// lock cannot race with SetCachePath.
//
// raw is written verbatim rather than a re-marshal of the parsed registry:
// that skips a full marshal on every fetch and, more importantly, is lossless —
// any field this package does not model (unknown provider/model keys, new API
// fields) survives in the cache. A model without a usable api base URL is
// simply absent from the byBase index, which is the only place it could
// matter; filtering would force the marshal back.
func (r *Resolver) writeDiskCache(cachePath string, raw []byte) {
	if cachePath == "" || len(raw) == 0 {
		return
	}
	_ = ioutil.WriteFileAtomicNoSync(cachePath, raw, 0o644)
}

// normalizeURL strips a trailing slash so "https://x/v1" and "https://x/v1/"
// compare equal.
func normalizeURL(u string) string {
	return strings.TrimRight(strings.TrimSpace(u), "/")
}

// usableRegistry reports whether a parsed registry can answer lookups: at
// least one model declares an api base URL. A cache written by a gogen that
// fetched the v1 document (provider-level "api" URL, no per-model api) parses
// into the same Go types but produces an empty index, so it must be
// discarded and re-fetched instead of silently serving nothing until the TTL
// expires — the upgrade path must not change behavior for up to six hours.
func usableRegistry(reg registry) bool {
	for _, p := range reg {
		for _, m := range p.Models {
			for _, api := range m.API {
				if normalizeURL(api.BaseURL) != "" {
					return true
				}
			}
		}
	}
	return false
}

// lookup resolves a (base URL, model ID) pair against the loaded registry. It
// never blocks on the network: a cold registry returns an error while the
// background fetch runs.
func (r *Resolver) lookup(baseURL, modelID string) (modelEntry, string, error) {
	if err := r.load(); err != nil {
		return modelEntry{}, "", fmt.Errorf("loading model registry: %w", err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	base := normalizeURL(baseURL)
	models, ok := r.byBase[base]
	if !ok {
		return modelEntry{}, "", fmt.Errorf("no provider in models.dev registry matches base URL %q", baseURL)
	}
	m, ok := models[modelID]
	if !ok {
		return modelEntry{}, r.baseProvider[base], fmt.Errorf("provider %q found, but no entry for model %q", r.baseProvider[base], modelID)
	}
	return m, r.baseProvider[base], nil
}

// Resolve returns context limit, pricing, accepted reasoning-effort values,
// and the model description in a single registry lookup — callers that need
// several of these must resolve once here instead of probing the registry
// separately (redundant map lookups). The efforts slice is a fresh copy;
// like the returned *Cost, it must not be mutated by callers.
func (r *Resolver) Resolve(baseURL, modelID string) (Limit, *Cost, []string, string, error) {
	m, _, err := r.lookup(baseURL, modelID)
	if err != nil {
		return Limit{}, nil, nil, "", err
	}
	return m.Limit, m.cost(), m.ReasoningEfforts(), m.Description, nil
}

// Protocol returns the wire protocol a model MUST be served with when it
// cannot be served over chat completions. known reports whether the registry
// had an entry for (baseURL, modelID) at all — a known, chat-capable model
// returns ("", true), while an unknown model returns ("", false) so callers
// that try several endpoint spellings can move on to the next one.
//
// Automatic dialect detection deliberately never moves a chat-capable model
// off the chat dialect — that is the historical, most exercised path — and
// explicit configuration (a profile api or a per-model override) can pin any
// protocol regardless. The protocol is chosen as recommended_api when it is
// supported and listed, else the first supported protocol in preference
// order.
func (r *Resolver) Protocol(baseURL, modelID string) (protocol string, known bool) {
	m, _, err := r.lookup(baseURL, modelID)
	if err != nil {
		return "", false
	}
	protocols := m.protocols()
	for _, p := range protocols {
		if p == "chat-completions" {
			return "", true
		}
	}
	if len(protocols) == 0 {
		return "", true
	}
	return protocols[0], true
}

// ProviderID returns the models.dev provider ID that declared baseURL (first
// in sorted order on a collision). Used for diagnostics and tests.
func (r *Resolver) ProviderID(baseURL string) (string, bool) {
	if err := r.load(); err != nil {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.baseProvider[normalizeURL(baseURL)]
	return id, ok
}
