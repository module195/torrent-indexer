package handler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/monitoring"
	"github.com/module195/torrent-indexer/requester"
	"github.com/module195/torrent-indexer/schema"
	meilisearch "github.com/module195/torrent-indexer/search"
)

// memMeili keeps documents in memory and answers the calls the betor sync and
// route make: upsert (PUT merges fields), documents/fetch and search with the
// imdb_id/betor_dump filter.
type memMeili struct {
	mu      sync.Mutex
	docs    map[string]map[string]any // nil: the index doesn't exist
	upserts int                       // documents received by PUT
	fail    map[string]int            // path suffix -> status
	tasks   []string                  // status of each upsert's task
	status  string                    // of new tasks; "" is succeeded

	search *meilisearch.SearchIndexer
}

func newMemMeili(t *testing.T, docs ...map[string]any) *memMeili {
	t.Helper()
	m := &memMeili{fail: map[string]int{}}
	if docs != nil {
		m.docs = map[string]map[string]any{}
		for _, d := range docs {
			m.docs[d["id"].(string)] = d
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	m.search = meilisearch.NewSearchIndexer(srv.URL, "", "torrents")
	return m
}

var reFakeFilter = regexp.MustCompile(`^imdb_id = "(tt\d+)" AND betor_dump = true$`)

func (m *memMeili) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for suffix, status := range m.fail {
		if strings.HasSuffix(r.URL.Path, suffix) {
			http.Error(w, `{"code":"internal"}`, status)
			return
		}
	}
	if r.Method == http.MethodPatch { // settings
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if uid, ok := strings.CutPrefix(r.URL.Path, "/tasks/"); ok {
		k, _ := strconv.Atoi(uid)
		_ = json.NewEncoder(w).Encode(map[string]any{"uid": k, "status": m.tasks[k]})
		return
	}
	if r.URL.Path == "/tasks" {
		bad := []map[string]any{}
		for _, uid := range strings.Split(r.URL.Query().Get("uids"), ",") {
			k, _ := strconv.Atoi(uid)
			if slices.Contains(strings.Split(r.URL.Query().Get("statuses"), ","), m.tasks[k]) {
				bad = append(bad, map[string]any{"uid": k, "error": map[string]any{"message": "disk full"}})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": bad, "total": len(bad)})
		return
	}
	if r.Method == http.MethodPut {
		var docs []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&docs); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if m.docs == nil {
			m.docs = map[string]map[string]any{}
		}
		m.upserts += len(docs)
		for _, d := range docs {
			id := d["id"].(string)
			if m.docs[id] == nil {
				m.docs[id] = map[string]any{}
			}
			for k, v := range d {
				m.docs[id][k] = v
			}
		}
		m.tasks = append(m.tasks, cmp.Or(m.status, "succeeded"))
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprintf(w, `{"taskUid":%d,"status":"enqueued"}`, len(m.tasks)-1)
		return
	}
	if m.docs == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"Index torrents not found.","code":"index_not_found","type":"invalid_request"}`)
		return
	}
	var req struct {
		IDs    []string `json:"ids"`
		Fields []string `json:"fields"`
		Limit  *int     `json:"limit"`
		Filter string   `json:"filter"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	limit := 20
	if req.Limit != nil {
		limit = *req.Limit
	}
	found := []map[string]any{}
	if strings.HasSuffix(r.URL.Path, "/documents/fetch") {
		for _, id := range req.IDs {
			d, ok := m.docs[id]
			if !ok {
				continue
			}
			picked := map[string]any{}
			for _, f := range req.Fields {
				if v, ok := d[f]; ok {
					picked[f] = v
				}
			}
			found = append(found, picked)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": found[:min(limit, len(found))]})
		return
	}
	filter := reFakeFilter.FindStringSubmatch(req.Filter)
	if filter == nil {
		http.Error(w, "unexpected search", http.StatusBadRequest)
		return
	}
	for _, d := range m.docs {
		if d["imdb_id"] == filter[1] && d["betor_dump"] == true {
			found = append(found, d)
		}
	}
	slices.SortFunc(found, func(a, b map[string]any) int {
		x, _ := a["date_ts"].(float64)
		y, _ := b["date_ts"].(float64)
		return cmp.Compare(y, x)
	})
	_ = json.NewEncoder(w).Encode(map[string]any{"hits": found[:min(limit, len(found))]})
}

func (m *memMeili) doc(id string) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.docs[id]
}

func (m *memMeili) upserted() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.upserts
}

// waitDoc waits for the background upsert of a scraped torrent.
func (m *memMeili) waitDoc(t *testing.T, id string) map[string]any {
	t.Helper()
	for range 200 {
		if d := m.doc(id); d != nil {
			return d
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("document %s never reached the index", id)
	return nil
}

func betorSample(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/betor/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// dumpServer serves body with an ETag and honors If-None-Match.
func dumpServer(t *testing.T, body, etag string) (url string, downloads *atomic.Int32) {
	t.Helper()
	downloads = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		downloads.Add(1)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, downloads
}

func putRecord(t *testing.T, store valueStore, rec betorDumpRecord) {
	t.Helper()
	raw, _ := json.Marshal(rec)
	if err := store.SetWithExpiration(context.Background(), betorDumpRecordKey, raw, time.Hour); err != nil {
		t.Fatal(err)
	}
}

// newBetorTestIndexer returns an indexer whose betor site is siteHTML, and how
// many requests the site got.
func newBetorTestIndexer(t *testing.T, siteHTML string, m *memMeili, store valueStore, dump bool) (*Indexer, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, siteHTML)
	}))
	t.Cleanup(site.Close)
	oldURL := betor.URL
	betor.URL = site.URL + "/"
	t.Cleanup(func() { betor.URL = oldURL })

	r := cache.NewRedis()
	req := requester.NewRequester(nil, r, 2*time.Second)
	req.AllowPrivateHosts()
	i := NewIndexers(IndexersConfig{BetorDump: dump}, r, monitoring.NewMetrics(), req, m.search, nil)
	i.store = store
	// AddPublicTrackers would go to the internet
	i.postProcessors = GlobalPostProcessors[:len(GlobalPostProcessors)-1]
	return i, &hits
}

