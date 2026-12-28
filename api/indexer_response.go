package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/schema"
)

// observeIndexerRequest counts one request to the indexer and its duration.
// Call it with defer at the top of the handler.
func (i *Indexer) observeIndexerRequest(label string, start time.Time) {
	i.metrics.IndexerDuration.WithLabelValues(label).Observe(time.Since(start).Seconds())
	i.metrics.IndexerRequests.WithLabelValues(label).Inc()
}

// writeJSONError answers status with {"error": msg}.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// writeIndexerError answers 500 with {"error": ...} and counts the error.
func (i *Indexer) writeIndexerError(w http.ResponseWriter, label string, err error) {
	i.metrics.IndexerErrors.WithLabelValues(label).Inc()
	writeJSONError(w, http.StatusInternalServerError, err.Error())
}

// postProcess runs the post-processor chain over the scraped torrents.
func (i *Indexer) postProcess(q *SearchQuery, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	for _, processor := range i.postProcessors {
		torrents = processor(i, q, torrents)
	}
	return torrents
}

// countEmpty counts a run whose site listed nothing. A site that changed its
// layout without tripping checkListing shows up here as a rate that jumps.
func (i *Indexer) countEmpty(label string, listed int) {
	if listed == 0 && i.metrics != nil {
		i.metrics.IndexerEmpty.WithLabelValues(label).Inc()
	}
}

// writeIndexerResults post-processes what the site listed and writes the
// Response. IndexedCount is what the site listed before the filters: the
// response cache reads it to tell "everything filtered out" from "the page
// listed nothing" (see responseCacheTTL).
func (i *Indexer) writeIndexerResults(w http.ResponseWriter, r *http.Request, label string, scraped []schema.IndexedTorrent) {
	phaseMeterFrom(r.Context()).pagesDone()
	i.writeResults(w, r, label, scraped, false)
}

// writeIndexedResults is writeIndexerResults for torrents read from
// Meilisearch: they are not sent back to it, and there are no scraping phases
// to time.
func (i *Indexer) writeIndexedResults(w http.ResponseWriter, r *http.Request, label string, stored []schema.IndexedTorrent) {
	i.writeResults(w, r, label, stored, true)
}

func (i *Indexer) writeResults(w http.ResponseWriter, r *http.Request, label string, found []schema.IndexedTorrent, skipIndexing bool) {
	i.countEmpty(label, len(found))
	query := parseSearchQuery(r.Context(), r.URL.Query())
	query.indexer = label
	query.skipIndexing = skipIndexing
	results := i.postProcess(query, found)
	if results == nil {
		results = []schema.IndexedTorrent{}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(Response{
		Results:      results,
		Count:        len(results),
		IndexedCount: len(found),
	}); err != nil {
		logging.ErrorWithRequest(r).Err(err).Msg("Failed to encode response")
	}
}
