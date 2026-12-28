package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/requester"
	"github.com/module195/torrent-indexer/schema"
	meilisearch "github.com/module195/torrent-indexer/search"
	"github.com/prometheus/client_golang/prometheus"
)

// IndexerCapability is everything the service knows about one indexer: its
// route, which queries it can answer, its tier and its cache. Only betor,
// bludv_ru and torrent-dos-filmes accept IMDb IDs; the last two find one
// because their posts link the IMDb page and the WordPress search reads the
// post body. baixarapido ignores an ID and lists the latest posts.
type IndexerCapability struct {
	Name string
	// Label is the name shown to people (guindex passes it to AIOStreams).
	Label        string
	SupportsText bool
	SupportsIMDb bool
	Tier         IndexerTier
	// ReserveFor names the primary a reserve mirrors. /indexers/multi calls
	// the reserve only when that primary is not in the request or unhealthy.
	ReserveFor string
	// meta is the site the handler scrapes; its URL is published as "site".
	meta *IndexerMeta
	// handle answers GET /indexers/<Name>.
	handle func(*Indexer, http.ResponseWriter, *http.Request)
	// cached, when set, is the indexer's own result cache: its route skips
	// the response cache, and /indexers/multi asks it whether q is cached.
	cached func(*Indexer, context.Context, url.Values) bool
}

// IndexerTier says how /indexers/multi treats an indexer.
type IndexerTier string

const (
	// TierPrimary runs on every search and holds the response until it
	// answers (or the deadline passes).
	TierPrimary IndexerTier = "primary"
	// TierSecondary runs on every search but doesn't hold the response: once
	// the primaries are done it keeps going in the background, so its result
	// reaches the response cache for the next search.
	TierSecondary IndexerTier = "secondary"
	// TierReserve serves the same posts and magnets as its ReserveFor primary
	// (same backend on another domain), so it only runs as a fallback.
	TierReserve IndexerTier = "reserve"
)

// ActiveIndexers lists the indexers that have a route, in the order of
// "indexer_names". Primaries come first: the merge keeps size, date and details from the first
// indexer that has them, and clients read this order as priority.
//
// Tiers follow the 27/10/2026 comparison (RELATORIO-comparar-indexers.md):
// bludv_ru and torrent-dos-filmes publish the same posts with the same
// magnets, and so do rede_torrent and baixarapido. Out since 24/12/2026, with
// the parsers kept: bludv2, whose site hid the magnets (see bludv2.go), and
// comando_torrents, behind Cloudflare (see comando_torrents.go).
var ActiveIndexers = []IndexerCapability{
	{Name: "bludv_ru", Label: "BluDV", SupportsText: true, SupportsIMDb: true, Tier: TierPrimary,
		meta: &bludvRu, handle: (*Indexer).HandlerBludvRuIndexer},
	{Name: "rede_torrent", Label: "Rede Torrent", SupportsText: true, Tier: TierPrimary,
		meta: &rede_torrent, handle: (*Indexer).HandlerRedeTorrentIndexer},
	{Name: "starck-filmes", Label: "Starck Filmes", SupportsText: true, Tier: TierPrimary,
		meta: &starck_filmes, handle: (*Indexer).HandlerStarckFilmesIndexer},
	{Name: "betor", Label: "BeTor", SupportsIMDb: true, Tier: TierPrimary,
		meta: &betor, handle: (*Indexer).HandlerBetorIndexer},
	{Name: "torrentfilmeshds", Label: "Torrent Filmes HDs", SupportsText: true, Tier: TierSecondary,
		meta: &torrentFilmesHDs, handle: (*Indexer).HandlerTorrentFilmesHDsIndexer, cached: (*Indexer).TorrentFilmesHDsCached},
	{Name: "torrent-dos-filmes", Label: "Torrent dos Filmes", SupportsText: true, SupportsIMDb: true, Tier: TierReserve, ReserveFor: "bludv_ru",
		meta: &torrent_dos_filmes, handle: (*Indexer).HandlerTorrentDosFilmesIndexer},
	{Name: "baixarapido", Label: "Baixa Rápido", SupportsText: true, Tier: TierReserve, ReserveFor: "rede_torrent",
		meta: &baixarapido, handle: (*Indexer).HandlerBaixarApidoIndexer},
}

