package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
)

// Each site's own "no results" page (24/12/2026) is an empty search; the same
// request answered by any other site's page is a changed site.
func Test_checkListing_emptySearchPages(t *testing.T) {
	metas := map[string]IndexerMeta{
		"bludv_ru":           bludvRu,
		"rede_torrent":       rede_torrent,
		"starck_filmes":      starck_filmes,
		"torrent_dos_filmes": torrent_dos_filmes,
		"torrentfilmeshds":   torrentFilmesHDs,
		"baixarapido":        baixarapido,
		"betor":              betor,
	}
	other := loadFixtureDoc(t, "bludv2", "busca-homem.html")
	for dir, meta := range metas {
		file := "busca-vazia.html"
		if dir == "torrentfilmeshds" {
			file = "v2-busca-vazia.html"
		}
		if err := checkListing(context.Background(), meta, "1", loadFixtureDoc(t, dir, file), 0, 0); err != nil {
			t.Errorf("%s: empty search reported as a failure: %v", dir, err)
		}
		err := checkListing(context.Background(), meta, "", other, 0, 0)
		var changed *siteChangedError
		if !errors.As(err, &changed) {
			t.Errorf("%s: unknown page accepted as an empty search (%v)", dir, err)
		}
	}
}

func Test_checkListing_rules(t *testing.T) {
	unknown, _ := goquery.NewDocumentFromReader(strings.NewReader("<html><body>outro tema</body></html>"))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	meta := IndexerMeta{URL: "https://site.example/", EmptyResults: ".vazio"}
	noSample := IndexerMeta{URL: "https://site.example/"}
	oldPosts := IndexerMeta{URL: "https://site.example/", EmptyResults: ".vazio", PostsWithoutMagnet: true}
	cases := []struct {
		name            string
		ctx             context.Context
		meta            IndexerMeta
		page            string
		links, torrents int
		fails           bool
	}{
		{"unknown page", context.Background(), meta, "1", 0, 0, true},
		{"unknown page past page 1", context.Background(), meta, "7", 0, 0, false},
		{"no sample of the empty page", context.Background(), noSample, "1", 0, 0, false},
		{"client gone", canceled, meta, "1", 0, 0, false},
		{"posts without magnets", context.Background(), noSample, "1", 3, 0, true},
		{"one announced title", context.Background(), meta, "1", 1, 0, false},
		{"known old posts", context.Background(), oldPosts, "1", 8, 0, false},
		{"results", context.Background(), meta, "1", 8, 1, false},
	}
	for _, c := range cases {
		if err := checkListing(c.ctx, c.meta, c.page, unknown, c.links, c.torrents); (err != nil) != c.fails {
			t.Errorf("%s: err = %v, want failure %v", c.name, err, c.fails)
		}
	}
}

// Through the route: three searches answered by a page the parser doesn't
// know take the indexer out; the site's own empty page doesn't.
func Test_changedSiteTurnsUnhealthy(t *testing.T) {
	// AddPublicTrackers would fetch the ranked tracker list from the internet and
	// keep it for the whole process, which changes the golden chain tests.
	saved := GlobalPostProcessors
	GlobalPostProcessors = nil
	t.Cleanup(func() { GlobalPostProcessors = saved })

	for _, c := range []struct {
		file    string
		healthy bool
	}{
		{"testdata/bludv2/busca-homem.html", false},
		{"testdata/torrentfilmeshds/v2-busca-vazia.html", true},
	} {
		html, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(html) }))
		i := newTfhdsTestIndexer(t, site)
		stats := NewIndexerStats()
		stats.started = time.Now().Add(-time.Hour)
		route := stats.Track("torrentfilmeshds", i.HandlerTorrentFilmesHDsIndexer)
		for k := range unhealthyAfter {
			w := httptest.NewRecorder()
			q := time.Now().Format("150405.000000") + strings.Repeat("x", k)
			route(w, withBypassToken(t, httptest.NewRequest(http.MethodGet, "/indexers/torrentfilmeshds?nocache=1&q=mudou"+q, nil)))
			wantStatus := http.StatusOK
			if !c.healthy {
				wantStatus = http.StatusInternalServerError
			}
			if w.Code != wantStatus || !json.Valid(w.Body.Bytes()) {
				t.Errorf("%s: status %d, body %s", c.file, w.Code, w.Body)
			}
		}
		if got := stats.Healthy("torrentfilmeshds"); got != c.healthy {
			t.Errorf("%s: healthy = %v, want %v", c.file, got, c.healthy)
		}
		site.Close()
	}
}
