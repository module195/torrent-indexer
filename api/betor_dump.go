package handler

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/magnet"
	"github.com/module195/torrent-indexer/monitoring"
	"github.com/module195/torrent-indexer/schema"
	meilisearch "github.com/module195/torrent-indexer/search"
	"github.com/module195/torrent-indexer/utils"
)

const (
	// betorDumpFormat is the version of the documents the sync writes. Raise it
	// when they change: the next sync then sends everything again, and until
	// it ends /indexers/betor scrapes the site.
	betorDumpFormat = 3
	// The lock of the older binaries ("...:v2") stayed for half the interval
	// after a sync. A new key keeps the one they left from skipping the first.
	betorDumpLockKey   = "betor-dump:lock:v3"
	betorDumpRecordKey = "betor-dump:sync"
	// betorDumpLockTTL only matters when the process dies during a sync: the
	// lock is released at the end. It is above the longest run (5 minutes of
	// download, 10 to index, and the upload between them).
	betorDumpLockTTL = 30 * time.Minute
	// betorDumpBusyRetry is the wait when another replica is syncing, or died
	// while it was.
	betorDumpBusyRetry = 5 * time.Minute
	// betorDumpMaxBadShare is the share of unreadable entries up to which the
	// rest of the dump is still loaded.
	betorDumpMaxBadShare = 0.05
	// betorDumpRecordTTL is how long after the last good sync the route still
	// answers from the index.
	betorDumpRecordTTL = 7 * 24 * time.Hour
	// betorDumpFullEvery sends an unchanged dump again: the index may have
	// been deleted, or a batch accepted and not applied.
	betorDumpFullEvery = 24 * time.Hour
	// betorDumpApplyTimeout is how long a sync waits for Meilisearch to index
	// what it sent (4 s for the whole catalog on a fast machine).
	betorDumpApplyTimeout = 10 * time.Minute
	betorDumpBatchSize    = 2000
	// betorDumpMaxBody caps the downloaded dump. It is above the catalog's
	// size, and only there so a wrong URL can't fill the memory. The decoder
	// buffers one whole entry, so a single huge entry costs about twice this
	// cap; 512 MiB left too little headroom (security review 02/12).
	betorDumpMaxBody = 256 << 20
	// betorDumpMaxItems caps the decoded entries. The byte cap alone did not
	// bound memory: each tiny entry became a ~120-byte struct, so a 16 MiB
	// dump of "{}" killed the process with a fatal out-of-memory error
	// (security audit 18/11). Over the cap the sync fails, not the process.
	betorDumpMaxItems = 2_000_000
	// betorDumpMaxLanguages and betorDumpMaxLanguageLen bound an entry's
	// language list; real entries have one to three short codes.
	betorDumpMaxLanguages   = 16
	betorDumpMaxLanguageLen = 32
	// betorDumpMaxPathLen bounds each file path, maxListedFiles how many an
	// entry keeps and betorDumpMaxFiles how many the whole dump may have: over
	// it the sync fails, like over betorDumpMaxItems.
	betorDumpMaxPathLen = 512
	betorDumpMaxFiles   = 3_000_000
	// betorDumpCommonShare is the share of an IMDb ID's torrent names a word
	// must appear in to count as part of that title.
	betorDumpCommonShare = 0.2
)

// betorDumpItem is one entry of the catalog dump (items.json). Numbers are
// float64 so a float in the dump does not fail the whole decode.
type betorDumpItem struct {
	IMDbID      *string        `json:"imdb_id"`
	ItemType    string         `json:"item_type"` // "movie" or "tv"
	TorrentName string         `json:"torrent_name"`
	MagnetXT    string         `json:"magnet_xt"`
	MagnetURI   string         `json:"magnet_uri"`
	ProviderURL string         `json:"provider_url"`
	Languages   betorLanguages `json:"languages"`
	Size        *float64       `json:"torrent_size"`
	Seeds       *float64       `json:"torrent_num_seeds"`
	Peers       *float64       `json:"torrent_num_peers"`
	Files       betorFiles     `json:"torrent_files"`
	InsertedAt  string         `json:"inserted_at"`
}