// IndexerNames lists ActiveIndexers by name, in order.
func IndexerNames() []string {
	names := make([]string, len(ActiveIndexers))
	for k, c := range ActiveIndexers {
		names[k] = c.Name
	}
	return names
}

// IndexerRoutes builds the handler of each active indexer, keyed by name: the
// site handler, timed by stats, behind the response cache (or the indexer's
// own cache, which sets X-Cache itself), answering an empty list to a query
// the indexer can't take. /indexers/multi calls these same handlers.
func IndexerRoutes(i *Indexer, rc *ResponseCache, stats *IndexerStats) map[string]http.HandlerFunc {
	routes := make(map[string]http.HandlerFunc, len(ActiveIndexers))
	for _, c := range ActiveIndexers {
		h := stats.Track(c.Name, func(w http.ResponseWriter, r *http.Request) { c.handle(i, w, r) })
		if c.cached != nil {
			h = WithXCacheBypass(h)
		} else {
			h = rc.Wrap(c.Name, h)
		}
		routes[c.Name] = SkipUnsupportedQuery(c, h)
	}
	return routes
}

// SkipUnsupportedQuery answers an empty list, without running next, to a q
// that c can't search for (an IMDb ID on a site without IDs, text on betor):
// the site would find nothing, and the request could cost a FlareSolverr
// session. An empty q (the latest posts) always goes through.
func SkipUnsupportedQuery(c IndexerCapability, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		if ok, _ := c.Supports(q); ok || strings.TrimSpace(q) == "" {
			next(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "BYPASS")
		_ = json.NewEncoder(w).Encode(Response{Results: []schema.IndexedTorrent{}})
	}
}

func capabilityFor(name string) (IndexerCapability, bool) {
	for _, c := range ActiveIndexers {
		if c.Name == name {
			return c, true
		}
	}
	return IndexerCapability{}, false
}

// Supports reports whether the indexer can answer q; when it can't, reason
// says why ("imdb_not_supported" or "text_not_supported").
func (c IndexerCapability) Supports(q string) (ok bool, reason string) {
	if _, isIMDb := IMDbIDFromQuery(q); isIMDb {
		if !c.SupportsIMDb {
			return false, "imdb_not_supported"
		}
		return true, ""
	}
	if !c.SupportsText {
		return false, "text_not_supported"
	}
	return true, ""
}

const (
	// statsWindow is how many recent successful runs feed p50_ms.
	statsWindow = 50
	// unhealthyAfter consecutive failed runs mark an indexer as unhealthy.
	unhealthyAfter = 3
	// healthRetryAfter is how long an unhealthy indexer stays out before it is
	// reported healthy again, so clients that skip unhealthy indexers retry
	// it. Each failed retry doubles the interval (5m, 10m, 20m, 40m) up to
	// healthRetryMax; a success resets the failure count. Failures that land
	// while the indexer is already out (clients still sending it on a stale
	// /sources view) are not retries and don't double it.
	healthRetryAfter = 5 * time.Minute
	healthRetryMax   = time.Hour
	// startupGrace keeps every indexer reported healthy right after start,
	// while FlareSolverr sessions and caches are still warming up, so a few
	// early 5xx don't take indexers out for the first retry interval.
	startupGrace = 2 * time.Minute
)

// retryAfter is how long an indexer with n consecutive failures stays out.
func retryAfter(n int) time.Duration {
	d := healthRetryAfter
	for i := unhealthyAfter; i < n && d < healthRetryMax; i++ {
		d *= 2
	}
	if d > healthRetryMax {
		return healthRetryMax
	}
	return d
}

type indexerStat struct {
	durations           []time.Duration // ring buffer of successful runs
	next                int
	consecutiveFailures int
	lastFailure         time.Time
}

