package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/module195/torrent-indexer/schema"
)

func Test_HandlerUnknownIndexer(t *testing.T) {
	rec := httptest.NewRecorder()
	HandlerUnknownIndexer(rec, httptest.NewRequest(http.MethodGet, "/indexers/bludv2?q=duna", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if msg, _ := body["error"].(string); rec.Code != http.StatusNotFound || !strings.Contains(msg, `"bludv2"`) || body["indexer_names"] != nil {
		t.Errorf("status = %d, body = %v; want 404 with an error naming the indexer", rec.Code, body)
	}

	rec = httptest.NewRecorder()
	HandlerUnknownIndexer(rec, httptest.NewRequest(http.MethodGet, "/indexers/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "indexer_names") {
		t.Errorf("/indexers/ = %d %s; want the root payload", rec.Code, rec.Body)
	}
}

func Test_audioFilterKeepsDualWithOnlyTheDubNamed(t *testing.T) {
	// The bludv_ru season pages list only "Português" for a Dual release.
	pt := []schema.Audio{schema.AudioPortuguese}
	torrents := []schema.IndexedTorrent{
		{Title: "Breaking Bad - 4ª Temporada (2011) 720p Dual Áudio - Douglasvip", Audio: pt},
		{Title: "Breaking Bad 4 Temporada BDRip 720p dublado - derew", Audio: pt},
		{Title: "One.Piece.S02.1080p.DUAL", Audio: []schema.Audio{schema.AudioPortuguese, schema.AudioJapanese}},
		{Title: "Individual.2020.1080p", Audio: pt},
	}
	for filter, want := range map[string]int{"eng": 1, "jpn": 1, "por": 4} {
		if got := FilterBy(nil, &SearchQuery{Audio: audioFilterTags(filter)}, torrents); len(got) != want {
			t.Errorf("audio=%s kept %v, want %d", filter, titlesOf(got), want)
		}
	}
}