// betorLanguages is an entry's language list, decoded with a bound: only the
// first betorDumpMaxLanguages values are kept, each cut to
// betorDumpMaxLanguageLen bytes. As a plain []string every "" of a huge array
// became a 16-byte header (~18x the dump's size in memory), so the body cap did
// not bound memory (security review 02/12).
type betorLanguages []string

func (l *betorLanguages) UnmarshalJSON(data []byte) error {
	values, err := decodeJSONStrings(data, "languages", betorDumpMaxLanguages, betorDumpMaxLanguageLen)
	*l = values
	return err
}

// betorFiles is an entry's file list, bounded like betorLanguages. The
// position of each file is its index in the torrent (checked against 15
// .torrent files, 27/12), so the list is only ever cut at the end.
type betorFiles []string

func (f *betorFiles) UnmarshalJSON(data []byte) error {
	values, err := decodeJSONStrings(data, "torrent_files", maxListedFiles, betorDumpMaxPathLen)
	*f = values
	return err
}

func (f betorFiles) files() []schema.File {
	if len(f) == 0 {
		return nil
	}
	files := make([]schema.File, len(f))
	for i, path := range f {
		files[i].Path = path
	}
	return files
}

// decodeJSONStrings decodes the JSON array of strings (or null) in data,
// keeping the first maxItems, each cut to maxLen bytes.
//
// data is one JSON value the dump decoder already validated. It is walked in
// place: a second json.Decoder over it would copy it again, and every skipped
// "" would still be allocated as a token.
func decodeJSONStrings(data []byte, field string, maxItems, maxLen int) ([]string, error) {
	i := skipJSONSpace(data, 0)
	if bytes.HasPrefix(data[i:], []byte("null")) {
		return nil, nil
	}
	if i >= len(data) || data[i] != '[' {
		return nil, &dumpFieldError{field, "expected an array"}
	}
	out := []string{}
	i = skipJSONSpace(data, i+1)
	if i < len(data) && data[i] == ']' {
		return out, nil
	}
	for {
		if i >= len(data) || data[i] != '"' {
			return nil, &dumpFieldError{field, "expected strings"}
		}
		end := endOfJSONString(data, i)
		if end < 0 {
			return nil, &dumpFieldError{field, "unterminated string"}
		}
		if len(out) < maxItems {
			var s string
			if err := json.Unmarshal(data[i:end], &s); err != nil {
				return nil, &dumpFieldError{field, err.Error()}
			}
			if len(s) > maxLen {
				s = strings.ToValidUTF8(s[:maxLen], "")
			}
			// a copy, so the kept value does not pin a long string
			out = append(out, strings.Clone(s))
		}
		i = skipJSONSpace(data, end)
		if i >= len(data) {
			return nil, &dumpFieldError{field, "unterminated array"}
		}
		switch data[i] {
		case ',':
			i = skipJSONSpace(data, i+1)
		case ']':
			return out, nil
		default:
			return nil, &dumpFieldError{field, "expected , or ]"}
		}
	}
}

// dumpFieldError is a list of the dump that is JSON but not the list expected.
type dumpFieldError struct{ field, problem string }

func (e *dumpFieldError) Error() string { return e.field + ": " + e.problem }

// skipJSONSpace returns the first index at or after i that is not JSON
// whitespace.
func skipJSONSpace(data []byte, i int) int {
	for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n' || data[i] == '\r') {
		i++
	}
	return i
}

// endOfJSONString returns the index just past the closing quote of the JSON
// string that starts at data[start], or -1.
func endOfJSONString(data []byte, start int) int {
	for i := start + 1; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return -1
}