// IndexerStats keeps a small in-memory view of how each indexer is doing, so
// /sources?v=2 can tell clients (guindex) which indexers are healthy and how
// long they usually take. Cached replays (X-Cache: HIT) are not counted.
type IndexerStats struct {
	mu      sync.Mutex
	byName  map[string]*indexerStat
	now     func() time.Time
	started time.Time
}

func NewIndexerStats() *IndexerStats {
	return &IndexerStats{byName: map[string]*indexerStat{}, now: time.Now, started: time.Now()}
}

// statusWriter passes everything through and remembers the status code.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Track records the outcome and duration of every GET served by next. The
// response itself is passed through untouched.
func (s *IndexerStats) Track(name string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			next(w, r)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next(sw, r)
		if sw.Header().Get("X-Cache") == "HIT" {
			// a cached replay says nothing about the site
			return
		}
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		ctx := r.Context()
		switch err := ctx.Err(); {
		case errors.Is(err, context.Canceled):
			// the client gave up; the run was cut short by it, not by the site
			return
		case errors.Is(err, context.DeadlineExceeded):
			// the run hit detachedRunTimeout: the site, or FlareSolverr
			// solving it, is too slow, which is a failure whatever was written
			status = http.StatusGatewayTimeout
		}
		if requester.IsUpstreamFailure(status) && !firstFailureInSearch(ctx, name) {
			// another query of the same /indexers/multi request already
			// counted this site's failure: one bad moment of the site is one
			// failure, however many queries the client sent
			return
		}
		s.record(name, status, time.Since(start))
	}
}

// failureGroupKey marks the requests of one /indexers/multi call, so Track
// counts at most one failure per indexer for it. guindex sends up to 3
// queries per search: counted one by one, a single 502 took an indexer out.
type failureGroupKey struct{}

type failureGroup struct {
	mu     sync.Mutex
	failed map[string]bool
}

// withFailureGroup returns ctx carrying a new failure group.
func withFailureGroup(ctx context.Context) context.Context {
	return context.WithValue(ctx, failureGroupKey{}, &failureGroup{failed: map[string]bool{}})
}

// firstFailureInSearch reports whether a failure of name should be recorded:
// always outside a failure group, only the first one inside it.
func firstFailureInSearch(ctx context.Context, name string) bool {
	g, ok := ctx.Value(failureGroupKey{}).(*failureGroup)
	if !ok {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failed[name] {
		return false
	}
	g.failed[name] = true
	return true
}

func (s *IndexerStats) record(name string, status int, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.byName[name]
	if st == nil {
		st = &indexerStat{}
		s.byName[name] = st
	}
	if requester.IsUpstreamFailure(status) {
		now := s.now()
		if st.consecutiveFailures >= unhealthyAfter && now.Sub(st.lastFailure) < retryAfter(st.consecutiveFailures) {
			// already out: this call came from a client with a stale view, not
			// from a retry, so it neither doubles the interval nor extends it
			return
		}
		st.consecutiveFailures++
		st.lastFailure = now
		if st.consecutiveFailures >= unhealthyAfter {
			logging.Warn().
				Str("indexer", name).
				Int("status", status).
				Int("consecutive_failures", st.consecutiveFailures).
				Dur("retry_after", retryAfter(st.consecutiveFailures)).
				Msg("indexer marked unhealthy")
		}
		return
	}
	if st.consecutiveFailures >= unhealthyAfter {
		logging.Info().
			Str("indexer", name).
			Int("previous_failures", st.consecutiveFailures).
			Msg("indexer healthy again")
	}
	st.consecutiveFailures = 0
	if status >= 400 {
		return
	}
	if len(st.durations) < statsWindow {
		st.durations = append(st.durations, d)
	} else {
		st.durations[st.next] = d
	}
	st.next = (st.next + 1) % statsWindow
}

// unhealthyFor reports how long st stays out; 0 means healthy. Callers hold s.mu.
func (s *IndexerStats) unhealthyFor(st *indexerStat, now time.Time) time.Duration {
	if st == nil || st.consecutiveFailures < unhealthyAfter || now.Sub(s.started) < startupGrace {
		return 0
	}
	return max(retryAfter(st.consecutiveFailures)-now.Sub(st.lastFailure), 0)
}

// Healthy reports whether name is currently offered as healthy in /sources?v=2.
// A nil IndexerStats reports every indexer healthy.
func (s *IndexerStats) Healthy(name string) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unhealthyFor(s.byName[name], s.now()) == 0
}

