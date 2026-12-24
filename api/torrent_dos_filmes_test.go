package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/monitoring"
	"github.com/module195/torrent-indexer/requester"
	"github.com/module195/torrent-indexer/schema"
)

// An IMDb search (page saved on 24/12/2026, reduced to its results) goes to
// the site in lowercase, and every post it lists is opened. The posts
// here have no magnet: one would scrape trackers, which loads the public
// tracker list into process-wide state other tests read.
func TestTorrentDosFilmesIMDbSearch(t *testing.T) {
	listing, err := os.ReadFile("testdata/torrent_dos_filmes/busca-imdb.html")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var searched string
	var posts []string
	var site *httptest.Server
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/" {
			searched = r.URL.Query().Get("s")
			_, _ = w.Write([]byte(strings.ReplaceAll(string(listing), "https://torrentdosfilmes-v2.xyz/", site.URL+"/")))
			return
		}
		posts = append(posts, r.URL.Path)
		_, _ = w.Write([]byte(`<html><body><article><div class="title"><h1>Round 6</h1></div></article></body></html>`))
	}))
	defer site.Close()
	old := torrent_dos_filmes.URL
	torrent_dos_filmes.URL = site.URL + "/"
	defer func() { torrent_dos_filmes.URL = old }()
	// AddPublicTrackers would load that list too, in the background
	chain := GlobalPostProcessors
	GlobalPostProcessors = nil
	defer func() { GlobalPostProcessors = chain }()

	rds := cache.NewRedis()
	req := requester.NewRequester(nil, rds, 2*time.Second)
	req.AllowPrivateHosts()
	i := NewIndexers(IndexersConfig{}, rds, monitoring.NewMetrics(), req, nil, nil)
	capab, _ := capabilityFor("torrent-dos-filmes")
	w := httptest.NewRecorder()
	SkipUnsupportedQuery(capab, i.HandlerTorrentDosFilmesIndexer)(w, httptest.NewRequest(http.MethodGet, "/indexers/torrent-dos-filmes?q=TT10919420", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if searched != "tt10919420" {
		t.Errorf("site searched for %q", searched)
	}
	slices.Sort(posts)
	if want := []string{"/round-6-2a-temporada-2024-26-12-2024/", "/round-6-3a-temporada-2025-27-06-2025/"}; !slices.Equal(posts, want) {
		t.Errorf("opened %v, want %v", posts, want)
	}
}

func Test_fillSearchedIMDB(t *testing.T) {
	const other = "https://www.imdb.com/title/tt0133093/"
	torrents := []schema.IndexedTorrent{{Title: "sem link"}, {Title: "com link", IMDB: other}}
	fillSearchedIMDB(torrents, "")
	if torrents[0].IMDB != "" {
		t.Errorf("a text search set %q", torrents[0].IMDB)
	}
	fillSearchedIMDB(torrents, "tt10919420")
	if torrents[0].IMDB != "https://www.imdb.com/title/tt10919420/" || torrents[1].IMDB != other {
		t.Errorf("links = %q, %q", torrents[0].IMDB, torrents[1].IMDB)
	}
}

// With bludv_ru down, an IMDb query used to have no other site than betor.
func TestIMDbQueryFallsBackToReserve(t *testing.T) {
	ok := fakeIndexer()
	h := NewMultiHandler(map[string]http.HandlerFunc{
		"bludv_ru": ok, "torrent-dos-filmes": ok, "comando_torrents": ok, "baixarapido": ok, "betor": ok,
	})
	h.Stats = NewIndexerStats()
	h.Stats.started = time.Now().Add(-startupGrace)
	state := func() map[string]string {
		_, p := runMulti(t, h, "/indexers/multi?q=tt10919420&indexers=bludv_ru,torrent-dos-filmes,comando_torrents,baixarapido,betor")
		out := map[string]string{}
		for _, c := range p.Calls {
			out[c.Indexer] = c.State + ":" + c.Reason
		}
		return out
	}
	if got := state(); got["torrent-dos-filmes"] != "skipped:reserve" {
		t.Errorf("bludv_ru healthy: %v", got)
	}
	for range unhealthyAfter {
		h.Stats.record("bludv_ru", http.StatusBadGateway, time.Second)
	}
	got := state()
	if got["torrent-dos-filmes"] != "ok:" || got["comando_torrents"] != "skipped:imdb_not_supported" || got["baixarapido"] != "skipped:imdb_not_supported" {
		t.Errorf("bludv_ru out: %v", got)
	}
}