func (it betorDumpItem) imdbID() string {
	if it.IMDbID == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(*it.IMDbID))
}

// BetorDumpSync loads the betor catalog dump into Meilisearch on an interval,
// replacing the external jq sync container.
type BetorDumpSync struct {
	URL      string
	Interval time.Duration
	Search   *meilisearch.SearchIndexer
	Store    valueStore // optional: lock between replicas and sync record
	Client   *http.Client
	Metrics  *monitoring.Metrics // optional
	// RetryDelays overrides betorDumpRetryDelays (tests).
	RetryDelays []time.Duration
	// ApplyTimeout overrides betorDumpApplyTimeout (tests).
	ApplyTimeout time.Duration
	// BusyRetry overrides betorDumpBusyRetry (tests).
	BusyRetry time.Duration
}

// syncOutcome is how one attempt of the sync ended.
type syncOutcome int

const (
	syncFailed syncOutcome = iota
	syncDone               // synced, or another replica did it recently
	syncBusy               // another replica holds the lock
)

// betorDumpRetryDelays are the waits before retrying a failed sync, one per
// attempt; once they run out, the next try is the regular interval.
var betorDumpRetryDelays = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute}

// Start runs one sync right away and then one per interval, until ctx ends.
// A failed sync is retried after betorDumpRetryDelays (at start Meilisearch
// may still be coming up) instead of waiting for the next interval.
func (s *BetorDumpSync) Start(ctx context.Context) {
	delays := s.RetryDelays
	if delays == nil {
		delays = betorDumpRetryDelays
	}
	go func() {
		ticker := time.NewTicker(s.Interval)
		defer ticker.Stop()
		var retry <-chan time.Time
		attempt := 0
		run := func() {
			switch s.runLocked(ctx) {
			case syncDone:
				attempt, retry = 0, nil
				return
			case syncBusy:
				// not an attempt: the lock may be of a process that died, and
				// the sync must not wait for the next interval then
				retry = time.After(cmp.Or(s.BusyRetry, betorDumpBusyRetry))
				return
			}
			if attempt < len(delays) {
				d := delays[attempt]
				attempt++
				logging.Info().Dur("in", d).Int("attempt", attempt).Msg("Betor dump sync will retry")
				retry = time.After(d)
				return
			}
			attempt, retry = 0, nil
		}
		run()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			case <-retry:
				run()
			}
		}
	}()
}

// runLocked runs a sync unless another replica is running it or finished one
// less than half an interval ago. Without Redis (or with Redis down) it runs
// anyway: a duplicate upsert is harmless. The lock covers only the run, and is
// released however it ends; whether a sync is due comes from the record, which
// is written only after a good one. The lock used to stay for half the interval
// and to say both things: a restart during a sync left the index without it for
// hours (28/12).
func (s *BetorDumpSync) runLocked(ctx context.Context) (outcome syncOutcome) {
	// runs in the background sync goroutine: a panic on dump data must cost
	// this sync, not the process
	defer utils.RecoverAsError(nil, "betor dump sync")
	if s.Store != nil {
		got, err := s.Store.SetNX(ctx, betorDumpLockKey, []byte(time.Now().Format(time.RFC3339)), betorDumpLockTTL)
		if err == nil && !got {
			logging.Info().Msg("Betor dump sync skipped: another replica is running it")
			return syncBusy
		}
		if err == nil {
			defer func() {
				if derr := s.Store.Del(context.WithoutCancel(ctx), betorDumpLockKey); derr != nil {
					logging.Warn().Err(derr).Msg("Failed to release the betor dump lock")
				}
			}()
		}
	}
	s.dropLostRecord(ctx)
	if rec := readBetorDumpRecord(ctx, s.Store); rec.indexed() && time.Since(rec.SuccessAt) < s.Interval/2 {
		logging.Info().Time("last_success", rec.SuccessAt).Msg("Betor dump sync skipped: it ran recently")
		return syncDone
	}
	start := time.Now()
	n, err := s.Run(ctx)
	if err != nil {
		logging.Error().Err(err).Int("documents", n).Msg("Betor dump sync failed")
		return syncFailed
	}
	logging.Info().Int("documents", n).Dur("took", time.Since(start)).Msg("Betor dump sync done")
	if s.Metrics != nil {
		s.Metrics.BetorDumpLastSuccess.SetToCurrentTime()
	}
	return syncDone
}

