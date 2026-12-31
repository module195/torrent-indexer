package handler

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/utils"
	"github.com/xhit/go-str2duration/v2"
)

// detachedRunTimeout bounds a handler run that is detached from the request
// that started it: a shared run of the response cache, and a /indexers/multi
// sub-call that outlives its deadline. IndexerStats.Track reports a run cut by
// it as 504.
const detachedRunTimeout = 2 * time.Minute

// ResponseCache coalesces identical concurrent indexer requests and caches
// their final JSON for a short TTL (Phase 2, opt-in via RESPONSE_CACHE_TTL).
//
// The key is the indexer label plus the full, canonicalized query string, so a
// cached body is only ever replayed for a request with exactly the same
// parameters: the output is byte-for-byte what the handler would produce.
type ResponseCache struct {
	store   valueStore // nil: only coalesces
	indexer *Indexer
	ttl     time.Duration
	sf      singleflight.Group
}

func NewResponseCache(i *Indexer, ttl time.Duration) *ResponseCache {
	return &ResponseCache{store: i.store, indexer: i, ttl: ttl}
}

type capturedResponse struct {
	status      int
	contentType string
	timing      string // Server-Timing (see phaseMeter)
	body        []byte
}

// bufferedWriter is a minimal http.ResponseWriter that records the response.
type bufferedWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (b *bufferedWriter) Header() http.Header { return b.header }
func (b *bufferedWriter) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}
func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.buf.Write(p)
}

// WithXCacheBypass marks responses that were not served through the response
// cache with "X-Cache: BYPASS", so every indexer route sends X-Cache.
func WithXCacheBypass(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Cache", "BYPASS")
		next(w, r)
	}
}

// ttlEnvName is the per-indexer override of RESPONSE_CACHE_TTL, named like
// INDEXER_<NAME>_URL: "betor" -> RESPONSE_CACHE_TTL_BETOR,
// "torrent-dos-filmes" -> RESPONSE_CACHE_TTL_TORRENT_DOS_FILMES.
func ttlEnvName(label string) string {
	return "RESPONSE_CACHE_TTL_" + strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, label)
}

// ttlFor returns the cache TTL for one indexer: its RESPONSE_CACHE_TTL_<NAME>
// when set (0 turns the cache off for it), otherwise the global TTL.
func (rc *ResponseCache) ttlFor(label string) time.Duration {
	v := os.Getenv(ttlEnvName(label))
	if v == "" {
		return rc.ttl
	}
	if v == "0" {
		return 0
	}
	ttl, err := str2duration.ParseDuration(v)
	if err != nil || ttl < 0 {
		logging.Error().Err(err).Str("indexer", label).Str("value", v).Msg("Invalid per-indexer response cache TTL; using RESPONSE_CACHE_TTL")
		return rc.ttl
	}
	return ttl
}

// noCacheParam asks for a fresh run that skips the cached response (the new
// result still replaces it). It is not part of the cache key and is removed
// before the handler runs. "Cache-Control: no-cache" does the same.
const noCacheParam = "nocache"

