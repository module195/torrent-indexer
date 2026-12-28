package handler

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/monitoring"
	"github.com/module195/torrent-indexer/requester"
	"github.com/module195/torrent-indexer/schema"
)

// Only the run that made the response says where its time went: MISS has
// Server-Timing (and phases_ms in /indexers/multi), HIT, SHARED and BYPASS
// don't.
func TestServerTimingOnlyOnMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i := &Indexer{metrics: testMetricsOnce()}
		site := func(w http.ResponseWriter, r *http.Request) {
			m := phaseMeterFrom(r.Context())
			time.Sleep(400 * time.Millisecond)
			m.listingDone()
			for _, d := range []time.Duration{300, 700, 500} {
				done := m.time(stepPage)
				time.Sleep(d * time.Millisecond)
				done()
			}
			i.postProcessors = []PostProcessorFunc{func(_ *Indexer, _ *SearchQuery, ts []schema.IndexedTorrent) []schema.IndexedTorrent {
				time.Sleep(50 * time.Millisecond)
				return ts
			}}
			i.writeIndexerResults(w, r, "rede_torrent", []schema.IndexedTorrent{{Title: "A", InfoHash: "aaaa"}})
			// a page that outlives the response is not in it
			go func() {
				done := m.time(stepPage)
				time.Sleep(time.Minute)
				done()
			}()
		}
		rc := newTestResponseCache()
		h := rc.Wrap("rede_torrent", site)
		get := func(h http.HandlerFunc, q string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			h(rec, httptest.NewRequest(http.MethodGet, "/indexers/rede_torrent?q="+q, nil))
			return rec
		}

		first, second := get(h, "a"), get(h, "a")
		const want = "listing;dur=400, pages;dur=1500, post;dur=50, page_max;dur=700, imdb_max;dur=0, peers_max;dur=0"
		if got := first.Header().Get("Server-Timing"); got != want || first.Header().Get("X-Cache") != "MISS" {
			t.Errorf("first: %s, Server-Timing %q, want %q", first.Header().Get("X-Cache"), got, want)
		}
		if got := second.Header().Get("Server-Timing"); got != "" || second.Header().Get("X-Cache") != "HIT" {
			t.Errorf("second: %s, Server-Timing %q", second.Header().Get("X-Cache"), got)
		}

		shared := make(chan *httptest.ResponseRecorder, 2)
		for range 2 {
			go func() { shared <- get(h, "b") }()
		}
		for range 2 {
			if rec := <-shared; rec.Header().Get("X-Cache") != "SHARED" || rec.Header().Get("Server-Timing") != "" {
				t.Errorf("shared: %v", rec.Header())
			}
		}
		if rec := get((*ResponseCache)(nil).Wrap("rede_torrent", site), "c"); rec.Header().Get("X-Cache") != "BYPASS" || rec.Header().Get("Server-Timing") != "" {
			t.Errorf("cache off: %v", rec.Header())
		}

		multi := NewMultiHandler(map[string]http.HandlerFunc{"rede_torrent": h})
		wantPhases := map[string]int64{"listing": 400, "pages": 1500, "post": 50, "page_max": 700, "imdb_max": 0, "peers_max": 0}
		for _, cached := range []bool{false, true} {
			_, p := runMulti(t, multi, "/indexers/multi?q=d&indexers=rede_torrent")
			if got := p.Calls[0].PhasesMs; cached && got != nil || !cached && !maps.Equal(got, wantPhases) {
				t.Errorf("cached=%v (%s): phases_ms = %v", cached, p.Calls[0].Cache, got)
			}
		}
		time.Sleep(time.Hour) // the pages left behind
	})
}

func TestPhaseMeterPartialRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := func(marks func(*phaseMeter)) string {
			_, m := withPhaseMeter(context.Background())
			marks(m)
			return m.serverTiming()
		}
		wait := func() { time.Sleep(10 * time.Millisecond) }
		if got := run(func(*phaseMeter) { wait() }); got != "" {
			t.Errorf("nothing marked: %q", got)
		}
		const steps = ", page_max;dur=0, imdb_max;dur=0, peers_max;dur=0"
		// the site changed: no results to post-process
		if got := run(func(m *phaseMeter) { wait(); m.listingDone(); wait() }); got != "listing;dur=10, pages;dur=10, post;dur=0"+steps {
			t.Errorf("listing only: %q", got)
		}
		if got := run(func(m *phaseMeter) { wait(); m.pagesDone(); wait() }); got != "listing;dur=0, pages;dur=10, post;dur=10"+steps {
			t.Errorf("pages only: %q", got)
		}
		// outside the response cache there is no meter
		m := phaseMeterFrom(context.Background())
		m.listingDone()
		m.pagesDone()
		m.time(stepPage)()
	})
}

