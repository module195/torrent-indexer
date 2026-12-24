package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/module195/torrent-indexer/monitoring"
	"github.com/module195/torrent-indexer/schema"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// statsWithout returns stats where the named indexers are unhealthy.
func statsWithout(names ...string) *IndexerStats {
	s := NewIndexerStats()
	s.started = time.Now().Add(-startupGrace)
	for _, n := range names {
		for range unhealthyAfter {
			s.record(n, http.StatusBadGateway, time.Second)
		}
	}
	return s
}

// A primary that is out used to run next to its reserves, costing time and
// FlareSolverr sessions for a page that would fail again.
func Test_multiSkipsUnhealthyPrimaryWithReserve(t *testing.T) {
	ok := fakeIndexer(schema.IndexedTorrent{Title: "A", InfoHash: "aaaa"})
	routes := map[string]http.HandlerFunc{
		"bludv_ru": ok, "torrent-dos-filmes": ok, "comando_torrents": ok, "starck-filmes": ok,
	}
	const all = "&indexers=bludv_ru,torrent-dos-filmes,comando_torrents,starck-filmes"
	reserves := []string{"torrent-dos-filmes", "comando_torrents"}
	for name, tt := range map[string]struct {
		out    []string
		target string
		want   map[string]string
	}{
		"text goes to the reserves": {
			[]string{"bludv_ru"}, "q=matrix" + all,
			map[string]string{"bludv_ru": "skipped:unhealthy", "torrent-dos-filmes": "ok:", "comando_torrents": "ok:"},
		},
		"no reserve in the request": {
			[]string{"bludv_ru"}, "q=matrix&indexers=bludv_ru",
			map[string]string{"bludv_ru": "ok:"},
		},
		"reserves out too": {
			append([]string{"bludv_ru"}, reserves...), "q=matrix" + all,
			map[string]string{"bludv_ru": "ok:"},
		},
		"primary without a reserve": {
			[]string{"starck-filmes"}, "q=matrix" + all,
			map[string]string{"starck-filmes": "ok:"},
		},
		"tiers=all": {
			[]string{"bludv_ru"}, "q=matrix&tiers=all" + all,
			map[string]string{"bludv_ru": "ok:"},
		},
	} {
		h := NewMultiHandler(routes)
		h.Stats = statsWithout(tt.out...)
		h.Metrics = monitoring.NewMetrics()
		_, p := runMulti(t, h, "/indexers/multi?deadline_ms=5000&"+tt.target)
		for _, c := range p.Calls {
			if want, ok := tt.want[c.Indexer]; ok && c.State+":"+c.Reason != want {
				t.Errorf("%s: %s = %s:%s, want %s", name, c.Indexer, c.State, c.Reason, want)
			}
		}
		if p.Partial {
			t.Errorf("%s: partial", name)
		}
	}
}

// A query only the primary supports still runs it, however unhealthy.
func Test_reserveCoversNeedsQuerySupport(t *testing.T) {
	h := NewMultiHandler(map[string]http.HandlerFunc{"baixarapido": fakeIndexer()})
	healthy := map[string]bool{"rede_torrent": false, "baixarapido": true}
	if !h.reserveCovers("rede_torrent", healthy, "matrix") {
		t.Error("baixarapido answers text for rede_torrent")
	}
	if capab, _ := capabilityFor("baixarapido"); !capab.SupportsIMDb && h.reserveCovers("rede_torrent", healthy, "tt0133093") {
		t.Error("baixarapido can't answer an IMDb id")
	}
}

// Names and errors come from outside: they must not become label values.
func Test_multiCallsMetricIsBounded(t *testing.T) {
	h := NewMultiHandler(map[string]http.HandlerFunc{
		"starck-filmes": func(w http.ResponseWriter, _ *http.Request) {
			writeJSONError(w, http.StatusInternalServerError, "erro com texto livre")
		},
	})
	h.Metrics = monitoring.NewMetrics()
	runMulti(t, h, "/indexers/multi?q=matrix&indexers=starck-filmes,inventado-1,inventado-2")
	want := `
# HELP multi_calls_total Calls of /indexers/multi, by indexer, state and reason
# TYPE multi_calls_total counter
multi_calls_total{indexer="starck-filmes",reason="",state="error"} 1
multi_calls_total{indexer="unknown",reason="unknown_indexer",state="skipped"} 2
`
	if err := testutil.CollectAndCompare(h.Metrics.MultiCalls, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

func Test_indexerStatsCollector(t *testing.T) {
	s := statsWithout("comando_torrents")
	if n := testutil.CollectAndCount(s); n != 2*len(ActiveIndexers) {
		t.Fatalf("%d metrics, want 2 per indexer", n)
	}
	for _, name := range []string{"indexer_healthy", "indexer_consecutive_failures"} {
		if problems, err := testutil.CollectAndLint(s, name); err != nil || len(problems) > 0 {
			t.Errorf("%s: %v %v", name, problems, err)
		}
	}
}

func Test_emptyRunIsCounted(t *testing.T) {
	i := &Indexer{metrics: monitoring.NewMetrics()}
	r := httptest.NewRequest(http.MethodGet, "/indexers/x?q=a", nil)
	i.writeIndexerResults(httptest.NewRecorder(), r, "x", nil)
	i.writeIndexerResults(httptest.NewRecorder(), r, "x", []schema.IndexedTorrent{{Title: "a"}})
	if n := testutil.ToFloat64(i.metrics.IndexerEmpty.WithLabelValues("x")); n != 1 {
		t.Errorf("empty runs = %v, want 1", n)
	}
}
