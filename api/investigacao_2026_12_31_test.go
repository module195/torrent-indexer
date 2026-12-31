package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/monitoring"
	"github.com/module195/torrent-indexer/requester"
	"github.com/module195/torrent-indexer/schema"
)

// Failures found in the 31/12/2026 investigation: each test fails without its
// fix.

// A post that answered 404 once must be read again, not hidden for the whole
// long-lived expiration.
func TestErrorPageIsNotKept(t *testing.T) {
	t.Setenv("REQUESTER_ALLOW_PRIVATE_HOSTS", "true")
	for _, coalesce := range []string{"false", "true"} {
		t.Run("coalesce="+coalesce, func(t *testing.T) {
			t.Setenv("REQUEST_COALESCE", coalesce)
			redis := testRedis(t)
			var status atomic.Int32
			status.Store(http.StatusNotFound)
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(int(status.Load()))
				_, _ = fmt.Fprintf(w, "<html><head><title>p</title></head><body><h1>%d</h1></body></html>", status.Load())
			}))
			defer site.Close()
			i := NewIndexers(IndexersConfig{}, redis, monitoring.NewMetrics(),
				requester.NewRequester(requester.NewFlareSolverr("", 1000, 1), redis, time.Second), nil, nil)
			link := site.URL + "/post/"
			for _, want := range []int{http.StatusNotFound, http.StatusOK} {
				status.Store(int32(want))
				doc, err := getDocument(context.Background(), i, link, "")
				if err != nil {
					t.Fatal(err)
				}
				if got := doc.Find("h1").Text(); got != fmt.Sprint(want) {
					t.Errorf("page = %s, want %d", got, want)
				}
			}
			// the good page is still kept
			status.Store(http.StatusNotFound)
			if doc, err := getDocument(context.Background(), i, link, ""); err != nil || doc.Find("h1").Text() != "200" {
				t.Errorf("the good page was not kept: %v", err)
			}
		})
	}
}

// ---------- betor dump ----------

func dumpSync(url string, m *memMeili, store valueStore) *BetorDumpSync {
	return &BetorDumpSync{URL: url, Interval: 2 * time.Hour, Search: m.search, Store: store}
}

// The process died during a sync: its lock stays, and the next one must run as
// soon as the lock expires, not wait for the interval.
func TestBetorDumpRunsAfterADeadReplica(t *testing.T) {
	url, _ := dumpServer(t, betorSample(t, "dump-6-itens.json"), `"v1"`)
	m, store := newMemMeili(t), newMemStore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if ok, _ := store.SetNX(ctx, betorDumpLockKey, []byte("dead"), betorDumpLockTTL); !ok {
		t.Fatal("lock")
	}
	s := dumpSync(url, m, store)
	if got := s.runLocked(ctx); got != syncBusy {
		t.Fatalf("outcome = %v, want busy", got)
	}
	s.BusyRetry = 10 * time.Millisecond
	s.Start(ctx)
	time.Sleep(50 * time.Millisecond)
	if n := m.upserted(); n != 0 {
		t.Fatalf("%d documents sent under another replica's lock", n)
	}
	_ = store.Del(ctx, betorDumpLockKey) // expired
	for deadline := time.Now().Add(3 * time.Second); !readBetorDumpRecord(ctx, store).indexed(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the sync never ran")
		}
	}
	if betorDumpLockTTL > time.Hour {
		t.Errorf("lock TTL = %v: a dead replica holds the sync for too long", betorDumpLockTTL)
	}
}

// The lock covers the run only, so a restart into a new document format syncs.
func TestBetorDumpReleasesLockAfterSuccess(t *testing.T) {
	ctx := context.Background()
	url, _ := dumpServer(t, betorSample(t, "dump-6-itens.json"), `"v1"`)
	m, store := newMemMeili(t), newMemStore()
	if got := dumpSync(url, m, store).runLocked(ctx); got != syncDone {
		t.Fatalf("outcome = %v", got)
	}
	if held, _ := store.Exists(ctx, betorDumpLockKey); held {
		t.Error("lock still held after the sync")
	}
	rec := *readBetorDumpRecord(ctx, store)
	rec.Format = betorDumpFormat - 1
	putRecord(t, store, rec)
	before := m.upserted()
	if got := dumpSync(url, m, store).runLocked(ctx); got != syncDone || m.upserted() == before {
		t.Errorf("outcome = %v, %d new documents; the older format must be sent again", got, m.upserted()-before)
	}
}

