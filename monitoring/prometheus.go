package monitoring

import (
	"github.com/prometheus/client_golang/prometheus"
)

type Metrics struct {
	IndexerDuration *prometheus.HistogramVec
	IndexerErrors   *prometheus.CounterVec
	IndexerRequests *prometheus.CounterVec
	CacheHits       *prometheus.CounterVec
	CacheMisses     *prometheus.CounterVec
	// tracker scrapes by outcome: seeders, no_seeders, failed
	PeerScrapes *prometheus.CounterVec
	// runs where the site listed nothing, before any filter
	IndexerEmpty *prometheus.CounterVec
	// /indexers/multi calls by state (ok, error, skipped, timeout, background) and reason
	MultiCalls *prometheus.CounterVec
	// when the last betor dump sync finished well
	BetorDumpLastSuccess prometheus.Gauge
}

func NewMetrics() *Metrics {
	return &Metrics{
		IndexerDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "indexer_duration_seconds",
			Help:    "Duration of indexer requests",
			Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 20, 30},
		}, []string{"indexer"}),
		IndexerErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "indexer_errors_total",
			Help: "Number of indexer errors",
		}, []string{"indexer"}),
		IndexerRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "indexer_requests_total",
			Help: "Number of indexer requests",
		}, []string{"indexer"}),
		CacheHits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_hits_total",
			Help: "Number of cache hits",
		}, []string{"cache"}),
		CacheMisses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_misses_total",
			Help: "Number of cache misses",
		}, []string{"cache"}),
		PeerScrapes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "peer_scrapes_total",
			Help: "Tracker scrapes for seeders, by outcome",
		}, []string{"result"}),
		IndexerEmpty: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "indexer_empty_results_total",
			Help: "Indexer runs where the site listed no torrent, before the filters",
		}, []string{"indexer"}),
		MultiCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "multi_calls_total",
			Help: "Calls of /indexers/multi, by indexer, state and reason",
		}, []string{"indexer", "state", "reason"}),
		BetorDumpLastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "betor_dump_last_success_timestamp_seconds",
			Help: "Unix time of the last successful betor dump sync (0: none since start)",
		}),
	}
}

func (m *Metrics) Register() {
	prometheus.MustRegister(m.IndexerDuration)
	prometheus.MustRegister(m.IndexerErrors)
	prometheus.MustRegister(m.IndexerRequests)
	prometheus.MustRegister(m.CacheHits)
	prometheus.MustRegister(m.CacheMisses)
	prometheus.MustRegister(m.PeerScrapes)
	prometheus.MustRegister(m.IndexerEmpty)
	prometheus.MustRegister(m.MultiCalls)
	prometheus.MustRegister(m.BetorDumpLastSuccess)
}
