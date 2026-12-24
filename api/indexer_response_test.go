package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/module195/torrent-indexer/schema"
)

func Test_writeIndexerResults(t *testing.T) {
	dropAll := func(_ *Indexer, _ *http.Request, _ []schema.IndexedTorrent) []schema.IndexedTorrent { return nil }
	i := &Indexer{postProcessors: []PostProcessorFunc{dropAll}}

	w := httptest.NewRecorder()
	i.writeIndexerResults(w, httptest.NewRequest("GET", "/indexers/x?q=a", nil), "x", []schema.IndexedTorrent{{Title: "a"}, {Title: "b"}})

	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// results must be [] (not null), and indexed_count counts what the site
	// listed before the filters, which the response cache relies on
	if string(got["results"]) != "[]" || string(got["count"]) != "0" || string(got["indexed_count"]) != "2" {
		t.Fatalf("body = %s", w.Body.String())
	}
}

func Test_buildEach(t *testing.T) {
	got := buildEach("test", []string{"a", "", "c", "panic", "e"}, func(idx int, s string) (schema.IndexedTorrent, bool) {
		if s == "panic" {
			panic("boom")
		}
		return schema.IndexedTorrent{Title: s}, s != ""
	})
	var titles []string
	for _, it := range got {
		titles = append(titles, it.Title)
	}
	// in item order, without the dropped and the panicking ones
	if strings.Join(titles, ",") != "a,c,e" {
		t.Fatalf("titles = %v", titles)
	}
}