func getBetor(t *testing.T, i *Indexer, query string) (int, Response) {
	t.Helper()
	w := httptest.NewRecorder()
	i.HandlerBetorIndexer(w, httptest.NewRequest(http.MethodGet, "/indexers/betor?"+query, nil))
	var res Response
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("body %q: %v", w.Body, err)
	}
	return w.Code, res
}

const (
	round6S1 = "01e139cb1c7ae1a6406a0ab577791768a540d872"
	round6S2 = "a1fb4ca41c6d07b58f518ebf467d511361cba0e9"
)

func TestBetorRouteAnswersFromTheDump(t *testing.T) {
	url, _ := dumpServer(t, betorSample(t, "dump-6-itens.json"), `"v1"`)
	m, store := newMemMeili(t), newMemStore()
	s := &BetorDumpSync{URL: url, Interval: 2 * time.Hour, Search: m.search, Store: store}
	if s.runLocked(context.Background()) != syncDone {
		t.Fatal("sync failed")
	}
	i, siteHits := newBetorTestIndexer(t, betorSample(t, "imdb-tt10919420.html"), m, store, true)
	sent := m.upserted()

	status, res := getBetor(t, i, "q=tt10919420")
	if status != http.StatusOK || res.Count != 2 || res.IndexedCount != 2 {
		t.Fatalf("status %d, count %d, indexed %d; want 200, 2, 2", status, res.Count, res.IndexedCount)
	}
	// newest first
	s1 := res.Results[0]
	if s1.InfoHash != round6S1 || res.Results[1].InfoHash != round6S2 {
		t.Errorf("order = %s, %s", s1.InfoHash, res.Results[1].InfoHash)
	}
	if s1.Size != "7.42 GB" || !s1.Date.Equal(time.Date(2025, 10, 19, 4, 4, 47, 102_000_000, time.UTC)) || s1.Indexer != "" {
		t.Errorf("size %q, date %v, indexer %q", s1.Size, s1.Date, s1.Indexer)
	}
	// the position is the index of the file in the torrent
	if len(s1.Files) != 12 || s1.Files[2].Path != "Round.6.S01E01.WEB-DL.1080p.x264.DUAL.5.1-SF.mkv" || s1.Files[11].Path != "STARCKFILMES.COM.url" {
		t.Errorf("files = %+v", s1.Files)
	}

	if status, res := getBetor(t, i, "q=tt0000001"); status != http.StatusOK || res.Count != 0 || res.Results == nil {
		t.Errorf("ID out of the catalog: status %d, %+v", status, res)
	}
	time.Sleep(50 * time.Millisecond)
	if n := siteHits.Load(); n != 0 {
		t.Errorf("the site got %d requests", n)
	}
	if n := m.upserted(); n != sent {
		t.Errorf("%d documents went back to the index", n-sent)
	}
}