// dropLostRecord forgets the last sync when Meilisearch no longer has its
// documents (the volume was deleted): with the record, the sync would find the
// file unchanged for up to a day, and /indexers/betor would answer empty.
func (s *BetorDumpSync) dropLostRecord(ctx context.Context) {
	if !readBetorDumpRecord(ctx, s.Store).indexed() {
		return
	}
	has, err := s.Search.HasBetorDump(ctx)
	if err != nil || has {
		return // Meilisearch down says nothing about the index
	}
	logging.Warn().Msg("Meilisearch lost the betor dump; loading it again")
	if err := s.Store.Del(ctx, betorDumpRecordKey); err != nil {
		logging.Warn().Err(err).Msg("Failed to drop the betor dump record")
	}
}

// betorDumpRecord is what the store remembers of the syncs.
type betorDumpRecord struct {
	// Format is the betorDumpFormat of the documents of the last full sync.
	Format int `json:"format"`
	// FullAt is when the whole dump was last sent to Meilisearch; SuccessAt
	// also counts the syncs that found the file unchanged.
	FullAt    time.Time `json:"full_at"`
	SuccessAt time.Time `json:"success_at"`
	Items     int       `json:"items"` // entries of the dump
	ETag      string    `json:"etag"`
}

// readBetorDumpRecord returns nil when there is no record (or no store).
func readBetorDumpRecord(ctx context.Context, store valueStore) *betorDumpRecord {
	if store == nil {
		return nil
	}
	raw, err := store.Get(ctx, betorDumpRecordKey)
	if err != nil {
		return nil
	}
	var rec betorDumpRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		logging.Warn().Err(err).Msg("Ignoring an invalid betor dump record")
		return nil
	}
	return &rec
}

// indexed reports whether Meilisearch holds the whole catalog in the format
// this version reads.
func (r *betorDumpRecord) indexed() bool {
	return r != nil && r.Format == betorDumpFormat && !r.FullAt.IsZero()
}

// Run downloads the dump, converts it and upserts it in batches. It returns
// how many documents were sent: 0 when the file did not change since a recent
// full sync, which is then left alone. A full sync is recorded only after
// Meilisearch indexed every batch: until then /indexers/betor would read an
// incomplete catalog.
func (s *BetorDumpSync) Run(ctx context.Context) (int, error) {
	rec := readBetorDumpRecord(ctx, s.Store)
	etag := ""
	if rec.indexed() && time.Since(rec.FullAt) < betorDumpFullEvery {
		etag = rec.ETag
	}
	dump, err := s.fetch(ctx, etag)
	if err != nil {
		return 0, err
	}
	if dump.unchanged {
		rec.SuccessAt = time.Now().UTC()
		s.saveRecord(ctx, rec)
		return 0, nil
	}
	docs := betorDumpDocuments(dump.items)
	if len(docs) == 0 {
		// recorded as good, it would make /indexers/betor?q=tt... answer empty
		// from the index instead of scraping the site
		return 0, fmt.Errorf("the dump has no usable torrent (%d entries)", len(dump.items))
	}
	sent := 0
	var tasks []int64
	for start := 0; start < len(docs); start += betorDumpBatchSize {
		batch := docs[start:min(start+betorDumpBatchSize, len(docs))]
		if err := s.keepSiteIMDb(ctx, batch); err != nil {
			return sent, err
		}
		task, err := s.Search.UpsertDocuments(batch)
		if err != nil {
			return sent, err
		}
		tasks = append(tasks, task)
		sent += len(batch)
	}
	waitCtx, cancel := context.WithTimeout(ctx, cmp.Or(s.ApplyTimeout, betorDumpApplyTimeout))
	defer cancel()
	if err := s.Search.WaitTasks(waitCtx, tasks); err != nil {
		return sent, fmt.Errorf("index documents: %w", err)
	}
	now := time.Now().UTC()
	s.saveRecord(ctx, &betorDumpRecord{Format: betorDumpFormat, FullAt: now, SuccessAt: now, Items: len(dump.items), ETag: dump.etag})
	return sent, nil
}