// IndexerStatus is one entry of the "indexers" list in /sources?v=2.
type IndexerStatus struct {
	Name                string `json:"name"`
	Label               string `json:"label,omitempty"` // name shown to people
	Site                string `json:"site,omitempty"`  // base URL of the scraped site
	SupportsText        bool   `json:"supports_text"`
	SupportsIMDb        bool   `json:"supports_imdb"`
	Tier                string `json:"tier"`                  // primary | secondary | reserve
	ReserveFor          string `json:"reserve_for,omitempty"` // the primary a reserve mirrors
	Healthy             bool   `json:"healthy"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	LastFailureAt       string `json:"last_failure_at,omitempty"` // RFC 3339, UTC
	P50Ms               *int64 `json:"p50_ms,omitempty"`          // absent until a run succeeded
	Samples             int    `json:"samples"`
	// RetryAfterS is set only while unhealthy: seconds until it is offered again.
	RetryAfterS *int64 `json:"retry_after_s,omitempty"`
	// Dump is set only for betor, with the dump sync on and a sync done.
	Dump *BetorDumpStatus `json:"dump,omitempty"`
}

// Snapshot returns the status of every active indexer, in ActiveIndexers order.
func (s *IndexerStats) Snapshot() []IndexerStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]IndexerStatus, 0, len(ActiveIndexers))
	for _, c := range ActiveIndexers {
		is := IndexerStatus{
			Name: c.Name, Label: c.Label, SupportsText: c.SupportsText, SupportsIMDb: c.SupportsIMDb,
			Tier: string(c.Tier), ReserveFor: c.ReserveFor, Healthy: true,
		}
		if c.meta != nil {
			is.Site = publicSiteURL(c.meta.URL)
		}
		if st := s.byName[c.Name]; st != nil {
			is.ConsecutiveFailures = st.consecutiveFailures
			if left := s.unhealthyFor(st, now); left > 0 {
				is.Healthy = false
				secs := int64((left + time.Second - 1) / time.Second)
				is.RetryAfterS = &secs
			}
			if !st.lastFailure.IsZero() {
				is.LastFailureAt = st.lastFailure.UTC().Format(time.RFC3339)
			}
			is.Samples = len(st.durations)
			if len(st.durations) > 0 {
				sorted := slices.Clone(st.durations)
				slices.Sort(sorted)
				p50 := sorted[len(sorted)/2].Milliseconds()
				is.P50Ms = &p50
			}
		}
		out = append(out, is)
	}
	return out
}

var (
	indexerHealthyDesc = prometheus.NewDesc("indexer_healthy",
		"1 when /sources?v=2 offers the indexer as healthy, 0 while it is out", []string{"indexer"}, nil)
	indexerFailuresDesc = prometheus.NewDesc("indexer_consecutive_failures",
		"Failed runs in a row of the indexer", []string{"indexer"}, nil)
)

// Describe and Collect make IndexerStats a prometheus.Collector, so /metrics
// shows the same health as /sources?v=2.
func (s *IndexerStats) Describe(ch chan<- *prometheus.Desc) {
	ch <- indexerHealthyDesc
	ch <- indexerFailuresDesc
}

func (s *IndexerStats) Collect(ch chan<- prometheus.Metric) {
	for _, st := range s.Snapshot() {
		healthy := 0.0
		if st.Healthy {
			healthy = 1
		}
		ch <- prometheus.MustNewConstMetric(indexerHealthyDesc, prometheus.GaugeValue, healthy, st.Name)
		ch <- prometheus.MustNewConstMetric(indexerFailuresDesc, prometheus.GaugeValue, float64(st.ConsecutiveFailures), st.Name)
	}
}

// Features advertises optional server capabilities in /sources?v=2.
type Features struct {
	Multi         bool `json:"multi"`          // GET /indexers/multi is available
	XCache        bool `json:"x_cache"`        // indexer routes send X-Cache
	ResponseCache bool `json:"response_cache"` // RESPONSE_CACHE_TTL is enabled
}

// meiliHealthTTL bounds how often /sources?v=2 probes Meilisearch.
const meiliHealthTTL = 60 * time.Second

// SourcesHandler serves /sources. Without "v=2" it is exactly HandlerIndex
// (what the catch-all "/" already answered for /sources). With "v=2" it adds
// "api_version", "indexers", "search" and "features" to the same payload.
type SourcesHandler struct {
	stats    *IndexerStats
	search   *meilisearch.SearchIndexer
	features Features
	// BetorDump, when set, gives the "dump" of the betor entry.
	BetorDump func(context.Context) *BetorDumpStatus

	meiliMu        sync.Mutex
	meiliHealthy   bool
	meiliCheckedAt time.Time
	meiliProbing   chan struct{} // closed when the running probe ends; nil if none
}

func NewSourcesHandler(stats *IndexerStats, si *meilisearch.SearchIndexer, f Features) *SourcesHandler {
	return &SourcesHandler{stats: stats, search: si, features: f}
}

func (h *SourcesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("v") != "2" {
		HandlerIndex(w, r)
		return
	}

	bw := &bufferedWriter{header: http.Header{}}
	HandlerIndex(bw, r)
	var base map[string]json.RawMessage
	if err := json.Unmarshal(bw.buf.Bytes(), &base); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	payload := make(map[string]any, len(base)+4)
	for k, v := range base {
		payload[k] = v
	}
	payload["api_version"] = 2
	indexers := h.stats.Snapshot()
	if h.BetorDump != nil {
		for k := range indexers {
			if indexers[k].Name == "betor" {
				indexers[k].Dump = h.BetorDump(r.Context())
			}
		}
	}
	payload["indexers"] = indexers
	payload["search"] = map[string]bool{"meilisearch": h.isMeiliHealthy()}
	payload["features"] = h.features

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

// meiliFirstProbeWait is how long /sources?v=2 waits for the very first
// Meilisearch probe. After that it never waits: a stale value is served and
// refreshed in the background, so a hanging Meilisearch (the probe waits up
// to 5 s) can't hold /sources, which guindex reads with a 1.5 s timeout.
const meiliFirstProbeWait = time.Second

// isMeiliHealthy reports whether Meilisearch is configured and answering,
// from a probe at most meiliHealthTTL old (or being refreshed). Concurrent
// callers share one probe.
func (h *SourcesHandler) isMeiliHealthy() bool {
	if h.search == nil || h.search.BaseURL == "" {
		return false
	}
	h.meiliMu.Lock()
	ok, checked := h.meiliHealthy, !h.meiliCheckedAt.IsZero()
	fresh := checked && time.Since(h.meiliCheckedAt) < meiliHealthTTL
	var probing chan struct{}
	if !fresh {
		if h.meiliProbing == nil {
			h.meiliProbing = make(chan struct{})
			go h.probeMeili(h.meiliProbing)
		}
		probing = h.meiliProbing
	}
	h.meiliMu.Unlock()
	if fresh || checked {
		return ok
	}
	select {
	case <-probing:
		h.meiliMu.Lock()
		defer h.meiliMu.Unlock()
		return h.meiliHealthy
	case <-time.After(meiliFirstProbeWait):
		return false
	}
}

func (h *SourcesHandler) probeMeili(done chan struct{}) {
	ok := h.search.IsHealthy()
	h.meiliMu.Lock()
	h.meiliHealthy, h.meiliCheckedAt = ok, time.Now()
	h.meiliProbing = nil
	h.meiliMu.Unlock()
	close(done)
}

// publicSiteURL is the indexer's base URL as /sources?v=2 shows it: scheme,
// host and path only, so credentials or a query in an INDEXER_<NAME>_URL
// override don't leak to anyone who can read /sources.
func publicSiteURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}
