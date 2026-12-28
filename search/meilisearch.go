package meilisearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/schema"
)

// SearchIndexer integrates with Meilisearch to index and search torrent items.
type SearchIndexer struct {
	Client    *http.Client
	BaseURL   string
	APIKey    string
	IndexName string

	// settingsMu guards settingsTriedAt, the last time a failed imdb_id
	// filter made SearchTorrentByIMDB apply the index settings again.
	settingsMu      sync.Mutex
	settingsTriedAt time.Time
}

// settingsRetryInterval bounds how often a failing imdb_id filter re-applies
// the index settings (EnsureSettings gives up at start after 10 attempts, so
// a Meilisearch that came up later would otherwise never get them).
const settingsRetryInterval = 5 * time.Minute

// IndexStats represents statistics about the Meilisearch index
type IndexStats struct {
	NumberOfDocuments int64            `json:"numberOfDocuments"`
	IsIndexing        bool             `json:"isIndexing"`
	FieldDistribution map[string]int64 `json:"fieldDistribution"`
}

// HealthStatus represents the health status of Meilisearch
type HealthStatus struct {
	Status string `json:"status"`
}

// MaxSearchHits is the most hits one search returns (Meilisearch's default
// pagination.maxTotalHits).
const MaxSearchHits = 1000

// NewSearchIndexer creates a new instance of SearchIndexer.
func NewSearchIndexer(baseURL, apiKey, indexName string) *SearchIndexer {
	// guindex sends several /search at once, and the indexers upsert in the
	// background: the default 2 idle connections per host would make most of
	// these requests open a new one.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 32
	return &SearchIndexer{
		Client:    &http.Client{Timeout: 10 * time.Second, Transport: transport},
		BaseURL:   baseURL,
		APIKey:    apiKey,
		IndexName: indexName,
	}
}

// IndexTorrent indexes a single torrent item in Meilisearch.
func (t *SearchIndexer) IndexTorrent(torrent schema.IndexedTorrent) error {
	url := fmt.Sprintf("%s/indexes/%s/documents", t.BaseURL, t.IndexName)

	torrentWithKey := struct {
		Hash string `json:"id"`
		schema.IndexedTorrent
	}{
		Hash:           torrent.InfoHash,
		IndexedTorrent: torrent,
	}

	jsonData, err := json.Marshal(torrentWithKey)
	if err != nil {
		return fmt.Errorf("failed to marshal torrent data: %w", err)
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", t.APIKey))
	}

	resp, err := t.Client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	return nil
}

func (t *SearchIndexer) IndexTorrents(torrents []schema.IndexedTorrent) error {
	url := fmt.Sprintf("%s/indexes/%s/documents", t.BaseURL, t.IndexName)

	torrentsWithKey := make([]struct {
		Hash string `json:"id"`
		schema.IndexedTorrent
	}, 0, len(torrents))
	for _, torrent := range torrents {
		torrentWithKey := struct {
			Hash string `json:"id"`
			schema.IndexedTorrent
		}{
			Hash:           torrent.InfoHash,
			IndexedTorrent: torrent,
		}
		torrentsWithKey = append(torrentsWithKey, torrentWithKey)
	}

	jsonData, err := json.Marshal(torrentsWithKey)
	if err != nil {
		return fmt.Errorf("failed to marshal torrent data: %w", err)
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", t.APIKey))
	}

	resp, err := t.Client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	return nil
}

