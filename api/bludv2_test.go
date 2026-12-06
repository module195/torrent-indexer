package handler

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
)

func loadBludv2Doc(t *testing.T, name string) *goquery.Document {
	t.Helper()
	f, err := os.Open("testdata/bludv2/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	doc, err := goquery.NewDocumentFromReader(f)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func Test_extractBludv2Links(t *testing.T) {
	links := extractBludv2Links(loadBludv2Doc(t, "busca-homem.html"))
	if len(links) != 7 {
		t.Fatalf("got %d links: %v", len(links), links)
	}
	if links[3] != "https://bludv2.com/homem-aranha-um-novo-dia-torrent-2026-web-dl-1080p-dual-audio/" {
		t.Errorf("links[3] = %q", links[3])
	}
	for _, l := range links {
		// menu, genres, pagination and the "Top Séries" box stay out
		if strings.Contains(l, "/page/") || strings.Contains(l, "/generos/") || strings.Contains(l, "ranma") || strings.Contains(l, "tulsa") {
			t.Errorf("unexpected link %q", l)
		}
	}
}

func Test_bludv2ListingURL(t *testing.T) {
	for _, c := range []struct{ q, page, want string }{
		{"", "1", "/"},
		{"", "3", "/page/3/"},
		{"homem aranha", "1", "/?s=homem+aranha"},
		{"homem", "2", "/page/2/?s=homem"},
	} {
		c.want = strings.TrimSuffix(bludv2.URL, "/") + c.want
		if got := bludv2ListingURL(c.q, c.page); got != c.want {
			t.Errorf("bludv2ListingURL(%q, %q) = %q, want %q", c.q, c.page, got, c.want)
		}
	}
}

func Test_parseBludv2Page_movieWith4K(t *testing.T) {
	page, rels := parseBludv2Page(loadBludv2Doc(t, "mortal-kombat-2-2026.html"))
	if page.Title != "Mortal Kombat 2 Torrent (2026) WEB-DL 1080p/4K Dual Áudio" || page.Year != "2026" ||
		page.IMDB != "https://www.imdb.com/title/tt17490712/" || page.Date.IsZero() {
		t.Errorf("page: %+v", page)
	}
	want := []struct{ title, size, hash string }{
		{"Mortal Kombat 2 2026 WEB-DL 1080p x264 DUAL 5.1", "2.75 GB", "a8857c6a50e3e12d33e9f3ba4640b7ca03682083"},
		{"Mortal Kombat 2 2026 WEB-DL 1080p x264 FULLHD DUAL 5.1", "7.22 GB", "ca465fdd9e9ccfaf4556711bd200cb5f87e67e4e"},
		{"Mortal Kombat 2 2026 WEB-DL 2160p x265 DV HDR10+ DUAL 5.1", "20.53 GB", "1139c29d7ab84475603f21db1b36509acaae631f"},
	}
	if len(rels) != len(want) {
		t.Fatalf("got %d releases", len(rels))
	}
	for k, w := range want {
		r := rels[k]
		if r.Title != w.title || r.Size != w.size || r.InfoHash != w.hash || len(r.Trackers) != 14 ||
			!slices.Equal(audioNames(r), []string{"brazilian", "eng"}) {
			t.Errorf("#%d: %q %q %s trackers=%d audio=%v", k, r.Title, r.Size, r.InfoHash, len(r.Trackers), audioNames(r))
		}
	}
}

func Test_parseBludv2Page_episodesWithXL(t *testing.T) {
	page, rels := parseBludv2Page(loadBludv2Doc(t, "o-instituto-2a-temporada.html"))
	if page.IMDB != "https://www.imdb.com/title/tt10946316/" || page.Year != "2026" {
		t.Errorf("page: %+v", page)
	}
	if len(rels) != 5 {
		t.Fatalf("got %d releases", len(rels))
	}
	// the rows have no size; each magnet has xl=
	if rels[0].Title != "O Instituto S02E01 WEB-DL 1080p x264 DUAL 5.1" || rels[0].Size != "2.03 GB" {
		t.Errorf("#0: %q %q", rels[0].Title, rels[0].Size)
	}
	for _, r := range rels {
		if r.Size == "" || !slices.Equal(audioNames(r), []string{"brazilian", "eng"}) {
			t.Errorf("%q: size %q audio %v", r.Title, r.Size, audioNames(r))
		}
	}
}

func Test_parseBludv2Page_episodesWithoutSize(t *testing.T) {
	page, rels := parseBludv2Page(loadBludv2Doc(t, "the-boys-5a-temporada.html"))
	if page.IMDB != "https://www.imdb.com/title/tt1190634/" || page.Year != "2026" {
		t.Errorf("page: %+v", page)
	}
	if len(rels) != 7 {
		t.Fatalf("got %d releases", len(rels))
	}
	if rels[0].Title != "The Boys S05E01-02 WEB-DL 1080p x264 DUAL 5.1" {
		t.Errorf("#0 title %q", rels[0].Title)
	}
	for _, r := range rels {
		if r.Size != "" {
			t.Errorf("%q: size %q, want none", r.Title, r.Size)
		}
	}
}

func Test_parseBludv2Page_sectionsAndOldReleaseNames(t *testing.T) {
	page, rels := parseBludv2Page(loadBludv2Doc(t, "mortal-kombat-a-aniquilacao-1997.html"))
	// the title has no year: it comes from "Lançamento"
	if page.Year != "1997" || page.IMDB != "https://www.imdb.com/title/tt0119707/" {
		t.Errorf("page: %+v", page)
	}
	want := []struct {
		size  string
		audio []string
		tag   string
	}{
		{"900 MB", []string{"brazilian", "eng"}, "720p"},
		{"1.59 GB", []string{"brazilian", "eng"}, "1080p"},
		{"774 MB", []string{"brazilian", "eng"}, "720p"}, // "[DUBLADO]": getAudioFromTitle keeps the post's languages
		{"8.05 GB", []string{"brazilian", "eng"}, "1080P"},
	}
	if len(rels) != len(want) {
		t.Fatalf("got %d releases", len(rels))
	}
	for k, w := range want {
		r := rels[k]
		if r.Size != w.size || !slices.Equal(audioNames(r), w.audio) || !strings.Contains(r.Title, w.tag) || len(r.InfoHash) != 40 {
			t.Errorf("#%d: %q %q %v %s", k, r.Title, r.Size, audioNames(r), r.InfoHash)
		}
	}
	// the dn lacks the source the row tells ("BluRay 720p")
	if !strings.Contains(rels[0].Title, "BluRay") {
		t.Errorf("#0 title %q lacks the row's quality", rels[0].Title)
	}
}
