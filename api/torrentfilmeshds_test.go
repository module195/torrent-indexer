package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PuerkitoBio/goquery"
)

func Test_releaseFromButtonLabel(t *testing.T) {
	page := "Ted Lasso 1ª Temporada (2020)"
	cases := []struct{ label, want string }{
		{"🧲S01.1080p | MKV | Ep.01/05 | Dual Áudio→", "Ted.Lasso.S01E01-E05.1080p.MKV.DUAL"},
		{"🧲S01.1080p | MKV | Ep.08 | Dual Áudio→", "Ted.Lasso.S01E08.1080p.MKV.DUAL"},
		{"🧲S01.1080p | MKV | Ep.10 Final | Dual Áudio→", "Ted.Lasso.S01E10.1080p.MKV.DUAL"},
		{"S3 720p", "Ted.Lasso.S03.720p"},
		{"Baixar", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := releaseFromButtonLabel(page, c.label); got != c.want {
			t.Errorf("releaseFromButtonLabel(%q) = %q, want %q", c.label, got, c.want)
		}
	}
}

func Test_isGluedRelease(t *testing.T) {
	for _, s := range []string{"COMANDO.TO-TedLassoS01E01-05720p", "TedLassoS01E091080pDUAL", "TedLassoS04E07WEB-DL1080px264DUAL5.1"} {
		if !isGluedRelease(s) {
			t.Errorf("isGluedRelease(%q) = false", s)
		}
	}
	for _, s := range []string{"Ted.Lasso.S01E01.1080p.WEB-DL", "Ted Lasso S01E01-E05 720p", "Ted.Lasso.1080p"} {
		if isGluedRelease(s) {
			t.Errorf("isGluedRelease(%q) = true", s)
		}
	}
}

func loadTorrentFilmesHDsFixture(t *testing.T, name string) *goquery.Document {
	t.Helper()
	f, err := os.Open("testdata/torrentfilmeshds/" + name)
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

func Test_extractTorrentFilmesHDsLinks_search(t *testing.T) {
	links := extractTorrentFilmesHDsLinks(loadTorrentFilmesHDsFixture(t, "busca-lupin.html"))
	want := []string{
		"https://www.torrentfilmehds.org/lupin-4a-temporada-2026/",
		"https://www.torrentfilmehds.org/lupin-3a-temporada-2023/",
		"https://www.torrentfilmehds.org/lupin-2a-temporada-2022/",
		"https://www.torrentfilmehds.org/lupin-1a-temporada-2021/",
	}
	if strings.Join(links, " ") != strings.Join(want, " ") {
		t.Errorf("links = %v, want %v", links, want)
	}
}

// A busca por "300" acha posts que só citam o número no texto. Os cards têm a
// marcação de v2-busca-the-boys.html.
func Test_numericTitleLinks(t *testing.T) {
	card := func(slug, title string) string {
		return `<article class="film-card"><a class="film-card-link" href="https://site.example/` + slug + `/" aria-label="Ver ` + title +
			` Dublado e Legendado Download"><h3 class="film-card-title">` + title + `</h3></a></article>`
	}
	page := card("a", "300 (2006)") + card("b", "300: A Ascensão do Império (2014)") + card("c", "The Boys 5ª Temporada (2026)") +
		card("d", "Projeto X3000 (2020)") + card("e", "2012 (2009)") + card("f", "Os Vingadores (2012)") +
		`<a class="film-card-link" href="https://site.example/sem-titulo/"></a>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	links := extractTorrentFilmesHDsLinks(doc)
	if len(links) != 7 {
		t.Fatalf("links = %v", links)
	}
	for q, want := range map[string]string{"300": "a b sem-titulo", " 2012 ": "e sem-titulo", "5": "sem-titulo"} {
		var got []string
		for _, link := range numericTitleLinks(doc, links, q) {
			got = append(got, strings.Trim(strings.TrimPrefix(link, "https://site.example"), "/"))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("q=%q: %v, want %s", q, got, want)
		}
	}
	for q, want := range map[string]bool{"300": true, "1917": true, "": false, "24 horas": false, "tt0416449": false} {
		if isNumericQuery(q) != want {
			t.Errorf("isNumericQuery(%q) != %v", q, want)
		}
	}
}

// A listagem com posts, mas nenhum com o número no título, é "nada encontrado":
// nem falha, nem abre os posts.
func Test_torrentFilmesHDs_numericWithoutMatch(t *testing.T) {
	var posts atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			posts.Add(1)
		}
		_, _ = w.Write([]byte(`<html><body><a class="film-card-link" href="http://` + r.Host + `/outro/"><h3 class="film-card-title">Outro Filme (2020)</h3></a></body></html>`))
	}))
	defer site.Close()
	i := newTfhdsTestIndexer(t, site)
	resp, err := i.fetchTorrentFilmesHDs(t.Context(), "300", "1")
	if err != nil || resp.Results == nil || len(resp.Results) != 0 || posts.Load() != 0 {
		t.Fatalf("resp = %+v, err = %v, posts = %d", resp, err, posts.Load())
	}
}

func Test_normalizeMagnet_mangledTrackers(t *testing.T) {
	in := "magnet:?xt=urn:btih:abc&#038;dn=X&#038;tr=udptracker.openbittorrent.com80announce&#038;tr=udptracker.opentrackr.org1337announce"
	want := "magnet:?xt=urn:btih:abc&dn=X&tr=udp://tracker.openbittorrent.com:80/announce&tr=udp://tracker.opentrackr.org:1337/announce"
	if got := normalizeMagnet(in); got != want {
		t.Errorf("normalizeMagnet() = %q, want %q", got, want)
	}
	ok := "magnet:?xt=urn:btih:abc&tr=udp://tracker.opentrackr.org:1337/announce&tr=udp%3A%2F%2Fopen.stealth.si%3A80%2Fannounce"
	if got := normalizeMagnet(ok); got != ok {
		t.Errorf("normalizeMagnet() changed a valid magnet: %q", got)
	}
}

func Test_normalizeMagnet_translatedAnnounce(t *testing.T) {
	in := "magnet:?xt=urn:btih:abc&amp;tr=udp%3A%2F%2Fevan.im%3A6969%2Fanunciar&amp;tr=udp://r.l5.ca:6969/anunciar"
	want := "magnet:?xt=urn:btih:abc&tr=udp%3A%2F%2Fevan.im%3A6969%2Fannounce&tr=udp://r.l5.ca:6969/announce"
	if got := normalizeMagnet(in); got != want {
		t.Errorf("normalizeMagnet() = %q, want %q", got, want)
	}
}

func Test_audioFromButtonLabel(t *testing.T) {
	cases := []struct {
		label string
		want  string
	}{
		{"S04.1080p | MKV | 7.49 GB | Dual Áudio", "Português,Inglês"},
		{"1080p.TELESYNC | 4.43 GB | Inglês", "Inglês"},
		{"CAMRip | MKV | 2.21 GB | Dublado", "Português"},
		{"1080p | Legendado", ""},
		{"Baixar", ""},
	}
	for _, c := range cases {
		var got []string
		for _, a := range audioFromButtonLabel(c.label) {
			got = append(got, string(a))
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("audioFromButtonLabel(%q) = %v, want %q", c.label, got, c.want)
		}
	}
}

// Páginas reais (25/10/2026): cada magnet tem um botão com áudio e tamanho próprios.
func Test_buildTorrentFilmesHDsRelease_pages(t *testing.T) {
	type want struct{ hash, audio, size, tracker string }
	cases := []struct {
		page string
		want []want
	}{
		{"lupin-4a-temporada-2026.html", []want{
			{"829160119aa195c8c5372f331538b205675eb07c", "Português,Inglês", "7.49 GB", "udp://tracker.opentrackr.org:1337/announce"},
		}},
		{"street-fighter-2026.html", []want{
			{"21b8cc8dd8ff5b845d02f7a360b25b4257fcb3e3", "Inglês", "4.43 GB", "udp://tracker.bittor.pw:1337/announce"},
			{"0534a846a244a36502e53a65820e5e97b67388bd", "Inglês", "5.11 GB", "udp://tracker.bittor.pw:1337/announce"},
			// xl= (3603989927 bytes) vence o rótulo, que diz 2.21 GB
			{"740c14a957280a9d5b4cd6d790ef91067d39f062", "Português", "3.36 GB", "udp://tracker.openbittorrent.com:80/announce"},
		}},
	}
	for _, c := range cases {
		doc := loadTorrentFilmesHDsFixture(t, c.page)
		title := strings.TrimSpace(doc.Find(".titulo").First().Text())
		var got []want
		doc.Find("a[href^='magnet:']").Each(func(_ int, s *goquery.Selection) {
			href, _ := s.Attr("href")
			rel, ok := buildTorrentFilmesHDsRelease(title, href, torrentFilmesHDsButtonLabel(s), nil, "")
			if !ok {
				t.Errorf("%s: release rejected: %s", c.page, href)
				return
			}
			var audio []string
			for _, a := range rel.audio {
				audio = append(audio, string(a))
			}
			got = append(got, want{rel.infoHash, strings.Join(audio, ","), rel.size, rel.trackers[0]})
		})
		if len(got) != len(c.want) {
			t.Fatalf("%s: %d releases, want %d: %+v", c.page, len(got), len(c.want), got)
		}
		for k := range got {
			if got[k] != c.want[k] {
				t.Errorf("%s #%d = %+v, want %+v", c.page, k, got[k], c.want[k])
			}
		}
	}
}

// Tema novo (torrentfilmeshd12.com, 24/12/2026).
func Test_torrentFilmesHDs_newTheme(t *testing.T) {
	links := extractTorrentFilmesHDsLinks(loadTorrentFilmesHDsFixture(t, "v2-busca-the-boys.html"))
	if len(links) != 5 || links[0] != "https://www.torrentfilmeshd12.com/the-boys-5a-temporada-2026/" {
		t.Errorf("links = %v", links)
	}
	for file, want := range map[string]string{
		"v2-o-instituto-2a-temporada-2026.html":           "O Instituto 2ª Temporada (2026)",
		"v2-homem-aranha-um-novo-dia-2026.html":           "Homem-Aranha: Um Novo Dia (2026)",
		"v2-the-boys-5a-temporada-2026-sem-magnet.html":   "The Boys 5ª Temporada (2026)",
		"lupin-4a-temporada-2026.html" /* tema antigo */ : "Lupin 4ª Temporada (2026) Torrent Dual Áudio Download",
	} {
		doc := loadTorrentFilmesHDsFixture(t, file)
		if got := torrentFilmesHDsPageTitle(doc); got != want {
			t.Errorf("%s: title = %q, want %q", file, got, want)
		}
		if strings.HasPrefix(file, "v2-") && getPublishedDateFromMeta(doc).IsZero() {
			t.Errorf("%s: no date", file)
		}
	}
	if n := len(tfhdsFixtureReleases(t, "v2-the-boys-5a-temporada-2026-sem-magnet.html")); n != 0 {
		t.Errorf("%d releases in a post without magnets", n)
	}
}