// freshRequested reports whether r (with query q) asks to skip the cached
// response and may do so: only callers with "Authorization: Bearer
// <RESPONSE_CACHE_BYPASS_TOKEN>" may, since anyone else could force a new
// scrape of the source sites on every request. Without the variable nobody may.
func freshRequested(r *http.Request, q url.Values) bool {
	fresh := strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache")
	if vals, ok := q[noCacheParam]; ok {
		v := strings.ToLower(strings.TrimSpace(vals[0]))
		fresh = fresh || v == "" || v == "1" || v == "true"
	}
	if !fresh {
		return false
	}
	token := os.Getenv("RESPONSE_CACHE_BYPASS_TOKEN")
	if token == "" {
		return false
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// wantsFresh reports whether r asked to skip the cached response (and may,
// see freshRequested), and strips the nocache parameter from r so the key and
// the handler never see it.
func wantsFresh(r *http.Request) bool {
	q := r.URL.Query()
	fresh := freshRequested(r, q)
	if _, ok := q[noCacheParam]; ok {
		q.Del(noCacheParam)
		r.URL.RawQuery = q.Encode()
		r.RequestURI = r.URL.RequestURI()
	}
	return fresh
}

// cacheKeyParams are the query parameters the Wrap'd indexer handlers read
// (search, paging, post-processing filters and sort). Anything else is
// dropped from the request before the key is computed, so junk or repeated
// parameters cannot mint new cache keys (S-03, auditoria 2026-11-09). A
// handler that starts reading a new parameter must add it here (see SearchQuery).
var cacheKeyParams = map[string]bool{
	"q": true, "page": true, "filter_results": true, "min_similarity": true,
	"limit": true, "sortBy": true, "sortDirection": true, "audio": true,
	"year": true, "imdb": true, "quality": true, "season": true, "episode": true,
}

// canonicalQuery keeps only cacheKeyParams, each with its first value (the
// one url.Values.Get returns, which is what the handlers use).
func canonicalQuery(q url.Values) url.Values {
	out := url.Values{}
	for k, vs := range q {
		if cacheKeyParams[k] && len(vs) > 0 {
			out[k] = vs[:1]
		}
	}
	return out
}

// responseCacheKey is the key of the cached response of indexer label for the
// query q (nocache already removed), after canonicalQuery.
func responseCacheKey(label string, q url.Values) string {
	return cache.Key(cache.KindResp, label+":"+canonicalQuery(q).Encode(), "")
}

// Cached reports whether a response of indexer label for the query q is in
// the cache right now, so a Wrap'd call would answer from it. False when the
// cache is off for the indexer or Redis fails.
func (rc *ResponseCache) Cached(ctx context.Context, label string, q url.Values) bool {
	// same "0 = off" as ttlFor, without its log line on a bad value
	if rc == nil || rc.store == nil || os.Getenv(ttlEnvName(label)) == "0" {
		return false
	}
	ok, err := rc.store.Exists(ctx, responseCacheKey(label, q))
	return err == nil && ok
}

// MultiCacheProbe is the CacheProbe of /indexers/multi. An indexer with its
// own result cache is asked directly; the others go through rc, which may be
// nil (response cache off).
func MultiCacheProbe(rc *ResponseCache, i *Indexer) func(ctx context.Context, indexer string, q url.Values) bool {
	return func(ctx context.Context, indexer string, q url.Values) bool {
		if c, ok := capabilityFor(indexer); ok && c.cached != nil {
			return c.cached(i, ctx, q)
		}
		return rc.Cached(ctx, indexer, q)
	}
}

// Wrap returns next with response caching/coalescing for the given indexer.
// A nil receiver (feature disabled), or a per-indexer TTL of 0, only adds
// "X-Cache: BYPASS"; the body is whatever next writes. A MISS also says where
// the run spent its time, in Server-Timing (see phaseMeter).
func (rc *ResponseCache) Wrap(label string, next http.HandlerFunc) http.HandlerFunc {
	if rc == nil {
		return WithXCacheBypass(next)
	}
	ttl := rc.ttlFor(label)
	if ttl == 0 {
		logging.Info().Str("indexer", label).Msg("Response cache disabled for indexer")
		return WithXCacheBypass(next)
	}
	if ttl != rc.ttl {
		logging.Info().Str("indexer", label).Dur("ttl", ttl).Msg("Per-indexer response cache TTL")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			// the handlers read only the query, so any method is a search and
			// answers like a GET: run past the cache, a POST was a way around
			// RESPONSE_CACHE_BYPASS_TOKEN
			r = r.Clone(r.Context())
			r.Method, r.Body, r.ContentLength = http.MethodGet, http.NoBody, 0
		}
		fresh := wantsFresh(r)
		// the handler sees the same query the key is built from
		cq := canonicalQuery(r.URL.Query())
		r.URL.RawQuery = cq.Encode()
		r.RequestURI = r.URL.RequestURI()
		key := responseCacheKey(label, cq)

		if fresh {
			rc.indexer.metrics.CacheMisses.WithLabelValues("indexer_response_bypass").Inc()
		} else if body := rc.stored(r.Context(), key); len(body) > 0 {
			rc.indexer.metrics.CacheHits.WithLabelValues("indexer_response").Inc()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Cache", "HIT")
			_, _ = w.Write(body)
			return
		}
		if !fresh {
			rc.indexer.metrics.CacheMisses.WithLabelValues("indexer_response").Inc()
		}

		ch := rc.sf.DoChan(key, func() (out interface{}, err error) {
			// the handler runs here, outside the net/http goroutine, so its
			// panics are not recovered by the server: answer 502 instead
			defer func() {
				if r := recover(); r != nil {
					_ = utils.PanicError(r, "indexer handler "+label)
					out, err = capturedResponse{status: http.StatusBadGateway, contentType: "application/json", body: []byte(`{"error":"internal error"}`)}, nil
				}
			}()
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), detachedRunTimeout)
			defer cancel()
			ctx, meter := withPhaseMeter(ctx)
			bw := &bufferedWriter{header: http.Header{}}
			next(bw, r.Clone(ctx))
			timing := meter.serverTiming()
			if bw.status == 0 {
				bw.status = http.StatusOK
			}
			res := capturedResponse{status: bw.status, contentType: bw.header.Get("Content-Type"), timing: timing, body: bw.buf.Bytes()}
			if ttl, ok := responseCacheTTL(res, ttl); ok && rc.store != nil {
				if err := rc.store.SetWithExpiration(ctx, key, res.body, ttl); err != nil {
					logging.Error().Err(err).Str("indexer", label).Msg("Failed to cache indexer response")
				}
			}
			return res, nil
		})

		select {
		case out := <-ch:
			res := out.Val.(capturedResponse)
			if res.contentType != "" {
				w.Header().Set("Content-Type", res.contentType)
			}
			if out.Shared {
				w.Header().Set("X-Cache", "SHARED")
			} else {
				w.Header().Set("X-Cache", "MISS")
				if res.timing != "" {
					w.Header().Set("Server-Timing", res.timing)
				}
			}
			w.WriteHeader(res.status)
			_, _ = w.Write(res.body)
		case <-r.Context().Done():
			// client went away; the shared run keeps going for other waiters
		}
	}
}

// stored returns the cached body of key, nil when there is none.
func (rc *ResponseCache) stored(ctx context.Context, key string) []byte {
	if rc.store == nil {
		return nil
	}
	body, err := rc.store.Get(ctx, key)
	if err != nil {
		return nil
	}
	return body
}

// emptyResultTTL caps how long a response with no results is cached.
const emptyResultTTL = 2 * time.Minute

// responseCacheTTL says whether res may be cached and for how long. Responses
// with results get the full TTL. With no results, a page that listed torrents
// (indexed_count > 0) was real and everything was filtered out, so it gets a
// short TTL; a page that listed nothing may be a challenge or a transient
// site failure and is not cached at all.
func responseCacheTTL(res capturedResponse, full time.Duration) (time.Duration, bool) {
	if res.status != http.StatusOK {
		return 0, false
	}
	var probe struct {
		Count        int `json:"count"`
		IndexedCount int `json:"indexed_count"`
	}
	if json.Unmarshal(res.body, &probe) != nil {
		return 0, false
	}
	if probe.Count > 0 {
		return full, true
	}
	if probe.IndexedCount > 0 {
		if full < emptyResultTTL {
			return full, true
		}
		return emptyResultTTL, true
	}
	return 0, false
}