func TestBetorRouteScrapesWhenTheIndexCannotAnswer(t *testing.T) {
	now := time.Now()
	current := betorDumpRecord{Format: betorDumpFormat, FullAt: now, SuccessAt: now}
	oldFormat := current
	oldFormat.Format--
	for _, c := range []struct {
		name  string
		dump  bool
		rec   *betorDumpRecord
		fail  bool
		query string
	}{
		{"dump off", false, &current, false, "q=tt10919420"},
		{"no sync yet", true, nil, false, "q=tt10919420"},
		{"documents of another format", true, &oldFormat, false, "q=tt10919420"},
		{"search fails", true, &current, true, "q=tt10919420"},
		{"listing", true, &current, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, store := newMemMeili(t, map[string]any{"id": "x"}), newMemStore()
			if c.rec != nil {
				putRecord(t, store, *c.rec)
			}
			if c.fail {
				m.fail["/search"] = http.StatusInternalServerError
			}
			i, siteHits := newBetorTestIndexer(t, betorSample(t, "imdb-tt10919420.html"), m, store, c.dump)
			status, res := getBetor(t, i, c.query)
			if status != http.StatusOK || res.Count == 0 || siteHits.Load() != 1 {
				t.Fatalf("status %d, count %d, site requests %d", status, res.Count, siteHits.Load())
			}
			if src := m.waitDoc(t, round6S1)["imdb_src"]; src != imdbSourceBetor {
				t.Errorf("imdb_src = %v, want betor", src)
			}
		})
	}
}

func TestBetorScrapeTellsEmptyFromChanged(t *testing.T) {
	item := func(n int, name string) string {
		return fmt.Sprintf(`<div class="item" data-torrent-name="%s" data-torrent-num-seeds="1" data-torrent-magnet-uri="magnet:?xt=urn:btih:%040x"></div>`, name, n)
	}
	unrelated := "<html><head><title>Duna Parte Dois - Catálogo BeTor</title></head><body>" +
		item(1, "Supergirl 2026") + item(2, "Moana 2026") + item(3, "Lupin S04") + "</body></html>"
	for _, c := range []struct {
		name, html string
		status     int
	}{
		{"known empty page", betorSample(t, "busca-vazia.html"), http.StatusOK},
		{"every item filtered out by relevance", unrelated, http.StatusOK},
		{"unknown page", "<html><body><main><h1>Outro tema</h1></main></body></html>", http.StatusInternalServerError},
	} {
		t.Run(c.name, func(t *testing.T) {
			i, _ := newBetorTestIndexer(t, c.html, newMemMeili(t), newMemStore(), false)
			if status, res := getBetor(t, i, "q=tt15239678"); status != c.status || res.Count != 0 {
				t.Errorf("status %d, count %d; want %d, 0", status, res.Count, c.status)
			}
		})
	}
}

