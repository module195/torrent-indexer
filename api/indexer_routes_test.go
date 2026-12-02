package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A query the indexer can't search for gets an empty list without reaching
// the site handler; everything else goes through.
func Test_SkipUnsupportedQuery(t *testing.T) {
	cases := []struct {
		indexer, q string
		through    bool
	}{
		{"betor", "tt11198330", true},
		{"bludv_ru", "tt11198330", true},
		{"bludv_ru", " TT11198330", true},
		{"rede_torrent", "duna", true},
		{"rede_torrent", "tt11198330", false},
		{"torrentfilmeshds", "tt11198330", false},
		{"betor", "duna", false},
		{"betor", "", true},
	}
	for _, c := range cases {
		capab, ok := capabilityFor(c.indexer)
		if !ok {
			t.Fatalf("%s is not active", c.indexer)
		}
		reached := false
		next := func(http.ResponseWriter, *http.Request) { reached = true }
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/indexers/"+c.indexer, nil)
		req.URL.RawQuery = "q=" + c.q
		SkipUnsupportedQuery(capab, next)(rec, req)
		if reached != c.through {
			t.Errorf("%s q=%q: reached handler = %v, want %v", c.indexer, c.q, reached, c.through)
		}
		if !c.through && (rec.Header().Get("X-Cache") != "BYPASS" || rec.Body.String() != "{\"results\":[],\"count\":0}\n") {
			t.Errorf("%s q=%q: X-Cache %q body %q", c.indexer, c.q, rec.Header().Get("X-Cache"), rec.Body.String())
		}
	}
}

// Every active indexer has a route, built from its capability.
func Test_IndexerRoutesCoverActiveIndexers(t *testing.T) {
	routes := IndexerRoutes(&Indexer{}, nil, NewIndexerStats())
	for _, c := range ActiveIndexers {
		if c.handle == nil || routes[c.Name] == nil {
			t.Errorf("%s: no handler", c.Name)
		}
	}
	if len(routes) != len(ActiveIndexers) {
		t.Errorf("%d routes for %d indexers", len(routes), len(ActiveIndexers))
	}
}

func Test_publicSiteURL(t *testing.T) {
	cases := map[string]string{
		"https://bludv.ru":                        "https://bludv.ru",
		"https://user:pass@mirror.local/x/?k=v#f": "https://mirror.local/x/",
		"not a url":                               "",
	}
	for in, want := range cases {
		if got := publicSiteURL(in); got != want {
			t.Errorf("publicSiteURL(%q) = %q, want %q", in, got, want)
		}
	}
}
