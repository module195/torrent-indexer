package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	handler "github.com/module195/torrent-indexer/api"
	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/consts"
	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/magnet"
	"github.com/module195/torrent-indexer/monitoring"
	"github.com/module195/torrent-indexer/public"
	"github.com/module195/torrent-indexer/requester"
	meilisearch "github.com/module195/torrent-indexer/search"
	"github.com/module195/torrent-indexer/utils"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	str2duration "github.com/xhit/go-str2duration/v2"
)

// defaultBetorDumpURL is used when BETOR_DUMP=true and BETOR_DUMP_URL is empty.
const defaultBetorDumpURL = "https://catalogo-data.betor.top/items.json"

// maxQueryBytes caps each q value. Real titles are far shorter; without a cap
// a q near the 1 MiB request-line limit was scored against every result by
// the Jaccard similarity check, on /search, /indexers/<name> and
// /indexers/multi (security audit 18/11).
const maxQueryBytes = 512

// maxHeaderBytes caps the request line plus headers (net/http's default is
// 1 MiB). It leaves room for /indexers/multi with every indexer and
// multiMaxQueries values of q at maxQueryBytes.
const maxHeaderBytes = 64 << 10

// limitQueryMiddleware answers 400 to a request whose q is longer than
// maxQueryBytes, before any handler or post-processor sees it.
func limitQueryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, q := range r.URL.Query()["q"] {
			if len(q) > maxQueryBytes {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error": fmt.Sprintf("q longer than %d bytes", maxQueryBytes),
				})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// newHTTPServer builds a server with header/idle timeouts so slow or idle
// clients can't hold connections forever. No WriteTimeout: indexer requests
// may legitimately take long (FlareSolverr).
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
		IdleTimeout:       120 * time.Second,
	}
}

// shutdownTimeout is below the 10 s docker waits before killing the container.
const shutdownTimeout = 8 * time.Second