func TestBetorDumpSkipsUnchangedFile(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	for _, c := range []struct {
		name string
		rec  *betorDumpRecord
		full bool
	}{
		{"first sync", nil, true},
		{"unchanged", &betorDumpRecord{Format: betorDumpFormat, FullAt: now.Add(-2 * time.Hour), SuccessAt: now.Add(-2 * time.Hour), Items: 6, ETag: `"v1"`}, false},
		{"changed", &betorDumpRecord{Format: betorDumpFormat, FullAt: now.Add(-2 * time.Hour), ETag: `"v0"`}, true},
		{"another format", &betorDumpRecord{Format: betorDumpFormat - 1, FullAt: now.Add(-2 * time.Hour), ETag: `"v1"`}, true},
		{"last full sync 25 h ago", &betorDumpRecord{Format: betorDumpFormat, FullAt: now.Add(-25 * time.Hour), SuccessAt: now.Add(-2 * time.Hour), ETag: `"v1"`}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			url, downloads := dumpServer(t, betorSample(t, "dump-6-itens.json"), `"v1"`)
			m, store := newMemMeili(t), newMemStore()
			if c.rec != nil {
				m = newMemMeili(t, map[string]any{"id": "x", "betor_dump": true})
				putRecord(t, store, *c.rec)
			}
			// the locks older binaries left must not skip the sync
			_ = store.SetWithExpiration(ctx, "betor-dump:lock", []byte("x"), 4*time.Hour)
			_ = store.SetWithExpiration(ctx, "betor-dump:lock:v2", []byte("x"), 4*time.Hour)
			s := &BetorDumpSync{URL: url, Interval: 2 * time.Hour, Search: m.search, Store: store}
			if s.runLocked(ctx) != syncDone {
				t.Fatal("sync failed")
			}
			// 6 entries, two of them of the same torrent
			wantDocs, wantDownloads := 5, int32(1)
			if !c.full {
				wantDocs, wantDownloads = 0, 0
			}
			if m.upserted() != wantDocs || downloads.Load() != wantDownloads {
				t.Errorf("%d documents, %d downloads; want %d, %d", m.upserted(), downloads.Load(), wantDocs, wantDownloads)
			}
			rec := readBetorDumpRecord(ctx, store)
			if !rec.indexed() || rec.SuccessAt.Before(now) || rec.FullAt.Before(now) == c.full || rec.Items != 6 || rec.ETag != `"v1"` {
				t.Errorf("record = %+v", rec)
			}
			if ttl := store.ttls[betorDumpRecordKey]; ttl != 7*24*time.Hour {
				t.Errorf("record kept for %v", ttl)
			}

			// it just ran: nothing is recorded
			before := *rec
			if s.runLocked(ctx) != syncDone {
				t.Fatal("a skipped sync is not a failure")
			}
			if after := readBetorDumpRecord(ctx, store); *after != before {
				t.Errorf("a skipped sync changed the record: %+v", after)
			}
		})
	}
}

// Until Meilisearch indexed what the sync sent there is no record, and the
// route keeps scraping.
func TestBetorDumpWaitsForMeilisearch(t *testing.T) {
	ctx := context.Background()
	url, _ := dumpServer(t, betorSample(t, "dump-6-itens.json"), `"v1"`)

	t.Run("still processing", func(t *testing.T) {
		m, store := newMemMeili(t), newMemStore()
		m.status = "processing"
		s := &BetorDumpSync{URL: url, Interval: 2 * time.Hour, Search: m.search, Store: store}
		done := make(chan bool, 1)
		go func() { done <- s.runLocked(ctx) == syncDone }()
		m.waitDoc(t, round6S1)

		i, siteHits := newBetorTestIndexer(t, betorSample(t, "imdb-tt10919420.html"), m, store, true)
		if status, res := getBetor(t, i, "q=tt10919420"); status != http.StatusOK || res.Count == 0 || siteHits.Load() != 1 {
			t.Errorf("status %d, count %d, site requests %d", status, res.Count, siteHits.Load())
		}
		select {
		case <-done:
			t.Fatal("the sync ended before its task")
		default:
		}
		if rec := readBetorDumpRecord(ctx, store); rec != nil {
			t.Errorf("record saved too early: %+v", rec)
		}

		m.mu.Lock()
		m.tasks[0] = "succeeded"
		m.mu.Unlock()
		if !<-done || !readBetorDumpRecord(ctx, store).indexed() {
			t.Fatal("the sync must end well once the task does")
		}
		if _, res := getBetor(t, i, "q=tt10919420"); res.Count != 2 || siteHits.Load() != 1 {
			t.Errorf("after the sync: count %d, site requests %d", res.Count, siteHits.Load())
		}
	})

	for _, c := range []struct {
		status  string
		timeout time.Duration
	}{{"failed", 0}, {"canceled", 0}, {"processing", 50 * time.Millisecond}, {"enqueued", 50 * time.Millisecond}} {
		t.Run("ends "+c.status, func(t *testing.T) {
			m, store := newMemMeili(t), newMemStore()
			m.status = c.status
			s := &BetorDumpSync{URL: url, Interval: 2 * time.Hour, Search: m.search, Store: store, ApplyTimeout: c.timeout}
			// neither the record nor the lock may stay
			if s.runLocked(ctx) != syncFailed || len(store.values) != 0 {
				t.Errorf("the sync must fail and leave nothing stored: %q", store.values)
			}
		})
	}

	// only the last of the tasks is polled; an earlier one may have failed
	m := newMemMeili(t)
	m.tasks = []string{"succeeded", "failed", "succeeded"}
	if err := m.search.WaitTasks(ctx, []int64{0, 1, 2}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("WaitTasks = %v", err)
	}
	if err := m.search.WaitTasks(ctx, []int64{0, 2}); err != nil {
		t.Errorf("WaitTasks = %v", err)
	}
}