func (s *BetorDumpSync) saveRecord(ctx context.Context, rec *betorDumpRecord) {
	if s.Store == nil {
		return
	}
	raw, err := json.Marshal(rec)
	if err == nil {
		err = s.Store.SetWithExpiration(ctx, betorDumpRecordKey, raw, betorDumpRecordTTL)
	}
	if err != nil {
		logging.Warn().Err(err).Msg("Failed to save the betor dump record")
	}
}

// keepSiteIMDb takes the IMDb out of the documents whose stored copy got its
// own from a scraper (imdb_src "site"): the dump tags part of the new seasons
// with a wrong ID, and would put it back on every sync. A link the catalog gave
// before and dropped now is cleared: the upsert keeps the fields it doesn't get.
func (s *BetorDumpSync) keepSiteIMDb(ctx context.Context, docs []map[string]any) error {
	ids := make([]string, len(docs))
	for i, doc := range docs {
		ids[i], _ = doc["id"].(string)
	}
	var stored []struct {
		ID      string `json:"id"`
		IMDbSrc string `json:"imdb_src"`
	}
	err := s.Search.FetchDocuments(ctx, ids, []string{"id", "imdb_src"}, &stored)
	if errors.Is(err, meilisearch.ErrIndexNotFound) {
		return nil // the first upsert creates it
	}
	if err != nil {
		return fmt.Errorf("read stored documents: %w", err)
	}
	fromSite, fromBetor := make(map[string]bool, len(stored)), make(map[string]bool, len(stored))
	for _, d := range stored {
		fromSite[d.ID] = d.IMDbSrc == imdbSourceSite
		fromBetor[d.ID] = d.IMDbSrc == imdbSourceBetor
	}
	for i, doc := range docs {
		if fromSite[ids[i]] {
			for _, k := range imdbFields {
				delete(doc, k)
			}
		} else if doc["imdb"] == nil && fromBetor[ids[i]] {
			for _, k := range imdbFields {
				doc[k] = nil
			}
		}
	}
	return nil
}

// betorDumpFile is one answer of the dump URL.
type betorDumpFile struct {
	items     []betorDumpItem
	etag      string
	unchanged bool // 304: still the file the caller knows
}

// fetch downloads the dump, unless it is still the one etag names ("" always
// downloads).
func (s *BetorDumpSync) fetch(ctx context.Context, etag string) (betorDumpFile, error) {
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return betorDumpFile{}, err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := client.Do(req)
	if err != nil {
		return betorDumpFile{}, fmt.Errorf("download dump: %w", err)
	}
	defer resp.Body.Close()
	if etag != "" && resp.StatusCode == http.StatusNotModified {
		return betorDumpFile{unchanged: true}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return betorDumpFile{}, fmt.Errorf("download dump: status %d", resp.StatusCode)
	}
	// external response: bounded like every other one (security audit 28/10)
	body := http.MaxBytesReader(nil, resp.Body, betorDumpMaxBody)
	items, err := decodeBetorDump(body, betorDumpMaxItems, betorDumpMaxFiles)
	if err != nil {
		return betorDumpFile{}, err
	}
	return betorDumpFile{items: items, etag: resp.Header.Get("ETag")}, nil
}

