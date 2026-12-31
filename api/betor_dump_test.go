package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/module195/torrent-indexer/schema"
	meilisearch "github.com/module195/torrent-indexer/search"
)

func strPtr(s string) *string     { return &s }
func floatPtr(f float64) *float64 { return &f }

func TestBetorDumpTorrentBase32Hash(t *testing.T) {
	// base32 and hex forms of the same info hash
	it := betorDumpItem{
		TorrentName: "Filme Exemplo 2020 1080p",
		MagnetXT:    "urn:btih:RLUZYFPVNDF3LBYU7FAAR44XW6FCDDS2",
		MagnetURI:   "magnet:?xt=urn:btih:RLUZYFPVNDF3LBYU7FAAR44XW6FCDDS2&tr=udp://tracker.example:80",
		Size:        floatPtr(1500000000),
	}
	got, ok := betorDumpTorrent(it, nil)
	if !ok {
		t.Fatal("item dropped")
	}
	if got.InfoHash != "8ae99c15f568cbb58714f94008f397b78a218e5a" {
		t.Errorf("InfoHash = %q", got.InfoHash)
	}
	if got.Year != "2020" || got.Size != "1.40 GB" || len(got.Trackers) != 1 || got.Indexer != "betor" {
		t.Errorf("unexpected torrent: %+v", got)
	}
}

func TestBetorDumpTorrentYearFromProviderURLAndNoSize(t *testing.T) {
	it := betorDumpItem{
		TorrentName: "Sem Ano 720p",
		MagnetURI:   "magnet:?xt=urn:btih:8AE99C15F568CBB58714F94008F397B78A218E5A",
		ProviderURL: "https://site.example/sem-ano-2019-dublado/",
	}
	got, ok := betorDumpTorrent(it, nil)
	if !ok {
		t.Fatal("item without year or size must be kept")
	}
	if got.Year != "2019" {
		t.Errorf("Year = %q, want 2019", got.Year)
	}
	if got.InfoHash != "8ae99c15f568cbb58714f94008f397b78a218e5a" {
		t.Errorf("InfoHash = %q, want lowercase hex", got.InfoHash)
	}
	doc := compactTorrentDocument(got, imdbSourceBetor)
	for _, k := range []string{"size", "date", "files", "imdb"} {
		if _, ok := doc[k]; ok {
			t.Errorf("empty field %q must be left out of the document", k)
		}
	}
}

func TestBetorDumpSuspiciousIMDb(t *testing.T) {
	id := strPtr("tt15239678")
	names := []string{
		"Duna Parte 2 2024 1080p WEB-DL DUAL", "Duna Parte 2 2024 1080p WEB-DL DUAL",
		"Duna Parte Dois 720p", "Duna Parte Dois 720p",
		"Dune Part Two 2024 2160p HDR", "Dune Part Two 2024 2160p HDR",
		"Duna Parte 2 4K", "Duna Parte 2 4K",
		"Supergirl 2026 1080p",
	}
	var items []betorDumpItem
	for i, n := range names {
		items = append(items, betorDumpItem{
			IMDbID:      id,
			TorrentName: n,
			MagnetURI:   fmt.Sprintf("magnet:?xt=urn:btih:%040x", i+1),
		})
	}
	docs := betorDumpDocuments(items)
	if len(docs) != len(names) {
		t.Fatalf("got %d documents, want %d (nothing is dropped)", len(docs), len(names))
	}
	for _, d := range docs {
		_, hasIMDb := d["imdb"]
		isSupergirl := strings.HasPrefix(d["title"].(string), "Supergirl")
		if hasIMDb == isSupergirl {
			t.Errorf("%q: imdb present = %v", d["title"], hasIMDb)
		}
	}
}