func TestBetorDumpKeepsSiteIMDb(t *testing.T) {
	const n = 60 // more than Meilisearch's default page of 20
	hash := func(k int) string { return fmt.Sprintf("%040x", k+1) }
	var entries []string
	stored := []map[string]any{{"id": "unrelated"}}
	for k := range n {
		entries = append(entries, fmt.Sprintf(`{"imdb_id":"tt39375490","torrent_name":"The Boys S05E%02d","magnet_uri":"magnet:?xt=urn:btih:%s"}`, k+1, hash(k)))
		doc := map[string]any{"id": hash(k), "title": "x"}
		switch k % 4 {
		case 0: // a scraper found the IMDb
			doc["imdb"], doc["imdb_id"], doc["imdb_src"] = "https://www.imdb.com/title/tt1190634/", "tt1190634", "site"
		case 1: // stored before imdb_src existed
			doc["imdb"], doc["imdb_id"] = "https://www.imdb.com/title/tt0000009/", "tt0000009"
		case 2: // no IMDb
		case 3: // not stored
			continue
		}
		stored = append(stored, doc)
	}
	dump := "[" + strings.Join(entries, ",") + "]"

	url, _ := dumpServer(t, dump, `"v1"`)
	m := newMemMeili(t, stored...)
	s := &BetorDumpSync{URL: url, Interval: 2 * time.Hour, Search: m.search, Store: newMemStore()}
	if sent, err := s.Run(context.Background()); err != nil || sent != n {
		t.Fatalf("Run = %d, %v", sent, err)
	}
	for k := range n {
		id, src := "tt39375490", "betor"
		if k%4 == 0 {
			id, src = "tt1190634", "site"
		}
		d := m.doc(hash(k))
		if d["imdb_id"] != id || d["imdb_src"] != src || !strings.Contains(d["imdb"].(string), id) || d["betor_dump"] != true {
			t.Errorf("document %d = %v, want %s from %s", k, d, id, src)
		}
	}

	t.Run("read fails", func(t *testing.T) {
		m := newMemMeili(t, stored...)
		m.fail["/documents/fetch"] = http.StatusInternalServerError
		store := newMemStore()
		s := &BetorDumpSync{URL: url, Interval: 2 * time.Hour, Search: m.search, Store: store}
		if s.runLocked(context.Background()) != syncFailed || m.upserted() != 0 || len(store.values) != 0 {
			t.Errorf("the sync must fail before sending: %d documents, stored %q", m.upserted(), store.values)
		}
	})
	t.Run("no index", func(t *testing.T) {
		m := newMemMeili(t)
		s := &BetorDumpSync{URL: url, Search: m.search}
		if sent, err := s.Run(context.Background()); err != nil || sent != n || m.upserted() != n {
			t.Errorf("Run = %d, %v, %d documents", sent, err, m.upserted())
		}
	})
}

// The sync takes back a wrong IMDb it gave before, and only that one.
func TestBetorDumpClearsTheFilmIMDb(t *testing.T) {
	hash := func(k int) string { return fmt.Sprintf("%040x", k) }
	stored := func(k int, src any) map[string]any {
		return map[string]any{"id": hash(k), "size": "1 GB", "imdb": "https://www.imdb.com/title/tt0090073/", "imdb_id": "tt0090073", "imdb_src": src}
	}
	entry := `{"imdb_id":"tt0090073","item_type":"movie","torrent_name":"Stick S02E0%d","magnet_uri":"magnet:?xt=urn:btih:%s"}`
	url, _ := dumpServer(t, "["+fmt.Sprintf(entry, 1, hash(1))+","+fmt.Sprintf(entry, 2, hash(2))+","+fmt.Sprintf(entry, 3, hash(3))+"]", `"v1"`)
	m := newMemMeili(t, stored(1, "betor"), stored(2, "site"), stored(3, nil))
	s := &BetorDumpSync{URL: url, Search: m.search}
	if sent, err := s.Run(context.Background()); err != nil || sent != 3 {
		t.Fatalf("Run = %d, %v", sent, err)
	}
	if d := m.doc(hash(1)); d["imdb"] != nil || d["imdb_id"] != nil || d["imdb_src"] != nil || d["size"] != "1 GB" {
		t.Errorf("from betor: %v", d)
	}
	for k, from := range map[int]string{2: "a site", 3: "an unknown source"} {
		if d := m.doc(hash(k)); d["imdb_id"] != "tt0090073" {
			t.Errorf("from %s: %v", from, d)
		}
	}
}

