package handler

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// SearchQuery is what a search asks of the post-processors, read from the
// query string once. The scrapers read q, page and quality on their own: they
// need them before there is a result to process.
//
// A new parameter goes here and in cacheKeyParams, or the response cache would
// drop it before the handler runs; Test_searchQueryParamsAreInCacheKey fails
// when a field is missing from either.
type SearchQuery struct {
	ctx context.Context

	Q string
	// KeepAll turns the similarity filter off (filter_results=false).
	KeepAll bool
	// MinSimilarity is min_similarity (0 to 1); nil when absent or invalid.
	MinSimilarity *float32

	// Limit, Season and Episode are 0 when absent or invalid.
	Limit           int
	Season, Episode int
	Year            string   // four digits; "" when absent or invalid
	IMDb            string   // imdb, reduced to the ID when it has one
	Quality         string   // lowercase
	Audio           []string // tags the results carry ("brazilian", "eng")

	SortBy, SortDirection string

	// skipIndexing keeps the torrents out of Meilisearch: a replay of a
	// cached result was already sent when it was scraped.
	skipIndexing bool
	// indexer is the label of the indexer that scraped the torrents; "" when
	// they are not from one.
	indexer string
}

// parseSearchQuery reads params. ctx bounds the lookups the post-processors
// make for this search.
func parseSearchQuery(ctx context.Context, params url.Values) *SearchQuery {
	limit, err := strconv.Atoi(params.Get("limit"))
	if err != nil || limit < 0 {
		limit = 0
	}
	keep, err := strconv.ParseBool(params.Get("filter_results"))
	return &SearchQuery{
		ctx:           ctx,
		Q:             params.Get("q"),
		KeepAll:       err == nil && !keep, // only an explicit false
		MinSimilarity: minSimilarityParam(params.Get("min_similarity")),
		Limit:         limit,
		Season:        positiveInt(params.Get("season")),
		Episode:       positiveInt(params.Get("episode")),
		Year:          yearFilter(params.Get("year")),
		IMDb:          imdbFilter(params.Get("imdb")),
		Quality:       strings.ToLower(strings.TrimSpace(params.Get("quality"))),
		Audio:         audioFilterTags(params.Get("audio")),
		SortBy:        sortByParam(params.Get("sortBy")),
		SortDirection: params.Get("sortDirection"),
	}
}

// withText returns a copy of q that searches for text.
func (q *SearchQuery) withText(text string) *SearchQuery {
	clone := *q
	clone.Q = text
	return &clone
}

func minSimilarityParam(raw string) *float32 {
	v, err := strconv.ParseFloat(raw, 32)
	if err != nil || !(v >= 0 && v <= 1) { // NaN fails every comparison
		return nil
	}
	f := float32(v)
	return &f
}

// positiveInt reads a value that must be a positive integer; 0 means absent
// or invalid.
func positiveInt(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// sortByFields are the values torrentComparator knows.
var sortByFields = []string{
	"title", "original_title", "year", "date", "seed_count", "seeders", "leech_count", "leechers", "size", "similarity",
}

// sortByParam drops an unknown field, so the default order applies.
func sortByParam(raw string) string {
	if !slices.Contains(sortByFields, raw) {
		return ""
	}
	return raw
}

// yearFilter keeps a four-digit year. Anything else would match no result, so
// it is ignored like the other invalid values.
func yearFilter(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) != 4 || positiveInt(v) == 0 {
		return ""
	}
	return v
}

// imdbFilter accepts a full IMDb link too, and bare digits (0903747), so the
// IDs can be compared exactly (tt1234567 != tt12345678).
func imdbFilter(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if id := reIMDbIDInText.FindString(v); id != "" {
		return id
	}
	if id := reIMDbIDInText.FindString("tt" + v); id != "" {
		return id
	}
	return v
}

// audioFilterTags reads the comma-separated "audio" param.
func audioFilterTags(raw string) []string {
	var tags []string
	for _, p := range strings.Split(raw, ",") {
		if t := audioFilterTag(p); t != "" {
			tags = append(tags, t)
		}
	}
	return tags
}