// Meilisearch lost its volume: the record must not keep the dump away.
func TestBetorDumpReloadsALostIndex(t *testing.T) {
	ctx := context.Background()
	url, _ := dumpServer(t, betorSample(t, "dump-6-itens.json"), `"v1"`)
	store := newMemStore()
	if got := dumpSync(url, newMemMeili(t), store).runLocked(ctx); got != syncDone {
		t.Fatalf("outcome = %v", got)
	}
	empty := newMemMeili(t)
	if got := dumpSync(url, empty, store).runLocked(ctx); got != syncDone || empty.upserted() == 0 {
		t.Errorf("outcome = %v, %d documents sent to the empty index", got, empty.upserted())
	}
	// Meilisearch down is not an empty index
	down := newMemMeili(t)
	down.fail["/search"] = http.StatusInternalServerError
	dumpSync(url, down, store).dropLostRecord(ctx)
	if !readBetorDumpRecord(ctx, store).indexed() {
		t.Error("a failing Meilisearch dropped the record")
	}
}

func TestDecodeBetorDumpSkipsBadEntries(t *testing.T) {
	good := `{"torrent_name":"Filme","magnet_xt":"urn:btih:8AE99C15F568CBB58714F94008F397B78A218E5A"}`
	goods := strings.TrimSuffix(strings.Repeat(good+",", 40), ",")
	for _, bad := range []string{
		`{"torrent_name":5,"magnet_xt":"x"}`, `5`, `"texto"`, `[]`,
		`{"magnet_xt":"x","torrent_size":"grande"}`, `{"magnet_xt":"x","languages":"pt"}`,
		`{"magnet_xt":"x","languages":[5]}`, `{"magnet_xt":"x","torrent_files":{"a":1}}`,
	} {
		items, err := decodeBetorDump(strings.NewReader("["+goods+","+bad+","+good+"]"), 1000, 1000)
		if err != nil || len(items) != 41 {
			t.Errorf("%s: %d items, %v; want the 41 good ones", bad, len(items), err)
		}
	}
	// a dump that changed shape, was cut or is not JSON still fails
	for name, dump := range map[string]string{
		"most entries bad": "[" + good + `,{"magnet_xt":5},{"magnet_xt":6}]`,
		"cut":              "[" + goods + `,{"magnet_xt":"x"`,
		"not JSON":         "[" + goods + ",<html>]",
	} {
		if _, err := decodeBetorDump(strings.NewReader(dump), 1000, 1000); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func Test_parseBetorLanguagesKeepsAll(t *testing.T) {
	got := parseBetorLanguages("pt-BR,ja,pt-PT,fr,zz")
	want := []schema.Audio{schema.AudioPortuguese, schema.AudioJapanese, schema.AudioFrench}
	if fmt.Sprint(got) != fmt.Sprint(want) || len(got) != len(want) {
		t.Errorf("languages = %q, want %q", got, want)
	}
	for code, name := range betorLanguageNames {
		if schema.GetAudioFromString(string(name)) == nil {
			t.Errorf("%s: %q is not a name of the API", code, name)
		}
	}
}

func Test_extractBetorYearIgnoresInsertedDate(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<div class="item" data-torrent-inserted-at="2026-12-27 15:43:29"></div>`))
	if err != nil {
		t.Fatal(err)
	}
	if y := extractBetorYear("Nosferatu 1080p", "https://site.example/nosferatu/", doc.Find(".item")); y != "" {
		t.Errorf("year = %q, want none: the title does not say it", y)
	}
}

// ---------- parsing ----------

func Test_findSizesFromTextSingleDigit(t *testing.T) {
	got := findSizesFromText("Tamanho: 5 GB | 1,62 GB | 700 MB | 9MB")
	if want := "[5 GB 1.62 GB 700 MB 9MB]"; fmt.Sprint(got) != want {
		t.Errorf("sizes = %v, want %v", got, want)
	}
}

func Test_propagateIMDBSameTitleOtherLink(t *testing.T) {
	mk := func(imdb string) schema.IndexedTorrent {
		return schema.IndexedTorrent{Title: "Nosferatu 1922 1080p", OriginalTitle: "Nosferatu", Year: "1922", IMDB: imdb}
	}
	list := []schema.IndexedTorrent{mk("https://www.imdb.com/title/tt0013442/"), mk("https://www.imdb.com/pt/title/tt0013442"), mk("")}
	propagateIMDB([]*schema.IndexedTorrent{&list[0], &list[1], &list[2]})
	if !strings.Contains(list[2].IMDB, "tt0013442") {
		t.Error("two forms of the same link counted as two titles")
	}
	list = []schema.IndexedTorrent{mk("https://www.imdb.com/title/tt0013442/"), mk("https://www.imdb.com/title/tt5040012/"), mk("")}
	propagateIMDB([]*schema.IndexedTorrent{&list[0], &list[1], &list[2]})
	if list[2].IMDB != "" {
		t.Error("two titles are still ambiguous")
	}
}

func Test_multiDeadlineHugeValue(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"9223372036854775807": multiMaxDeadline, "9300000000000000": multiMaxDeadline, "1": multiMinDeadline, "x": multiDefaultDeadline,
	} {
		if got := multiDeadline(v); got != want {
			t.Errorf("multiDeadline(%s) = %v, want %v", v, got, want)
		}
	}
}

// ---------- manual ----------

// Expired entries and the renewal of a stored magnet don't count for the cap.
func TestManualCapCountsOnlyLiveEntries(t *testing.T) {
	redis := testRedis(t)
	t.Setenv("MANUAL_API_TOKEN", "segredo")
	ctx := context.Background()
	clean := func() { _ = redis.Del(ctx, manualTorrentsRedisKey) }
	fill := func(n int, addedAt time.Time) {
		for k := range n {
			hash := fmt.Sprintf("%040x", k+1)
			raw, _ := json.Marshal(manualEntry{AddedAt: addedAt, Torrent: schema.IndexedTorrent{InfoHash: hash}})
			if err := redis.HSet(ctx, manualTorrentsRedisKey, hash, raw, time.Hour); err != nil {
				t.Fatal(err)
			}
		}
	}
	i := NewIndexers(IndexersConfig{}, redis, monitoring.NewMetrics(), nil, nil, nil)
	post := func(hash string) int {
		return postManual(i, `{"magnetLink":"magnet:?xt=urn:btih:`+hash+`&dn=x"}`, "Authorization", "Bearer segredo").Code
	}
	stored, fresh := fmt.Sprintf("%040x", 7), strings.Repeat("f", 40)
	// known peers: without them the POST scrapes real trackers, and the list it
	// downloads stays in memory for the tests that run after this one
	for _, hash := range []string{stored, fresh} {
		if err := redis.SetWithExpiration(ctx, cache.Key(cache.KindPeers, hash, hash), []byte(`{"seed":5,"leech":1}`), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	fill(manualMaxEntries, time.Now())
	if code := post(fresh); code != http.StatusInsufficientStorage {
		t.Errorf("new magnet over the cap: %d, want 507", code)
	}
	if code := post(stored); code != http.StatusOK && code != http.StatusCreated {
		t.Errorf("renewing a stored magnet: %d", code)
	}
	clean()
	fill(manualMaxEntries, time.Now().Add(-manualTorrentExpiration-time.Minute))
	if code := post(fresh); code != http.StatusOK && code != http.StatusCreated {
		t.Errorf("only expired entries stored: %d", code)
	}
}

// ---------- panics outside the handler goroutine ----------

// A panic while reading a page in a child goroutine used to end the process.
func TestChildGoroutinePanicsAreContained(t *testing.T) {
	broken := &Indexer{} // no redis nor requester: any page read panics
	ctx := context.Background()
	if got := resolveLinkPHPs(ctx, broken, []string{"http://a.example/link.php"}); len(got) != 1 || got[0] != "" {
		t.Errorf("resolveLinkPHPs = %q", got)
	}
	if got := fetchBaixarApidoPages(ctx, broken, []string{"http://a.example/x"}, time.Now().Add(2*time.Second)); len(got) != 0 {
		t.Errorf("fetchBaixarApidoPages = %v", got)
	}
	scrapeBaixarApidoSeeders(ctx, broken, []schema.IndexedTorrent{{InfoHash: strings.Repeat("a", 40), Trackers: []string{"udp://a.example:80"}}})
	if got := fetchMoreBaixarApidoEntries(ctx, broken, "x", 3); len(got) != 0 {
		t.Errorf("fetchMoreBaixarApidoEntries = %v", got)
	}
}