func TestBetorDumpRunUpsertsWithPut(t *testing.T) {
	dump := `[{"imdb_id":null,"torrent_name":"Filme 2021","magnet_xt":"urn:btih:8AE99C15F568CBB58714F94008F397B78A218E5A",
		"magnet_uri":"magnet:?xt=urn:btih:8AE99C15F568CBB58714F94008F397B78A218E5A","provider_url":"p",
		"languages":["pt","en"],"torrent_size":null,"torrent_num_seeds":3,"torrent_num_peers":1}]`
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, dump)
	}))
	defer src.Close()

	var method string
	var docs []map[string]any
	meili := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/documents/fetch") {
			_, _ = io.WriteString(w, `{"results":[]}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/tasks") {
			_, _ = io.WriteString(w, `{"uid":0,"status":"succeeded","results":[],"total":0}`)
			return
		}
		method = r.Method
		_ = json.NewDecoder(r.Body).Decode(&docs)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"taskUid":0}`)
	}))
	defer meili.Close()

	s := &BetorDumpSync{URL: src.URL, Search: meilisearch.NewSearchIndexer(meili.URL, "", "torrents")}
	n, err := s.Run(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("Run = %d, %v", n, err)
	}
	if method != http.MethodPut {
		t.Errorf("method = %s, want PUT", method)
	}
	if docs[0]["id"] != "8ae99c15f568cbb58714f94008f397b78a218e5a" || docs[0]["seed_count"] != float64(3) {
		t.Errorf("unexpected document: %v", docs[0])
	}
}

// The document carries the bare IMDb ID and a numeric date, which the IMDb
// search filters and sorts on.
func Test_compactTorrentDocumentIMDbIDAndDate(t *testing.T) {
	date := time.Date(2026, 10, 30, 21, 0, 0, 0, time.FixedZone("BRT", -3*3600))
	doc := compactTorrentDocument(schema.IndexedTorrent{
		InfoHash: "aa",
		IMDB:     "https://www.imdb.com/pt/title/TT0096697/",
		Date:     date,
	}, imdbSourceSite)
	if doc["imdb_id"] != "tt0096697" || doc["date_ts"] != date.Unix() {
		t.Errorf("imdb_id=%v date_ts=%v", doc["imdb_id"], doc["date_ts"])
	}
	if doc := compactTorrentDocument(schema.IndexedTorrent{InfoHash: "bb"}, imdbSourceSite); doc["imdb_id"] != nil || doc["imdb_src"] != nil || doc["date_ts"] != nil {
		t.Errorf("empty fields must stay out: %v", doc)
	}
}

// The dump is decoded one entry at a time: entries with no magnet are not
// kept, and more useful entries than the cap fail the sync instead of the
// process. A 16 MiB dump of "{}" used to end in a fatal out-of-memory error
// (security audit 18/11).
func TestDecodeBetorDumpBounded(t *testing.T) {
	empties := "[" + strings.Repeat("{},", 1_000_000) + `{"magnet_xt":"urn:btih:8AE99C15F568CBB58714F94008F397B78A218E5A"}]`
	items, err := decodeBetorDump(strings.NewReader(empties), 10, 5000)
	if err != nil || len(items) != 1 {
		t.Fatalf("decode = %d items, %v; want 1 item", len(items), err)
	}

	many := "[" + strings.Repeat(`{"magnet_xt":"x"},`, 10) + `{"magnet_xt":"x"}]`
	if _, err := decodeBetorDump(strings.NewReader(many), 10, 5000); err == nil {
		t.Fatal("11 items over a cap of 10 must fail")
	}
	if items, err := decodeBetorDump(strings.NewReader(many), 11, 5000); err != nil || len(items) != 11 {
		t.Fatalf("decode = %d items, %v; want 11", len(items), err)
	}

	for _, bad := range []string{`{"magnet_xt":"x"}`, `[{"magnet_xt":"x"}`, ``} {
		if _, err := decodeBetorDump(strings.NewReader(bad), 10, 5000); err == nil {
			t.Errorf("decode(%q) must fail", bad)
		}
	}
}

