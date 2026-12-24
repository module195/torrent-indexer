package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/magnet"
	"github.com/module195/torrent-indexer/schema"
	meilisearch "github.com/module195/torrent-indexer/search"
)

const packHash = "00000000000000000000000000000000000feed1"

func packTorrent() schema.IndexedTorrent {
	return schema.IndexedTorrent{
		Title: "Serie.S01.1080p", OriginalTitle: "Série 1ª Temporada", InfoHash: packHash,
		MagnetLink: "magnet:?xt=urn:btih:" + packHash + "&dn=Serie.S01.1080p",
	}
}

// slowMetadataAPI answers after release is closed, as the BitTorrent network
// would: late, and with the files sorted by size.
func slowMetadataAPI(t *testing.T, release <-chan struct{}) *magnet.MetadataClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_ = json.NewEncoder(w).Encode(magnet.MetadataResponse{
			Name: "Serie.S01.1080p-GRP", Size: 3 << 30,
			Files: []magnet.TorrentFile{
				{Path: "Serie.S01E02.mkv", Size: 2 << 30, Offset: 1 << 30},
				{Path: "Serie.S01E01.mkv", Size: 1 << 30, Offset: 0},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return magnet.NewClient(srv.URL, 0, cache.NewRedis())
}

// The search answers at once without the metadata, which then goes to the
// torrent's Meilisearch document.
func Test_missingMetadataDoesNotHoldTheSearch(t *testing.T) {
	docs := make(chan []map[string]any, 1)
	meili := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var d []map[string]any
		_ = json.Unmarshal(raw, &d)
		w.WriteHeader(http.StatusAccepted)
		docs <- d
	}))
	defer meili.Close()
	release := make(chan struct{})
	i := NewIndexers(IndexersConfig{}, nil, nil, nil, meilisearch.NewSearchIndexer(meili.URL, "", "torrents"), slowMetadataAPI(t, release))

	q := parseSearchQuery(context.Background(), url.Values{"q": {"serie"}})
	done := make(chan []schema.IndexedTorrent, 1)
	go func() { done <- FullfilMissingMetadata(i, q, []schema.IndexedTorrent{packTorrent()}) }()
	select {
	case got := <-done:
		if len(got) != 1 || got[0].Size != "" || got[0].Title != "Serie.S01.1080p" {
			t.Fatalf("first search = %+v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the search waited for the metadata")
	}

	close(release)
	select {
	case d := <-docs:
		if len(d) != 1 || d[0]["id"] != packHash || d[0]["size"] != "3.00 GB" {
			t.Fatalf("document = %v", d)
		}
		if _, ok := d[0]["title"]; ok {
			t.Error("the scraped title must be kept in the document")
		}
		raw, _ := json.Marshal(d[0]["files"])
		if s := string(raw); strings.Index(s, "S01E01") > strings.Index(s, "S01E02") {
			t.Errorf("files out of the torrent's order: %s", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("metadata never reached Meilisearch")
	}
}

// With Redis: the next search has the size and the files. Skipped where no
// Redis runs (CI).
func Test_storedMetadataFillsTheNextSearch(t *testing.T) {
	ctx := context.Background()
	rds := cache.NewRedis()
	if err := rds.SetWithExpiration(ctx, "test:ping", []byte("1"), time.Second); err != nil {
		t.Skip("no Redis:", err)
	}
	const key = "magnet_metadata:" + packHash
	_ = rds.Del(ctx, key)
	t.Cleanup(func() { _ = rds.Del(ctx, key) })
	release := make(chan struct{})
	close(release)
	i := NewIndexers(IndexersConfig{}, rds, nil, nil, nil, slowMetadataAPI(t, release))
	q := parseSearchQuery(context.Background(), url.Values{"q": {"serie"}})

	FullfilMissingMetadata(i, q, []schema.IndexedTorrent{packTorrent()})
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok, _ := rds.Exists(ctx, key); ok {
			break
		}
	}
	other := schema.IndexedTorrent{Title: "Outro", OriginalTitle: "Outro", Size: "1 GB"}
	got := FullfilMissingMetadata(i, q, []schema.IndexedTorrent{other, packTorrent()})
	if got[0].Title != "Outro" || got[0].Size != "1 GB" {
		t.Errorf("complete torrent changed or moved: %+v", got[0])
	}
	pack := got[1]
	if pack.Size != "3.00 GB" || len(pack.Files) != 2 || pack.Files[0].Path != "Serie.S01E01.mkv" || pack.Files[1].SizeBytes != 2<<30 {
		t.Errorf("second search = %+v", pack)
	}
}