// decodeBetorDump streams the dump's JSON array one entry at a time. Entries
// with no magnet are dropped (betorDumpTorrent would skip them anyway), and
// more than maxItems useful entries, or maxFiles files in them, fails the
// decode instead of growing without bound. An entry of the wrong shape is
// skipped, up to betorDumpMaxBadShare of them.
func decodeBetorDump(r io.Reader, maxItems, maxFiles int) ([]betorDumpItem, error) {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode dump: %w", err)
	}
	if tok != json.Delim('[') {
		return nil, fmt.Errorf("decode dump: expected a JSON array")
	}
	var items []betorDumpItem
	files, entries, bad := 0, 0, 0
	var badErr error
	for dec.More() {
		var it betorDumpItem
		entries++
		if err := dec.Decode(&it); err != nil {
			if brokenJSON(err) {
				return nil, fmt.Errorf("decode dump: %w", err)
			}
			// valid JSON with a field of another type: the decoder is already
			// past it, so it costs this entry and not the whole catalog
			bad++
			badErr = err
			continue
		}
		if it.MagnetURI == "" && it.MagnetXT == "" {
			continue
		}
		if len(items) >= maxItems {
			return nil, fmt.Errorf("decode dump: more than %d items", maxItems)
		}
		if files += len(it.Files); files > maxFiles {
			return nil, fmt.Errorf("decode dump: more than %d files", maxFiles)
		}
		items = append(items, it)
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("decode dump: %w", err)
	}
	if bad > 0 {
		if float64(bad) > float64(entries)*betorDumpMaxBadShare {
			return nil, fmt.Errorf("decode dump: %d of %d entries unreadable: %w", bad, entries, badErr)
		}
		logging.Warn().Err(badErr).Int("bad", bad).Int("entries", entries).Msg("Betor dump entries skipped")
	}
	return items, nil
}

// brokenJSON reports whether the decoder can't go on after err: the text is not
// JSON, it was cut, or reading it failed.
func brokenJSON(err error) bool {
	var typeErr *json.UnmarshalTypeError
	var fieldErr *dumpFieldError
	return !errors.As(err, &typeErr) && !errors.As(err, &fieldErr)
}

// betorDumpDocuments converts the dump into Meilisearch documents, one per
// info hash (the last entry wins).
func betorDumpDocuments(items []betorDumpItem) []map[string]any {
	common := betorDumpCommonWords(items)
	films := betorDumpFilms(items)
	pos := make(map[string]int, len(items))
	fromFilm := map[string]bool{} // hashes whose document has the link of a film
	docs := make([]map[string]any, 0, len(items))
	for _, it := range items {
		t, ok := betorDumpTorrent(it, common)
		if !ok {
			continue
		}
		film := films[it.imdbID()]
		wrongFilm := film && reSeasonName.MatchString(it.TorrentName)
		if wrongFilm {
			t.IMDB = "" // a season tagged with the film of the same name
		}
		doc := compactTorrentDocument(t, imdbSourceBetor)
		doc["betor_dump"] = true
		if i, seen := pos[t.InfoHash]; seen {
			if wrongFilm && !fromFilm[t.InfoHash] {
				// the same torrent in another post, with the link of the series
				copyIMDb(doc, docs[i])
			}
			fromFilm[t.InfoHash] = film && !wrongFilm
			docs[i] = doc
			continue
		}
		pos[t.InfoHash] = len(docs)
		fromFilm[t.InfoHash] = film && !wrongFilm
		docs = append(docs, doc)
	}
	return docs
}

// imdbFields are the fields of a document that hold its IMDb link.
var imdbFields = []string{"imdb", "imdb_id", "imdb_src"}

func copyIMDb(dst, src map[string]any) {
	for _, k := range imdbFields {
		if v, ok := src[k]; ok {
			dst[k] = v
		}
	}
}