// One entry with a huge "languages" array used to cost ~18x its size in
// memory (each "" became a 16-byte string header, plus slice growth): a 32
// MiB dump left 595 MiB live, so the 512 MiB body cap still allowed a fatal
// out-of-memory error (security review 02/12). Only the first entries are
// kept, each one short.
func TestDecodeBetorDumpLanguagesBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString(`[{"magnet_xt":"urn:btih:8AE99C15F568CBB58714F94008F397B78A218E5A","languages":["pt-br","en",`)
	b.WriteString(`"` + strings.Repeat("x", 10_000) + `"`)
	b.WriteString(strings.Repeat(`,""`, 1_000_000))
	b.WriteString(`]},{"magnet_xt":"x","languages":null},{"magnet_xt":"x"}]`)

	items, err := decodeBetorDump(strings.NewReader(b.String()), 10, 5000)
	if err != nil || len(items) != 3 {
		t.Fatalf("decode = %d items, %v; want 3", len(items), err)
	}
	langs := items[0].Languages
	if len(langs) != betorDumpMaxLanguages {
		t.Fatalf("kept %d languages, want %d", len(langs), betorDumpMaxLanguages)
	}
	if langs[0] != "pt-br" || langs[1] != "en" || len(langs[2]) != betorDumpMaxLanguageLen {
		t.Errorf("languages = %q...", langs[:3])
	}
	if items[1].Languages != nil || items[2].Languages != nil {
		t.Errorf("null or missing languages = %q, %q; want nil", items[1].Languages, items[2].Languages)
	}

	ok, err := decodeBetorDump(strings.NewReader(`[{"magnet_xt":"x","languages": [ "p\"t" , "en\\" ,"\u0070t"]},{"magnet_xt":"x","languages":[]}]`), 10, 5000)
	if err != nil || len(ok) != 2 {
		t.Fatalf("decode = %d items, %v; want 2", len(ok), err)
	}
	if got := strings.Join(ok[0].Languages, "|"); got != `p"t|en\|pt` || len(ok[1].Languages) != 0 {
		t.Errorf("languages = %q, %q", ok[0].Languages, ok[1].Languages)
	}

	for _, bad := range []string{`[{"magnet_xt":"x","languages":"pt"}]`, `[{"magnet_xt":"x","languages":[1]}]`, `[{"magnet_xt":"x","languages":[["pt"]]}]`} {
		if _, err := decodeBetorDump(strings.NewReader(bad), 10, 5000); err == nil {
			t.Errorf("decode(%s) must fail", bad)
		}
	}
}

// An empty dump is a broken file: recorded as a good sync, it would make
// /indexers/betor answer empty from the index for hours.
func TestBetorDumpEmptyIsNotASync(t *testing.T) {
	for _, body := range []string{
		`[]`,
		`[{},{"torrent_name":"no magnet"}]`,
		`[{"torrent_name":"x","magnet_uri":"junk"}]`,
	} {
		src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
		store := newMemStore()
		s := &BetorDumpSync{URL: src.URL, Interval: time.Hour, Store: store}
		if _, err := s.Run(context.Background()); err == nil {
			t.Errorf("%s: want an error", body)
		}
		if readBetorDumpRecord(context.Background(), store).indexed() {
			t.Errorf("%s: recorded as a good sync", body)
		}
		src.Close()
	}
}

