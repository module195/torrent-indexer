package handler

import (
	"context"
	"net/url"
	"reflect"
	"slices"
	"testing"
)

// Every parameter SearchQuery reads has to survive canonicalQuery: a request
// with a parameter that isn't in cacheKeyParams would lose it before the
// handler runs, and share the cached answer of a request without it.
func Test_searchQueryParamsAreInCacheKey(t *testing.T) {
	params := url.Values{
		"q": {"lupin"}, "filter_results": {"false"}, "min_similarity": {"0.4"}, "limit": {"5"},
		"season": {"4"}, "episode": {"2"}, "year": {"2026"}, "imdb": {"https://www.imdb.com/title/tt2531336/"},
		"quality": {" 1080P "}, "audio": {"por,,en"}, "sortBy": {"date"}, "sortDirection": {"asc"},
	}
	got := parseSearchQuery(context.Background(), params)
	v := reflect.ValueOf(*got)
	for k := range v.NumField() {
		if name := v.Type().Field(k).Name; name != "skipIndexing" && name != "indexer" && v.Field(k).IsZero() {
			t.Errorf("%s is not set: add its parameter to this test and to cacheKeyParams", name)
		}
	}
	if fromKey := parseSearchQuery(context.Background(), canonicalQuery(params)); !reflect.DeepEqual(got, fromKey) {
		t.Errorf("canonicalQuery drops a parameter:\n got %+v\nwant %+v", fromKey, got)
	}
	if got.IMDb != "tt2531336" || got.Quality != "1080p" || !slices.Equal(got.Audio, []string{"brazilian", "eng"}) || *got.MinSimilarity != 0.4 {
		t.Errorf("parsed = %+v", got)
	}
}

func Test_parseSearchQueryInvalidValues(t *testing.T) {
	got := parseSearchQuery(context.Background(), url.Values{
		"filter_results": {"x"}, "min_similarity": {"NaN"}, "limit": {"-3"}, "season": {"0"}, "episode": {"abc"}, "audio": {" , "}, "imdb": {"0903747"}, "year": {"abc"}, "sortBy": {"xpto"},
	})
	want := &SearchQuery{ctx: context.Background(), IMDb: "tt0903747"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func Test_SearchQueryWithText(t *testing.T) {
	q := &SearchQuery{Q: "the tunnel", Season: 2}
	if pt := q.withText("o tunel"); pt.Q != "o tunel" || pt.Season != 2 || q.Q != "the tunnel" {
		t.Errorf("copy = %+v, original = %+v", pt, q)
	}
}
