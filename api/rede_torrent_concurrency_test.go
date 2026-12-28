package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/monitoring"
)

// The seeders wait doesn't hold a page slot: with more titles than slots, every
// page is read while no tracker has answered yet, and the site never gets more
// than redeTorrentPageConcurrency requests at once.
func TestRedeTorrentPagesDontWaitForSeeders(t *testing.T) {
	const titles, limit = 20, 10 * time.Second
	var inflight, maxInflight, served atomic.Int32
	var fullOnce sync.Once
	full, allServed := make(chan struct{}), make(chan struct{})
	// a safety net, so that a broken handler fails instead of hanging
	giveUp, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.php" {
			_, _ = io.WriteString(w, `<html><body>`)
			for n := range titles {
				_, _ = fmt.Fprintf(w, `<a class="cover-link" href="http://%s/filme-%d/">x</a>`, r.Host, n)
			}
			_, _ = io.WriteString(w, `</body></html>`)
			return
		}
		n := inflight.Add(1)
		for m := maxInflight.Load(); n > m && !maxInflight.CompareAndSwap(m, n); m = maxInflight.Load() {
		}
		if n == redeTorrentPageConcurrency {
			fullOnce.Do(func() { close(full) })
		}
		// hold the first pages until every slot is in use
		select {
		case <-full:
		case <-giveUp.Done():
		}
		var id int
		_, _ = fmt.Sscanf(r.URL.Path, "/filme-%d/", &id)
		_, _ = io.WriteString(w, fmt.Sprintf(`<html><body><h1>Filme (2020)</h1><div class="info-pill"><time itemprop="datePublished">2020</time></div>
			<a href="https://www.imdb.com/title/tt1234567/">IMDb</a>
			<div class="download-row"><span class="download-name">1080p Dublado</span>
			<a href="magnet:?xt=urn:btih:%040x&dn=Filme.2020.1080p">Baixar</a></div></body></html>`, id+1))
		inflight.Add(-1)
		if served.Add(1) == titles {
			close(allServed)
		}
	}))
	t.Cleanup(site.Close)
	oldURL := rede_torrent.URL
	rede_torrent.URL = site.URL + "/"
	t.Cleanup(func() { rede_torrent.URL = oldURL })

	var early atomic.Int32
	oldPeers := redeTorrentPeers
	redeTorrentPeers = func(context.Context, *cache.Redis, *monitoring.Metrics, string, []string) (int, int, error) {
		select {
		case <-allServed:
		case <-giveUp.Done():
			early.Add(1)
		}
		return 1, 7, nil
	}
	t.Cleanup(func() { redeTorrentPeers = oldPeers })

	i := newPhasesTestIndexer()
	i.postProcessors = nil
	rec := httptest.NewRecorder()
	i.HandlerRedeTorrentIndexer(rec, httptest.NewRequest(http.MethodGet, "/indexers/rede_torrent?q=filme", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if n := early.Load(); n > 0 {
		t.Errorf("%d seeders queries ended before every page was read (%d of %d)", n, served.Load(), titles)
	}
	if got := maxInflight.Load(); got != redeTorrentPageConcurrency {
		t.Errorf("pages open at once = %d, want %d", got, redeTorrentPageConcurrency)
	}
	var body struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Count != titles {
		t.Errorf("count = %d, want %d", body.Count, titles)
	}
}