// The catalog tags seasons with the film of the same name, and says so itself:
// item_type is "movie" and the torrent name has a season.
func TestBetorDumpSeasonsTaggedAsFilms(t *testing.T) {
	entry := func(hash int, id, kind, name string) string {
		return fmt.Sprintf(`{"imdb_id":%q,"item_type":%q,"torrent_name":%q,"magnet_uri":"magnet:?xt=urn:btih:%040x"}`, id, kind, name, hash)
	}
	items, err := decodeBetorDump(strings.NewReader("["+strings.Join([]string{
		entry(1, "tt0000001", "movie", "Stick S02E03 WEB-DL 1080p"),
		entry(2, "tt0000002", "tv", "Stick S02E04 WEB-DL 1080p"), // right first, wrong last
		entry(2, "tt0000001", "movie", "Stick S02E04 WEB-DL 1080p"),
		entry(3, "tt0000001", "movie", "Stick S02E05 WEB-DL 1080p"), // and the other way
		entry(3, "tt0000002", "tv", "Stick S02E05 WEB-DL 1080p"),
		entry(4, "tt0000001", "movie", "Stick 1988 DVDRip"), // the film itself
		entry(5, "tt0000003", "movie", "Fool Night S01 1080p"),
		entry(6, "tt0000003", "tv", "Fool Night S01 720p"), // the catalog also knows tt3 as a series
		entry(7, "tt0000004", "tv", "Dark S01 1080p"),      // the same, series first
		entry(8, "tt0000004", "movie", "Dark S02 1080p"),
		entry(9, "tt0000001", "movie", "Stick 1080p"), // both links are the film's
		entry(9, "tt0000001", "movie", "Stick S02E04 1080p"),
		entry(10, "tt0000001", "movie", "Stick 1988 BluRay"), // not a season: the last entry wins
		entry(10, "", "movie", "Stick 1988 BluRay"),
	}, ",")+"]"), 100, 100)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, d := range betorDumpDocuments(items) {
		got[strings.TrimLeft(d["id"].(string), "0")] = d["imdb_id"]
	}
	want := map[string]any{"1": nil, "2": "tt0000002", "3": "tt0000002", "4": "tt0000001", "5": "tt0000003", "6": "tt0000003",
		"7": "tt0000004", "8": "tt0000004", "9": nil, "a": nil}
	if !maps.Equal(got, want) {
		t.Errorf("imdb = %v, want %v", got, want)
	}
}

func Test_reSeasonName(t *testing.T) {
	for name, want := range map[string]bool{
		"Stick.S02E05.1080p": true, "Silo S03 1080p": true, "Lost 1x02 HDTV": true, "Sobrenatural 2016 11ª Temporada Completa": true,
		"100.Dias.1ªTemporada.2026": true, "Dark Temporada 2": true, "Dark 1° Temporada": true, "Dark.T01E02.720p": true, "The Blacklist S09": true,
		"Stick 1988 DVDRip x264": false, "Apollo 13 1995 1080p": false, "Class of 2000 S2": false, "Filme 1920x1080": false, "10x10 2018 BluRay": false, "Baixa Temporada 2012": false, "Us 2019 DTS5.1": false,
	} {
		if reSeasonName.MatchString(name) != want {
			t.Errorf("%q: want %v", name, want)
		}
	}
}

// The page of the site has the same wrong links as the dump.
func Test_parseBetorItem_seasonTaggedAsFilm(t *testing.T) {
	for _, c := range []struct{ kind, name, want string }{
		{"movie", "Stick S02E03 WEB-DL 1080p", ""},
		{"tv", "Stick S02E03 WEB-DL 1080p", "https://www.imdb.com/title/tt0000001/"},
		{"movie", "Stick 1988 DVDRip", "https://www.imdb.com/title/tt0000001/"},
	} {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(fmt.Sprintf(
			`<div data-torrent-name=%q data-item-type=%q data-item-imdb-id="tt0000001" data-torrent-num-seeds="1" data-torrent-magnet-uri="magnet:?xt=urn:btih:%040x"></div>`, c.name, c.kind, 1)))
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseBetorItem(context.Background(), &Indexer{}, doc.Find("div"))
		if err != nil || got.IMDB != c.want {
			t.Errorf("%s %s: imdb = %q, %v; want %q", c.kind, c.name, got.IMDB, err, c.want)
		}
	}
}