func main() {
	version := flag.Bool("version", false, "print the commit and the build time, and exit")
	flag.Parse()
	if *version {
		fmt.Println(consts.VersionLine())
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	redis := cache.NewRedis()
	searchIndex := meilisearch.NewSearchIndexer(os.Getenv("MEILISEARCH_ADDRESS"), os.Getenv("MEILISEARCH_KEY"), "torrents")
	if searchIndex.BaseURL != "" {
		// filter/sort settings for the IMDb search; Meilisearch may still be
		// starting, so it retries for a while without holding the start
		go func() {
			for attempt := 1; attempt <= 10; attempt++ {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err := searchIndex.EnsureSettings(ctx)
				cancel()
				if err == nil {
					logging.Info().Msg("Meilisearch index settings applied")
					return
				}
				logging.Warn().Err(err).Int("attempt", attempt).Msg("Failed to apply Meilisearch index settings")
				time.Sleep(time.Duration(attempt) * 5 * time.Second)
			}
		}()
	}
	var magnetMetadataAPI *magnet.MetadataClient
	if os.Getenv("MAGNET_METADATA_API_ENABLED") == "true" {
		timeout := time.Duration(utils.EnvInt("MAGNET_METADATA_API_TIMEOUT_SECONDS", 0)) * time.Second
		magnetMetadataAPI = magnet.NewClient(os.Getenv("MAGNET_METADATA_API_ADDRESS"), timeout, redis)
	}
	metrics := monitoring.NewMetrics()
	metrics.Register()

	timeoutFlaresolverrMilli := utils.EnvInt("FLARESOLVERR_TIMEOUT_SECONDS", 30) * 1000
	flaresolverrPoolSize := utils.EnvInt("FLARESOLVERR_POOL_SIZE", 5)

	flaresolverr := requester.NewFlareSolverr(os.Getenv("FLARESOLVERR_ADDRESS"), timeoutFlaresolverrMilli, flaresolverrPoolSize)
	prometheus.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "flaresolverr_sessions_available",
		Help: "Idle FlareSolverr sessions in the pool",
	}, func() float64 { return float64(flaresolverr.SessionsAvailable()) }))
	if t := utils.EnvInt("FLARESOLVERR_HEALTHCHECK_SECONDS", 0); t > 0 {
		logging.Info().Int("interval_seconds", t).Msg("Enabling FlareSolverr health check")
		flaresolverr.StartHealthCheck(time.Duration(t) * time.Second)
	}

	timeoutRequester := time.Duration(utils.EnvInt("REQUEST_TIMEOUT_MILLISECONDS", 5000)) * time.Millisecond
	req := requester.NewRequester(flaresolverr, redis, timeoutRequester)

	// get shot-lived and long-lived cache expiration from env
	shortLivedCacheExpiration, err := str2duration.ParseDuration(os.Getenv("SHORT_LIVED_CACHE_EXPIRATION"))
	if err == nil {
		logging.Info().Dur("expiration", shortLivedCacheExpiration).Msg("Setting short-lived cache expiration")
		req.SetShortLivedCacheExpiration(shortLivedCacheExpiration)
	} else if v := os.Getenv("SHORT_LIVED_CACHE_EXPIRATION"); v != "" {
		logging.Error().Err(err).Str("value", v).Msg("Failed to parse short-lived cache expiration; using 30m")
	}
	if v := os.Getenv("LONG_LIVED_CACHE_EXPIRATION"); v != "" {
		longLivedCacheExpiration, err := str2duration.ParseDuration(v)
		if err == nil {
			logging.Info().Dur("expiration", longLivedCacheExpiration).Msg("Setting long-lived cache expiration")
			redis.SetDefaultExpiration(longLivedCacheExpiration)
		} else {
			logging.Error().Err(err).Msg("Failed to parse long-lived cache expiration")
		}
	}

	icfg := handler.IndexersConfig{
		FallbackTitleEnabled: os.Getenv("FALLBACK_TITLE_ENABLED") == "true",
		TMDBReadToken:        strings.TrimSpace(os.Getenv("TMDB_API_READ_ACCESS_TOKEN")),
		TMDBAPIKey:           strings.TrimSpace(os.Getenv("TMDB_API_KEY")),
		OMDbAPIKey:           strings.TrimSpace(os.Getenv("OMDB_API_KEY")),
	}

	// Optional: load the betor catalog dump into Meilisearch on an interval.
	// BETOR_DUMP=false turns it off even with BETOR_DUMP_URL set; BETOR_DUMP=true
	// turns it on, using the default dump URL when BETOR_DUMP_URL is empty.
	dumpURL := os.Getenv("BETOR_DUMP_URL")
	dumpEnabled := dumpURL != ""
	if v := os.Getenv("BETOR_DUMP"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			dumpEnabled = b
		} else {
			logging.Error().Str("value", v).Msg("Invalid BETOR_DUMP; expected true or false")
		}
	}
	if dumpEnabled && dumpURL == "" {
		dumpURL = defaultBetorDumpURL
	}
	if dumpEnabled && searchIndex.BaseURL == "" {
		logging.Warn().Msg("Betor dump sync needs MEILISEARCH_ADDRESS; not starting it")
	} else if !dumpEnabled && dumpURL != "" {
		logging.Info().Msg("Betor dump sync disabled by BETOR_DUMP=false")
	}
	if dumpEnabled && searchIndex.BaseURL != "" {
		interval := 2 * time.Hour
		if v := os.Getenv("BETOR_DUMP_INTERVAL"); v != "" {
			if d, err := str2duration.ParseDuration(v); err == nil && d >= time.Minute {
				interval = d
			} else {
				logging.Error().Str("value", v).Msg("Invalid BETOR_DUMP_INTERVAL; using 2h")
			}
		}
		icfg.BetorDump = true
		logging.Info().Str("url", dumpURL).Dur("interval", interval).Msg("Enabling betor dump sync")
		(&handler.BetorDumpSync{URL: dumpURL, Interval: interval, Search: searchIndex, Store: redis, Metrics: metrics}).Start(ctx)
	}

	indexers := handler.NewIndexers(icfg, redis, metrics, req, searchIndex, magnetMetadataAPI)
	if os.Getenv("MANUAL_API_TOKEN") == "" {
		logging.Info().Msg("MANUAL_API_TOKEN is not set: POST /indexers/manual is disabled")
	}
	search := handler.NewMeilisearchHandler(searchIndex)

	// Phase 2 (opt-in): short-lived response cache + coalescing per indexer
	var respCache *handler.ResponseCache
	if v := os.Getenv("RESPONSE_CACHE_TTL"); v != "" {
		ttl, err := str2duration.ParseDuration(v)
		if err == nil && ttl > 0 {
			logging.Info().Dur("ttl", ttl).Msg("Enabling indexer response cache")
			respCache = handler.NewResponseCache(indexers, ttl)
		} else {
			logging.Error().Err(err).Str("value", v).Msg("Invalid RESPONSE_CACHE_TTL; response cache disabled")
		}
	}

	indexerMux := http.NewServeMux()
	metricsMux := http.NewServeMux()

	// Phase 3: per-indexer health/latency for /sources?v=2 (in-memory only)
	stats := handler.NewIndexerStats()
	prometheus.MustRegister(stats)
	indexerRoutes := handler.IndexerRoutes(indexers, respCache, stats)

	indexerMux.HandleFunc("/", handler.HandlerIndex)
	indexerMux.HandleFunc("/indexers/", handler.HandlerUnknownIndexer)
	for name, h := range indexerRoutes {
		indexerMux.HandleFunc("/indexers/"+name, h)
	}
	indexerMux.HandleFunc("/indexers/manual", handler.SkipUnsupportedQuery(
		handler.IndexerCapability{Name: "manual", SupportsText: true},
		handler.WithXCacheBypass(indexers.HandlerManualIndexer)))
	multi := handler.NewMultiHandler(indexerRoutes)
	multi.WarmCache = respCache != nil
	multi.CacheProbe = handler.MultiCacheProbe(respCache, indexers)
	multi.Stats = stats
	multi.Metrics = metrics
	indexerMux.Handle("/indexers/multi", multi)
	sources := handler.NewSourcesHandler(stats, searchIndex, handler.Features{
		Multi:         true,
		XCache:        true,
		ResponseCache: respCache != nil,
	})
	sources.BetorDump = indexers.BetorDumpStatus
	indexerMux.Handle("/sources", sources)
	indexerMux.HandleFunc("/search", search.SearchTorrentHandler)
	indexerMux.HandleFunc("/search/health", search.HealthHandler)
	indexerMux.HandleFunc("/search/stats", search.StatsHandler)
	indexerMux.Handle("/ui/", http.StripPrefix("/ui/", http.FileServer(http.FS(public.UIFiles))))
	loggedIndexerMux := logging.HTTPLoggingMiddleware(indexerMux)
	loggedIndexerMux = limitQueryMiddleware(loggedIndexerMux)

	metricsMux.Handle("/metrics", promhttp.Handler())

	metricsPort := os.Getenv("METRICS_PORT")
	if metricsPort == "" {
		metricsPort = "8081"
	}

	go func() {
		err := newHTTPServer(":"+metricsPort, metricsMux).ListenAndServe()
		if err != nil {
			panic(err)
		}
	}()

	port := os.Getenv("PORT")
	if port == "" {
		port = "7006"
	}

	logging.Info().Str("port", port).Msg("Server listening")
	if err := serveUntil(ctx, newHTTPServer(":"+port, loggedIndexerMux), shutdownTimeout); err != nil {
		logging.Fatal().Err(err).Msg("Server failed to start")
	}
	logging.Info().Msg("Server stopped")
}

// serveUntil serves until ctx ends, and then lets the requests in progress
// finish, up to timeout: a deploy used to cut them.
func serveUntil(ctx context.Context, srv *http.Server, timeout time.Duration) error {
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	logging.Info().Msg("Stopping: waiting for the requests in progress")
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := srv.Shutdown(stopCtx); err != nil {
		logging.Warn().Err(err).Msg("Requests cut by the shutdown")
	}
	return nil
}