// UpsertDocuments adds or updates documents (PUT): fields a document does not
// carry keep the value already stored, unlike IndexTorrents (POST), which
// replaces the whole document. Each document needs an "id". Fails on any
// status other than 202, so callers can log it. Meilisearch only queues the
// documents: taskUID is the task that applies them (see WaitTasks).
func (t *SearchIndexer) UpsertDocuments(docs []map[string]any) (taskUID int64, err error) {
	url := fmt.Sprintf("%s/indexes/%s/documents?primaryKey=id", t.BaseURL, t.IndexName)

	jsonData, err := json.Marshal(docs)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal documents: %w", err)
	}

	req, err := http.NewRequest(http.MethodPut, url, bytes.NewBuffer(jsonData))
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", t.APIKey))
	}

	resp, err := t.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("upsert failed: status %d, body: %s", resp.StatusCode, body)
	}
	var task struct {
		UID *int64 `json:"taskUid"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&task); err != nil {
		return 0, fmt.Errorf("failed to parse the upsert's task: %w", err)
	}
	if task.UID == nil {
		return 0, errors.New("upsert accepted without a task")
	}
	return *task.UID, nil
}

// WaitTasks waits until Meilisearch ran the tasks with these ids, in the order
// they were queued. It fails when one of them failed or was canceled, and when
// ctx ends first.
func (t *SearchIndexer) WaitTasks(ctx context.Context, uids []int64) error {
	if len(uids) == 0 {
		return nil
	}
	// the queue runs in order, so the last one ends last
	last := uids[len(uids)-1]
	for wait := 100 * time.Millisecond; ; wait = min(2*wait, 2*time.Second) {
		var task struct {
			Status string `json:"status"`
		}
		if err := t.getJSON(ctx, fmt.Sprintf("/tasks/%d", last), &task); err != nil {
			return fmt.Errorf("read task %d: %w", last, err)
		}
		if task.Status != "enqueued" && task.Status != "processing" {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("task %d still %s: %w", last, task.Status, ctx.Err())
		case <-time.After(wait):
		}
	}

	list := make([]string, len(uids))
	for i, uid := range uids {
		list[i] = strconv.FormatInt(uid, 10)
	}
	var bad struct {
		Total   int `json:"total"`
		Results []struct {
			UID   int64 `json:"uid"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"results"`
	}
	if err := t.getJSON(ctx, "/tasks?limit=1&statuses=failed,canceled&uids="+strings.Join(list, ","), &bad); err != nil {
		return fmt.Errorf("read failed tasks: %w", err)
	}
	if bad.Total == 0 {
		return nil
	}
	detail := ""
	if len(bad.Results) > 0 {
		detail = fmt.Sprintf(" (task %d: %s)", bad.Results[0].UID, bad.Results[0].Error.Message)
	}
	return fmt.Errorf("%d of %d tasks failed or were canceled%s", bad.Total, len(uids), detail)
}

// getJSON decodes the answer of a GET to path into out.
func (t *SearchIndexer) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.BaseURL+path, nil)
	if err != nil {
		return err
	}
	if t.APIKey != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", t.APIKey))
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("status %d, body: %s", resp.StatusCode, body)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// SearchTorrent searches indexed torrents in Meilisearch based on the query.
// Every word must match first; when nothing does ("the boys 4 temporada",
// "duna parte dois" against "Duna Parte 2"), it retries dropping words from
// the end, and the caller's similarity check discards what is too far off.
// At most 200 hits per search.
func (t *SearchIndexer) SearchTorrent(ctx context.Context, query string, limit int) ([]schema.IndexedTorrent, error) {
	attributes := []string{"title", "original_title"}
	limit = min(limit, 200)
	hits, err := t.search(ctx, query, limit, attributes, "all")
	if err != nil || len(hits) > 0 || len(strings.Fields(query)) < 2 {
		return hits, err
	}
	return t.search(ctx, query, limit, attributes, "last")
}

// Settings the index needs: imdb_id and betor_dump filterable and
// date_ts/seed_count sortable, for SearchTorrentByIMDB and SearchBetorDump.
// Only these two lists are sent, the other settings stay as they are.
var indexSettings = map[string]any{
	"filterableAttributes": []string{"imdb_id", "betor_dump"},
	"sortableAttributes":   []string{"date_ts", "seed_count"},
}

// ErrIndexNotFound is returned by FetchDocuments when the index doesn't exist.
var ErrIndexNotFound = errors.New("index not found")

// FetchDocuments decodes into out (a pointer to a slice) the given fields of
// the documents with these ids. Ids that are not stored are left out.
func (t *SearchIndexer) FetchDocuments(ctx context.Context, ids, fields []string, out any) error {
	url := fmt.Sprintf("%s/indexes/%s/documents/fetch", t.BaseURL, t.IndexName)
	jsonData, err := json.Marshal(map[string]any{
		"ids":    ids,
		"fields": fields,
		"limit":  len(ids), // the default is 20
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", t.APIKey))
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to fetch documents: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var apiErr struct {
			Code string `json:"code"`
		}
		if resp.StatusCode == http.StatusNotFound && json.Unmarshal(body, &apiErr) == nil && apiErr.Code == "index_not_found" {
			return ErrIndexNotFound
		}
		return fmt.Errorf("fetch documents: status %d, body: %s", resp.StatusCode, body)
	}
	if err := json.NewDecoder(resp.Body).Decode(&struct {
		Results any `json:"results"`
	}{out}); err != nil {
		return fmt.Errorf("failed to parse documents: %w", err)
	}
	return nil
}

// SearchBetorDump returns the releases of an IMDb ID that the betor dump sync
// stored, newest first.
func (t *SearchIndexer) SearchBetorDump(ctx context.Context, imdbID string, limit int) ([]schema.IndexedTorrent, error) {
	hits, err := t.query(ctx, map[string]any{
		"q":      "",
		"limit":  limit,
		"filter": fmt.Sprintf("imdb_id = %q AND betor_dump = true", imdbID),
		"sort":   []string{"date_ts:desc"},
	})
	if err != nil && ctx.Err() == nil {
		// most likely the filterable attributes are not applied
		t.reapplySettingsSoon()
	}
	return hits, err
}

// EnsureSettings applies indexSettings. Meilisearch treats the same settings
// as a no-op, so it is safe at every start; a change makes it reindex in the
// background.
func (t *SearchIndexer) EnsureSettings(ctx context.Context) error {
	url := fmt.Sprintf("%s/indexes/%s/settings", t.BaseURL, t.IndexName)
	jsonData, err := json.Marshal(indexSettings)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", t.APIKey))
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to update settings: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("update settings: status %d, body: %s", resp.StatusCode, body)
	}
	return nil
}

// SearchTorrentByIMDB returns the releases of an IMDb ID (tt3581920), newest
// first. It filters on imdb_id sorted by date_ts, and merges in the old text
// search on the imdb link: that one returns every hit tied, oldest first, so
// past MaxSearchHits a long series lost exactly its newest episodes, but it
// still finds documents indexed before imdb_id existed. Callers should still
// check the ID exactly.
func (t *SearchIndexer) SearchTorrentByIMDB(ctx context.Context, imdbID string, limit int) ([]schema.IndexedTorrent, error) {
	limit = min(limit, MaxSearchHits)
	var (
		wg                 sync.WaitGroup
		newest, legacy     []schema.IndexedTorrent
		newestErr, legacyE error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		newest, newestErr = t.query(ctx, map[string]any{
			"q":      "",
			"limit":  limit,
			"filter": fmt.Sprintf("imdb_id = %q", imdbID),
			"sort":   []string{"date_ts:desc"},
		})
	}()
	go func() {
		defer wg.Done()
		legacy, legacyE = t.searchIMDBText(ctx, imdbID, limit)
	}()
	wg.Wait()
	if newestErr != nil && legacyE != nil {
		return nil, legacyE
	}
	if newestErr != nil && ctx.Err() == nil {
		// the old text search alone lists ties oldest first, so a long series
		// loses its newest episodes: say so, and get the settings back
		logging.Warn().Err(newestErr).Str("imdb", imdbID).Msg("Meilisearch imdb_id filter failed; answering with the text search only")
		t.reapplySettingsSoon()
	}
	// newest first; the text search fills in what has no imdb_id yet
	seen := make(map[string]bool, len(newest))
	out := make([]schema.IndexedTorrent, 0, len(newest)+len(legacy))
	for _, list := range [][]schema.IndexedTorrent{newest, legacy} {
		for _, it := range list {
			if key := strings.ToLower(it.InfoHash); key == "" || !seen[key] {
				seen[key] = true
				out = append(out, it)
			}
		}
	}
	return out, nil
}

// reapplySettingsSoon runs EnsureSettings in the background, at most once per
// settingsRetryInterval.
func (t *SearchIndexer) reapplySettingsSoon() {
	t.settingsMu.Lock()
	if !t.settingsTriedAt.IsZero() && time.Since(t.settingsTriedAt) < settingsRetryInterval {
		t.settingsMu.Unlock()
		return
	}
	t.settingsTriedAt = time.Now()
	t.settingsMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := t.EnsureSettings(ctx); err != nil {
			logging.Warn().Err(err).Msg("Failed to re-apply Meilisearch index settings")
			return
		}
		logging.Info().Msg("Meilisearch index settings re-applied")
	}()
}

// searchIMDBText is the old IMDb search: the ID as a phrase in the imdb link,
// so Meilisearch applies neither typo tolerance nor prefix matching.
func (t *SearchIndexer) searchIMDBText(ctx context.Context, imdbID string, limit int) ([]schema.IndexedTorrent, error) {
	return t.search(ctx, `"`+imdbID+`"`, limit, []string{"imdb"}, "all")
}

func (t *SearchIndexer) search(ctx context.Context, query string, limit int, attributes []string, matchingStrategy string) ([]schema.IndexedTorrent, error) {
	return t.query(ctx, map[string]any{
		"q":                    query,
		"limit":                limit,
		"matchingStrategy":     matchingStrategy,
		"attributesToSearchOn": attributes,
	})
}

// query runs one search request with requestBody as is.
func (t *SearchIndexer) query(ctx context.Context, requestBody map[string]any) ([]schema.IndexedTorrent, error) {
	url := fmt.Sprintf("%s/indexes/%s/search", t.BaseURL, t.IndexName)

	jsonData, err := json.Marshal(requestBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal search query: %w", err)
	}

	// the client's context: a guindex that gave up stops the search too
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", t.APIKey))
	}

	resp, err := t.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("search failed: %s", body)
	}

	var result struct {
		Hits []schema.IndexedTorrent `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to parse search response: %w", err)
	}

	return result.Hits, nil
}

// GetStats retrieves statistics about the Meilisearch index including document count.
// This method can be used for health checks and monitoring.
func (t *SearchIndexer) GetStats() (*IndexStats, error) {
	url := fmt.Sprintf("%s/indexes/%s/stats", t.BaseURL, t.IndexName)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if t.APIKey != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", t.APIKey))
	}

	resp, err := t.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("failed to get stats: status %d, body: %s", resp.StatusCode, body)
	}

	var stats IndexStats
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return nil, fmt.Errorf("failed to parse stats response: %w", err)
	}

	return &stats, nil
}

// IsHealthy checks if Meilisearch is available and responsive.
// Returns true if the service is healthy, false otherwise.
func (t *SearchIndexer) IsHealthy() bool {
	url := fmt.Sprintf("%s/health", t.BaseURL)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return false
	}

	// Use a shorter timeout for health checks
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	return resp.StatusCode == http.StatusOK
}

// GetDocumentCount returns the number of indexed documents.
// This is a convenience method that extracts just the document count from stats.
func (t *SearchIndexer) GetDocumentCount() (int64, error) {
	stats, err := t.GetStats()
	if err != nil {
		return 0, err
	}
	return stats.NumberOfDocuments, nil
}