// The same torrent with its hash in base32 and in hex is one document.
func TestBetorDumpBase32AndHexAreOneDocument(t *testing.T) {
	const files = `"torrent_files":["a.mkv"],"inserted_at":"2026-12-27 15:43:29.274000"`
	items, err := decodeBetorDump(strings.NewReader(`[
		{"torrent_name":"Filme 2020","magnet_uri":"magnet:?xt=urn:btih:RLUZYFPVNDF3LBYU7FAAR44XW6FCDDS2",`+files+`},
		{"torrent_name":"Filme 2020","magnet_uri":"magnet:?xt=urn:btih:8AE99C15F568CBB58714F94008F397B78A218E5A",`+files+`}]`), 10, 10)
	if err != nil {
		t.Fatal(err)
	}
	docs := betorDumpDocuments(items)
	if len(docs) != 1 || docs[0]["id"] != "8ae99c15f568cbb58714f94008f397b78a218e5a" || docs[0]["date_ts"] == nil {
		t.Errorf("documents = %v", docs)
	}
}

// Like TestDecodeBetorDumpLanguagesBounded, for the file list.
func TestDecodeBetorDumpFilesBounded(t *testing.T) {
	entry := `{"magnet_xt":"x","torrent_files":["a/` + strings.Repeat("é", 400) + `.mkv","b.mkv"` + strings.Repeat(`,""`, 1_000_000) + `]}`
	items, err := decodeBetorDump(strings.NewReader("["+entry+"]"), 10, 1000)
	if err != nil || len(items) != 1 {
		t.Fatalf("decode = %d items, %v", len(items), err)
	}
	files := items[0].Files
	if len(files) != maxListedFiles || cap(files) > 2*maxListedFiles || files[1] != "b.mkv" {
		t.Errorf("kept %d files (cap %d), second %q", len(files), cap(files), files[1])
	}
	if l := len(files[0]); l > betorDumpMaxPathLen || l < betorDumpMaxPathLen-2 || strings.ToValidUTF8(files[0], "?") != files[0] {
		t.Errorf("long path cut to %d bytes", l)
	}
	if _, err := decodeBetorDump(strings.NewReader("["+entry+","+entry+"]"), 10, 1500); err == nil {
		t.Error("more files than the cap must fail")
	}
}

// What a scraper sends to the index says its IMDb came from a site, also from
// torrentfilmeshds, which builds its own SearchQuery.
func TestScrapedIMDbIsFromSite(t *testing.T) {
	const hash = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	saved := GlobalPostProcessors
	GlobalPostProcessors = []PostProcessorFunc{SendToSearchIndexer}
	t.Cleanup(func() { GlobalPostProcessors = saved })
	oldPeers := torrentFilmesHDsPeers
	torrentFilmesHDsPeers = func(context.Context, *cache.Redis, *monitoring.Metrics, string, []string) (int, int, error) {
		return 1, 1, nil
	}
	t.Cleanup(func() { torrentFilmesHDsPeers = oldPeers })

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/post/" {
			_, _ = io.WriteString(w, `<html><body><h1>Filme (2020)</h1><a href="https://www.imdb.com/title/tt1234567/">IMDb</a>
				<a href="magnet:?xt=urn:btih:`+hash+`&dn=Filme.2020.1080p">Baixar</a></body></html>`)
			return
		}
		_, _ = io.WriteString(w, `<html><body><a class="film-card-link" href="http://`+r.Host+`/post/">x</a></body></html>`)
	}))
	defer site.Close()
	i := newTfhdsTestIndexer(t, site)
	m := newMemMeili(t)
	i.search = m.search
	w := httptest.NewRecorder()
	i.HandlerTorrentFilmesHDsIndexer(w, withBypassToken(t, httptest.NewRequest(http.MethodGet, "/indexers/torrentfilmeshds?nocache=1&q=origem"+time.Now().Format("150405.000000"), nil)))
	if d := m.waitDoc(t, hash); d["imdb_id"] != "tt1234567" || d["imdb_src"] != "site" {
		t.Errorf("torrentfilmeshds document = %v", d)
	}

	i.writeIndexerResults(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/indexers/x?q=a", nil), starck_filmes.Label,
		[]schema.IndexedTorrent{{Title: "a", InfoHash: "a1", IMDB: "https://www.imdb.com/title/tt7654321/"}, {Title: "b", InfoHash: "b1"}})
	if d := m.waitDoc(t, "a1"); d["imdb_src"] != "site" {
		t.Errorf("starck document = %v", d)
	}
	if d := m.waitDoc(t, "b1"); d["imdb_src"] != nil {
		t.Errorf("document without IMDb = %v", d)
	}
}