// Every indexer behind the response cache marks its listing.
func TestIndexersMarkTheirListing(t *testing.T) {
	saved := GlobalPostProcessors
	GlobalPostProcessors = nil
	t.Cleanup(func() { GlobalPostProcessors = saved })

	sites := map[string]struct {
		meta *IndexerMeta
		dir  string
	}{
		"bludv_ru":           {&bludvRu, "bludv_ru"},
		"rede_torrent":       {&rede_torrent, "rede_torrent"},
		"starck-filmes":      {&starck_filmes, "starck_filmes"},
		"betor":              {&betor, "betor"},
		"torrent-dos-filmes": {&torrent_dos_filmes, "torrent_dos_filmes"},
		"baixarapido":        {&baixarapido, "baixarapido"},
	}
	i := newPhasesTestIndexer()
	routes := IndexerRoutes(i, NewResponseCache(i, time.Minute), NewIndexerStats())
	for _, c := range ActiveIndexers {
		if c.cached != nil {
			continue // its own cache: not measured
		}
		s, ok := sites[c.Name]
		if !ok {
			t.Errorf("%s: add it to this test", c.Name)
			continue
		}
		html, err := os.ReadFile("testdata/" + s.dir + "/busca-vazia.html")
		if err != nil {
			t.Fatal(err)
		}
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(20 * time.Millisecond)
			_, _ = w.Write(html)
		}))
		t.Cleanup(site.Close)
		oldURL := s.meta.URL
		s.meta.URL = site.URL + "/"
		t.Cleanup(func() { s.meta.URL = oldURL })

		q := "tt1234567"
		if !c.SupportsIMDb {
			q = "matrix"
		}
		rec := httptest.NewRecorder()
		routes[c.Name](rec, httptest.NewRequest(http.MethodGet, "/indexers/"+c.Name+"?q="+q, nil))
		if p := parseServerTiming(rec.Header().Get("Server-Timing")); rec.Code != http.StatusOK || p["listing"] < 20 {
			t.Errorf("%s: status %d, Server-Timing %q", c.Name, rec.Code, rec.Header().Get("Server-Timing"))
		}
	}
}

// The slowest title page, IMDb lookup and seeders query of a real run.
func TestServerTimingSlowestSteps(t *testing.T) {
	saved := GlobalPostProcessors
	GlobalPostProcessors = nil
	t.Cleanup(func() { GlobalPostProcessors = saved })
	const delay = 60 * time.Millisecond

	oldPeers := redeTorrentPeers
	redeTorrentPeers = func(context.Context, *cache.Redis, *monitoring.Metrics, string, []string) (int, int, error) {
		time.Sleep(delay)
		return 0, 0, errors.New("no answer")
	}
	t.Cleanup(func() { redeTorrentPeers = oldPeers })
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(delay)
		_, _ = io.WriteString(w, `{"Response":"False","Error":"Movie not found!"}`)
	}))
	t.Cleanup(api.Close)
	oldAPI := omdbAPIURL
	omdbAPIURL = api.URL + "/"
	t.Cleanup(func() { omdbAPIURL = oldAPI })

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/filme/" {
			time.Sleep(delay)
			_, _ = io.WriteString(w, `<html><body><h1>Filme (2020)</h1><div class="info-pill"><time itemprop="datePublished">2020</time></div>
				<div class="download-row"><span class="download-name">1080p Dublado</span>
				<a href="magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c&dn=Filme.2020.1080p">Baixar</a></div></body></html>`)
			return
		}
		_, _ = io.WriteString(w, `<html><body><a class="cover-link" href="http://`+r.Host+`/filme/">x</a></body></html>`)
	}))
	t.Cleanup(site.Close)
	oldURL := rede_torrent.URL
	rede_torrent.URL = site.URL + "/"
	t.Cleanup(func() { rede_torrent.URL = oldURL })

	i := newPhasesTestIndexer()
	rec := httptest.NewRecorder()
	NewResponseCache(i, time.Minute).Wrap("rede_torrent", i.HandlerRedeTorrentIndexer)(rec, httptest.NewRequest(http.MethodGet, "/indexers/rede_torrent?q=filme", nil))
	p := parseServerTiming(rec.Header().Get("Server-Timing"))
	for _, step := range []string{stepPage, stepIMDb, stepPeers} {
		if p[step] < delay.Milliseconds() || p[step] > p["pages"] {
			t.Errorf("%s = %d ms of %v", step, p[step], p)
		}
	}
}

func newPhasesTestIndexer() *Indexer {
	r := cache.NewRedis()
	req := requester.NewRequester(nil, r, 2*time.Second)
	req.AllowPrivateHosts()
	i := NewIndexers(IndexersConfig{}, r, monitoring.NewMetrics(), req, nil, nil)
	i.store = newMemStore()
	return i
}