// reSeasonName matches a torrent name that says a season or an episode:
// "S01E02", "S01", "1x02", "1ª Temporada", "Temporada 1". Not "Baixa Temporada
// 2012" nor "10x10", which are films.
var reSeasonName = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:[st]\d{1,2}[ ._-]?e\d{1,3}|s\d{2}(?:[^a-z0-9]|$)|\dx\d{2}(?:[^a-z0-9]|$)|\d{1,2}\s*[ªaº°]?[ ._]*temporada|temporada[ ._]*\d{1,2}(?:[^0-9]|$))`)

// betorDumpFilms returns the IMDb IDs the catalog has only as a film. One it
// also has as a series is a slip of the catalog's type, not of its ID.
func betorDumpFilms(items []betorDumpItem) map[string]bool {
	films := map[string]bool{}
	for _, it := range items {
		if id := it.imdbID(); id != "" {
			film, seen := films[id]
			films[id] = it.ItemType == "movie" && (film || !seen)
		}
	}
	return films
}

// betorDumpTorrent converts one dump entry the way parseBetorItem converts a
// catalog page item. It drops the IMDb link (but keeps the torrent) when the
// name shares no word with the other names under that IMDb ID.
func betorDumpTorrent(it betorDumpItem, common map[string]map[string]bool) (schema.IndexedTorrent, bool) {
	var t schema.IndexedTorrent

	mag, err := magnet.ParseMagnetUri(it.MagnetURI)
	if err != nil {
		if it.MagnetXT == "" {
			return t, false
		}
		// the magnet link is broken but the xt alone still gives the hash
		mag, err = magnet.ParseMagnetUri("magnet:?xt=" + it.MagnetXT)
		if err != nil {
			return t, false
		}
	}

	audio := parseBetorLanguages(strings.Join(it.Languages, ","))
	audio = getAudioFromTitle(it.TorrentName, audio)
	name := cleanBetorTitle(it.TorrentName)
	if name == "" {
		name = cleanBetorTitle(mag.DisplayName)
	}

	year := reYearWord.FindString(name)
	if year == "" {
		year = reYearWord.FindString(it.ProviderURL)
	}

	imdbLink := ""
	if id := it.imdbID(); reIMDbID.MatchString(id) && !betorDumpSuspicious(it.TorrentName, common[id]) {
		imdbLink = "https://www.imdb.com/title/" + id + "/"
	}

	var size int64
	if it.Size != nil {
		size = int64(*it.Size)
	}

	t = schema.IndexedTorrent{
		Title:         name,
		OriginalTitle: appendAudioISO639_2Code(name, audio),
		Details:       it.ProviderURL,
		Year:          year,
		IMDB:          imdbLink,
		Audio:         audio,
		MagnetLink:    it.MagnetURI,
		InfoHash:      mag.InfoHash.String(),
		Trackers:      mag.Trackers,
		Size:          formatBetorSize(size),
		SeedCount:     floatToInt(it.Seeds),
		LeechCount:    floatToInt(it.Peers),
		Indexer:       betor.Label,
		Files:         it.Files.files(),
		Date:          parseBetorDate(it.InsertedAt),
	}
	if t.MagnetLink == "" {
		t.MagnetLink = "magnet:?xt=" + it.MagnetXT
	}
	return t, true
}

func floatToInt(f *float64) int {
	if f == nil {
		return 0
	}
	return int(*f)
}

// Values of a document's imdb_src. The dump leaves the IMDb of a "site"
// document alone (see keepSiteIMDb).
const (
	imdbSourceSite  = "site"  // a scraper: page link, title lookup, query or merge
	imdbSourceBetor = "betor" // the betor catalog, from the dump or its pages
)

// imdbSourceOf is the imdb_src of what the indexer with this label scraped.
func imdbSourceOf(label string) string {
	if label == betor.Label {
		return imdbSourceBetor
	}
	return imdbSourceSite
}

// compactTorrentDocument turns a torrent into a Meilisearch document without
// empty fields, so an upsert does not wipe what a scraper stored for the same
// hash (date, files, year...). imdbSource says who gave the IMDb link and goes
// with it, as imdb_src.
func compactTorrentDocument(t schema.IndexedTorrent, imdbSource string) map[string]any {
	doc := map[string]any{
		"id":          t.InfoHash,
		"info_hash":   t.InfoHash,
		"seed_count":  t.SeedCount,
		"leech_count": t.LeechCount,
	}
	set := func(key, value string) {
		if value != "" {
			doc[key] = value
		}
	}
	set("title", t.Title)
	set("original_title", t.OriginalTitle)
	set("details", t.Details)
	set("year", t.Year)
	set("imdb", t.IMDB)
	if t.IMDB != "" {
		doc["imdb_src"] = imdbSource
	}
	set("magnet_link", t.MagnetLink)
	set("size", t.Size)
	set("indexer", t.Indexer)
	if len(t.Audio) > 0 {
		doc["audio"] = t.Audio
	}
	if len(t.Trackers) > 0 {
		doc["trackers"] = t.Trackers
	}
	if len(t.Files) > 0 {
		doc["files"] = t.Files
	}
	if !t.Date.IsZero() {
		doc["date"] = t.Date
		// numeric, so Meilisearch can sort by it (the RFC 3339 string mixes
		// offsets and would sort as text)
		doc["date_ts"] = t.Date.Unix()
	}
	// the bare ID (tt1234567), filterable: /search by IMDb filters on it
	// instead of matching the link as text
	if id := reIMDbIDInText.FindString(strings.ToLower(t.IMDB)); id != "" {
		doc["imdb_id"] = id
	}
	return doc
}

// betorDumpJunk are release words that say nothing about which title it is.
var betorDumpJunk = map[string]bool{
	"dual": true, "dublado": true, "legendado": true, "nacional": true, "fullhd": true,
	"bluray": true, "bdrip": true, "webdl": true, "webrip": true, "remux": true,
	"hdtv": true, "hdrip": true, "camrip": true, "complete": true, "completa": true,
	"temporada": true, "season": true, "starckfilmes": true, "torrent": true, "download": true,
}

// betorDumpWords returns the distinct title words of a torrent name: letters
// only, 4+ characters, release tags left out.
func betorDumpWords(name string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.Fields(normalizeWords(strings.NewReplacer(".", " ", "-", " ", "_", " ").Replace(name))) {
		if len(w) < 4 || betorDumpJunk[w] || seen[w] || strings.ContainsAny(w, "0123456789") {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

// betorDumpCommonWords maps each IMDb ID to the words found in at least
// betorDumpCommonShare of its torrent names.
func betorDumpCommonWords(items []betorDumpItem) map[string]map[string]bool {
	counts := map[string]map[string]int{}
	totals := map[string]int{}
	for _, it := range items {
		id := it.imdbID()
		if id == "" {
			continue
		}
		totals[id]++
		if counts[id] == nil {
			counts[id] = map[string]int{}
		}
		for _, w := range betorDumpWords(it.TorrentName) {
			counts[id][w]++
		}
	}
	common := make(map[string]map[string]bool, len(counts))
	for id, words := range counts {
		for w, n := range words {
			if float64(n)/float64(totals[id]) >= betorDumpCommonShare {
				if common[id] == nil {
					common[id] = map[string]bool{}
				}
				common[id][w] = true
			}
		}
	}
	return common
}

// betorDumpSuspicious reports whether a name shares no word with the common
// words of its IMDb ID, i.e. the catalog likely tagged it with the wrong ID.
func betorDumpSuspicious(name string, common map[string]bool) bool {
	if len(common) == 0 {
		return false
	}
	for _, w := range betorDumpWords(name) {
		if common[w] {
			return false
		}
	}
	return true
}