// slowStore hangs on every read, like a Redis that stopped answering.
type slowStore struct{ *memStore }

func (s slowStore) Get(context.Context, string) ([]byte, error) {
	time.Sleep(time.Second)
	return nil, context.DeadlineExceeded
}

func Test_sourcesBetorDump(t *testing.T) {
	synced := time.Date(2026, 12, 28, 1, 2, 3, 0, time.UTC)
	store := newMemStore()
	putRecord(t, store, betorDumpRecord{Format: betorDumpFormat, FullAt: synced, SuccessAt: synced, Items: 30751})
	for _, c := range []struct {
		name  string
		store valueStore
		on    bool
		want  string
	}{
		{"synced", store, true, `{"last_success_at":"2026-12-28T01:02:03Z","items":30751}`},
		{"dump off", store, false, ""},
		{"never synced", newMemStore(), true, ""},
		{"Redis hangs", slowStore{newMemStore()}, true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := NewSourcesHandler(NewIndexerStats(), nil, Features{})
			h.BetorDump = (&Indexer{config: IndexersConfig{BetorDump: c.on}, store: c.store}).BetorDumpStatus
			start := time.Now()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sources?v=2", nil))
			if d := time.Since(start); d > 600*time.Millisecond {
				t.Errorf("/sources took %v", d)
			}
			var body struct {
				Indexers []struct {
					Name string          `json:"name"`
					Dump json.RawMessage `json:"dump"`
				} `json:"indexers"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			for _, x := range body.Indexers {
				want := ""
				if x.Name == "betor" {
					want = c.want
				}
				if string(x.Dump) != want {
					t.Errorf("%s: dump = %s, want %q", x.Name, x.Dump, want)
				}
			}
		})
	}
}

// One item with no seeders in the catalog waits over half a second when no
// tracker answers: one after the other, a page with 30 of them took 17 s.
func TestBetorScrapeAsksTheTrackersAtTheSameTime(t *testing.T) {
	const n = 30
	var html strings.Builder
	html.WriteString("<html><head><title>Lupin - Catálogo BeTor</title></head><body>")
	for k := 1; k <= n; k++ {
		fmt.Fprintf(&html, `<div class="item" data-torrent-name="Lupin S04E%02d" data-torrent-magnet-uri="magnet:?xt=urn:btih:%040x"></div>`, k, k)
	}
	html.WriteString("</body></html>")

	var arrived atomic.Int32
	all, gaveUp := make(chan struct{}), make(chan struct{})
	var once sync.Once
	old := trackerPeers
	defer func() { trackerPeers = old }()
	trackerPeers = func(context.Context, *cache.Redis, *monitoring.Metrics, string, []string) (int, int, error) {
		if arrived.Add(1) == n {
			close(all)
		}
		select {
		case <-all:
			return 1, 2, nil
		case <-gaveUp:
		case <-time.After(5 * time.Second):
			once.Do(func() { close(gaveUp) })
		}
		return 0, 0, errors.New("the others did not come")
	}

	i, _ := newBetorTestIndexer(t, html.String(), newMemMeili(t), newMemStore(), false)
	status, res := getBetor(t, i, "q=tt15239678")
	if status != http.StatusOK || res.Count != n {
		t.Fatalf("status %d, count %d, want %d", status, res.Count, n)
	}
	for k, r := range res.Results {
		if r.SeedCount != 2 || !strings.HasPrefix(r.Title, fmt.Sprintf("Lupin S04E%02d", k+1)) {
			t.Fatalf("result %d = %q with %d seeders: order or seeders lost", k, r.Title, r.SeedCount)
		}
	}
}
