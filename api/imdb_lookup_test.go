package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/module195/torrent-indexer/cache"
)

// memStore is a valueStore in memory that remembers the expiration asked for.
type memStore struct {
	mu     sync.Mutex
	values map[string][]byte
	ttls   map[string]time.Duration
}

var _ valueStore = (*cache.Redis)(nil)

func newMemStore() *memStore {
	return &memStore{values: map[string][]byte{}, ttls: map[string]time.Duration{}}
}

func (m *memStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.values[key]; ok {
		return v, nil
	}
	return nil, errors.New("not found")
}

func (m *memStore) SetWithExpiration(_ context.Context, key string, value []byte, expiration time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[key], m.ttls[key] = value, expiration
	return nil
}

func (m *memStore) Exists(ctx context.Context, key string) (bool, error) {
	_, err := m.Get(ctx, key)
	return err == nil, nil
}

func (m *memStore) SetNX(ctx context.Context, key string, value []byte, expiration time.Duration) (bool, error) {
	if ok, _ := m.Exists(ctx, key); ok {
		return false, nil
	}
	return true, m.SetWithExpiration(ctx, key, value, expiration)
}

func (m *memStore) Del(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, key)
	delete(m.ttls, key)
	return nil
}

// only returns the single stored value and its expiration.
func (m *memStore) only(t *testing.T) (string, time.Duration) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.values) != 1 {
		t.Fatalf("%d stored values, want 1: %q", len(m.values), m.values)
	}
	for k, v := range m.values {
		return string(v), m.ttls[k]
	}
	return "", 0
}

// fakeTitleAPIs stands for TMDB, OMDb and TVmaze. OMDb and TVmaze answer with
// the real answers saved in testdata/imdb_lookup; TMDB's were written from its
// documentation (there was no key to record them).
type fakeTitleAPIs struct {
	mu     sync.Mutex
	calls  []string // "omdb t=Severance type=series y="
	status map[string]int
	hang   string
}

func startFakeTitleAPIs(t *testing.T) *fakeTitleAPIs {
	t.Helper()
	f := &fakeTitleAPIs{status: map[string]int{}}
	oldTMDB, oldOMDb, oldTV := tmdbAPIURL, omdbAPIURL, tvmazeAPIURL
	t.Cleanup(func() { tmdbAPIURL, omdbAPIURL, tvmazeAPIURL = oldTMDB, oldOMDb, oldTV })
	tmdbAPIURL = f.serve(t, "tmdb", f.tmdb)
	omdbAPIURL = f.serve(t, "omdb", f.omdb) + "/"
	tvmazeAPIURL = f.serve(t, "tvmaze", f.tvmaze)
	return f
}

func (f *fakeTitleAPIs) serve(t *testing.T, name string, answer func(*http.Request) (call, body string)) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call, body := answer(r)
		f.mu.Lock()
		f.calls = append(f.calls, name+" "+call)
		status, hang := f.status[name], f.hang == name
		f.mu.Unlock()
		if hang {
			select {
			case <-time.After(10 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		if status == 0 && body == "" {
			status = http.StatusNotFound
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (f *fakeTitleAPIs) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

func imdbSample(name string) string {
	b, err := os.ReadFile("testdata/imdb_lookup/" + name + ".json")
	if err != nil {
		panic(err)
	}
	return string(b)
}

func (f *fakeTitleAPIs) omdb(r *http.Request) (string, string) {
	q := r.URL.Query()
	call := "t=" + q.Get("t") + " type=" + q.Get("type") + " y=" + q.Get("y")
	switch call {
	case "t=Severance type=series y=":
		return call, imdbSample("omdb-severance-series")
	case "t=The Boys type=series y=":
		return call, imdbSample("omdb-the-boys-series")
	case "t=The Boys type=movie y=2022":
		return call, `{"Title":"The Boys","Year":"2022","imdbID":"tt22298582"}`
	case "t=The Boys type=movie y=2024":
		return call, imdbSample("omdb-the-boys-y2024")
	case "t=The Boys type=movie y=2026":
		return call, imdbSample("omdb-the-boys-y2026")
	case "t=Squid Game type=series y=":
		return call, imdbSample("omdb-squid-game-series")
	case "t=Ruptura type=series y=":
		return call, imdbSample("omdb-ruptura-series")
	case "t=Moana type=movie y=2026":
		return call, `{"Title":"Moana","Year":"2026","imdbID":"tt22022452"}`
	case "t=Lost in Space type=series y=":
		return call, `{"Title":"Lost in Space","Year":"1965–1968","imdbID":"tt0058824"}`
	case "t=Blade Runner 2049 type=movie y=2017":
		return call, `{"Title":"Blade Runner 2049","Year":"2017","imdbID":"tt1856101"}`
	}
	return call, imdbSample("omdb-round-6-series") // "Series not found!"
}

func (f *fakeTitleAPIs) tvmaze(r *http.Request) (string, string) {
	q := r.URL.Query().Get("q")
	switch q {
	case "Severance", "The Boys", "Ruptura", "Round 6":
		return "q=" + q, imdbSample("tvmaze-" + strings.ToLower(strings.ReplaceAll(q, " ", "-")))
	}
	return "q=" + q, "" // 404
}

func (f *fakeTitleAPIs) tmdb(r *http.Request) (string, string) {
	q := r.URL.Query()
	call := r.URL.Path
	if strings.HasPrefix(call, "/search/") {
		call += " query=" + q.Get("query") + " language=" + q.Get("language") + " year=" + q.Get("year")
	} else {
		call += " append=" + q.Get("append_to_response")
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		call += " " + auth
	}
	if key := q.Get("api_key"); key != "" {
		call += " api_key=" + key
	}
	switch r.URL.Path + " " + q.Get("query") {
	case "/search/tv Round 6":
		return call, `{"page":1,"results":[{"id":93405,"name":"Round 6","original_name":"오징어 게임","first_air_date":"2021-09-17"}],"total_results":1}`
	case "/tv/93405 ":
		return call, `{"id":93405,"status":"Ended","last_air_date":"2025-06-27","external_ids":{"imdb_id":"tt10919420"}}`
	case "/search/tv Perdidos no Espaço":
		return call, `{"results":[
			{"id":1,"name":"Perdidos no Espaço: Bastidores","original_name":"x","first_air_date":"2018-01-01"},
			{"id":2,"name":"Perdidos no Espaço","original_name":"Lost in Space","first_air_date":"1965-09-15"},
			{"id":3,"name":"Perdidos no Espaço","original_name":"Lost in Space","first_air_date":"2018-04-13"}]}`
	case "/tv/1 ": // another work with a longer name: it has an IMDb, and must not be used
		return call, `{"id":1,"status":"Ended","last_air_date":"2021-12-01","external_ids":{"imdb_id":"tt9999999"}}`
	case "/tv/2 ":
		return call, `{"id":2,"status":"Ended","last_air_date":"1968-03-06","external_ids":{"imdb_id":"tt0058824"}}`
	case "/tv/3 ":
		return call, `{"id":3,"status":"Ended","last_air_date":"2021-12-01","external_ids":{"imdb_id":"tt5232792"}}`
	case "/search/movie Divertida Mente 2":
		return call, `{"results":[{"id":1022789,"title":"Divertida Mente 2","original_title":"Inside Out 2","release_date":"2024-06-20"}]}`
	case "/movie/1022789 ":
		return call, `{"id":1022789,"status":"Released","imdb_id":"tt22022452"}`
	}
	return call, `{"page":1,"results":[],"total_results":0}`
}

func imdbLink(id string) string {
	if id == "" {
		return ""
	}
	return "https://www.imdb.com/title/" + id + "/"
}

func Test_imdbByTitle(t *testing.T) {
	startFakeTitleAPIs(t)
	withTMDB := IndexersConfig{TMDBReadToken: "token"}
	cases := []struct {
		name        string
		config      IndexersConfig
		title, year string
		series      bool
		want        string
	}{
		{"season year is not the premiere", IndexersConfig{}, "Severance", "2025", true, "tt11280740"},
		{"last season", IndexersConfig{}, "The Boys", "2026", true, "tt1190634"},
		{"documentary with a longer title", IndexersConfig{}, "Squid Game", "2025", true, "tt10919420"},
		{"series without a year", IndexersConfig{}, "The Boys", "", true, "tt1190634"},
		{"series off the air that year", IndexersConfig{}, "Lost in Space", "2019", true, ""},
		{"movie does not get the series", IndexersConfig{}, "The Boys", "2024", false, "tt30625126"},
		{"movie title only contains the asked one", IndexersConfig{}, "The Boys", "2026", false, ""},
		{"movie of the year", IndexersConfig{}, "Moana", "2026", false, "tt22022452"},
		{"number in the title is not a year", IndexersConfig{}, "Blade Runner 2049", "2017", false, "tt1856101"},
		{"release tags go on the second try", IndexersConfig{}, "Moana 4K Dublado", "2026", false, "tt22022452"},
		{"Portuguese title without TMDB", IndexersConfig{}, "Round 6", "2025", true, ""},
		{"TVmaze answers with the original name", IndexersConfig{}, "Ruptura", "2025", true, ""},
		{"Portuguese title with TMDB", withTMDB, "Round 6", "2025", true, "tt10919420"},
		{"TMDB skips the series that had ended", withTMDB, "Perdidos no Espaço", "2019", true, "tt5232792"},
		{"movie with TMDB", withTMDB, "Divertida Mente 2", "2024", false, "tt22022452"},
		{"TMDB has nothing, OMDb does", withTMDB, "Severance", "2025", true, "tt11280740"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			i := &Indexer{config: c.config}
			if got := i.imdbByTitle(context.Background(), c.title, c.year, c.series); got != imdbLink(c.want) {
				t.Errorf("imdbByTitle(%q, %q, %v) = %q, want %q", c.title, c.year, c.series, got, c.want)
			}
		})
	}
}

func Test_imdbByTitle_requests(t *testing.T) {
	apis := startFakeTitleAPIs(t)
	ctx := context.Background()
	cases := []struct {
		name        string
		config      IndexersConfig
		title, year string
		series      bool
		want        []string
	}{
		{"movie without a year", IndexersConfig{TMDBAPIKey: "k"}, "The Boys", "", false, nil},
		{"title no API answer can equal", IndexersConfig{}, "오징어 게임", "2021", true, nil},
		{"title as it came goes first", IndexersConfig{}, "Blade Runner 2049", "2017", false,
			[]string{"omdb t=Blade Runner 2049 type=movie y=2017"}},
		{"TMDB with the read token", IndexersConfig{TMDBReadToken: "tok", TMDBAPIKey: "k"}, "Round 6", "2025", true,
			[]string{"tmdb /search/tv query=Round 6 language=pt-BR year= Bearer tok", "tmdb /tv/93405 append=external_ids Bearer tok"}},
		{"TMDB with the v3 key", IndexersConfig{TMDBAPIKey: "k"}, "Divertida Mente 2", "2024", false,
			[]string{"tmdb /search/movie query=Divertida Mente 2 language=pt-BR year=2024 api_key=k", "tmdb /movie/1022789 append= api_key=k"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			apis.takeCalls()
			(&Indexer{config: c.config}).imdbByTitle(ctx, c.title, c.year, c.series)
			if got := apis.takeCalls(); !slices.Equal(got, c.want) {
				t.Errorf("calls = %q, want %q", got, c.want)
			}
		})
	}
}

func Test_imdbByTitle_cache(t *testing.T) {
	apis := startFakeTitleAPIs(t)
	ctx := context.Background()

	t.Run("found", func(t *testing.T) {
		store := newMemStore()
		i := &Indexer{store: store}
		for range 2 {
			if got := i.imdbByTitle(ctx, "Severance", "2025", true); got != imdbLink("tt11280740") {
				t.Fatalf("got %q", got)
			}
		}
		if calls := apis.takeCalls(); len(calls) != 1 {
			t.Errorf("calls = %q, want one", calls)
		}
		if v, ttl := store.only(t); v != imdbLink("tt11280740") || ttl != 7*24*time.Hour {
			t.Errorf("stored %q for %v", v, ttl)
		}
	})

	t.Run("not found, then with a TMDB key", func(t *testing.T) {
		store := newMemStore()
		i := &Indexer{store: store}
		// OMDb says Response: False and TVmaze 404
		for range 2 {
			if got := i.imdbByTitle(ctx, "Série Desconhecida", "2025", true); got != "" {
				t.Fatalf("got %q", got)
			}
		}
		if calls := apis.takeCalls(); len(calls) != 2 {
			t.Errorf("calls = %q, want one to each API", calls)
		}
		if v, ttl := store.only(t); v != imdbLookupMiss || ttl != 24*time.Hour {
			t.Errorf("stored %q for %v", v, ttl)
		}

		i.imdbByTitle(ctx, "Round 6", "2025", true)
		i.config.TMDBAPIKey = "k"
		if got := i.imdbByTitle(ctx, "Round 6", "2025", true); got != imdbLink("tt10919420") {
			t.Errorf("with the key: got %q", got)
		}
		apis.takeCalls()
	})

	for _, failing := range []string{"tmdb", "omdb", "tvmaze"} {
		t.Run(failing+" fails", func(t *testing.T) {
			apis.status[failing] = http.StatusInternalServerError
			defer delete(apis.status, failing)
			store := newMemStore()
			i := &Indexer{store: store, config: IndexersConfig{TMDBAPIKey: "k"}}
			if got := i.imdbByTitle(ctx, "Série Desconhecida", "2025", true); got != "" {
				t.Fatalf("got %q", got)
			}
			if len(store.values) != 0 {
				t.Errorf("a failure was stored: %q", store.values)
			}
			if calls := apis.takeCalls(); len(calls) != 3 {
				t.Errorf("calls = %q, want one to each API", calls)
			}
		})
	}
}

func Test_imdbByTitle_deadline(t *testing.T) {
	apis := startFakeTitleAPIs(t)
	apis.hang = "omdb"
	store := newMemStore()
	i := &Indexer{store: store}
	start := time.Now()
	if got := i.imdbByTitle(context.Background(), "Severance", "2025", true); got != "" {
		t.Errorf("got %q", got)
	}
	if d := time.Since(start); d > imdbLookupTimeout+time.Second {
		t.Errorf("took %v, limit %v", d, imdbLookupTimeout)
	}
	if len(store.values) != 0 {
		t.Errorf("a timeout was stored: %q", store.values)
	}
}

// The v3 key goes in the query string, and net/http puts the URL in its errors.
func Test_imdbAPIGet_errorHidesURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	err := imdbAPIGet(context.Background(), srv.URL+"/?api_key=secret", "", nil)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v", err)
	}
}

func Test_starckFilmesIMDBSearch(t *testing.T) {
	const catalog = "https://starckfilmes-v37.com/catalog/"
	const season = catalog + "lupin-4-temporada-2026-23-10-2026/"
	const movie = catalog + "homem-aranha-um-novo-dia-2026-05-10-2026/"
	cases := []struct {
		page   starckFilmesPage
		link   string
		title  string
		series bool
	}{
		{starckFilmesPage{Title: "Lupin 4ª Temporada"}, season, "Lupin", true},
		{starckFilmesPage{Title: "Lupin 4ª Temporada", OriginalTitle: "Lupin"}, season, "Lupin", true},
		{starckFilmesPage{Title: "Homem-Aranha: Um Novo Dia", OriginalTitle: "Spider-Man: Brand New Day"}, movie, "Spider-Man: Brand New Day", false},
		// the slugs of the older pages end at the season
		{starckFilmesPage{Title: "The Boys 1ª Temporada", OriginalTitle: "The Boys"}, catalog + "the-boys-1-temporada/", "The Boys", true},
		{starckFilmesPage{Title: "The Boys 2ª Temporada Completa", OriginalTitle: "The Boys"}, catalog + "the-boys-2-temporada-completa/", "The Boys", true},
		{starckFilmesPage{Title: "The Boys 3º Temporada", OriginalTitle: "The Boys"}, catalog + "the-boys-3-temporada/", "The Boys", true},
		{starckFilmesPage{Title: "The Boys 4ª Temporada"}, catalog + "the-boys-4-temporada", "The Boys", true},
		{starckFilmesPage{Title: "The Boys 5ª Temporada", OriginalTitle: "The Boys"}, catalog + "the-boys-5-temporada-2026-08-04-2026/", "The Boys", true},
		{starckFilmesPage{Title: "Matéria Escura 1ª Temporada", OriginalTitle: "Dark Matter"}, catalog + "matéria-escura-1-temporada/", "Dark Matter", true},
		{starckFilmesPage{Title: "Breaking Bad – Todas as Temporadas Completas"}, catalog + "breaking-bad-todas-as-temporadas-completas/", "Breaking Bad", true},
		// only one of the two says it
		{starckFilmesPage{Title: "The Boys", OriginalTitle: "The Boys"}, catalog + "the-boys-3-temporada/", "The Boys", true},
		{starckFilmesPage{Title: "The Boys 3ª Temporada", OriginalTitle: "The Boys"}, catalog + "the-boys/", "The Boys", true},
		// movies
		{starckFilmesPage{Title: "Temporada de Caça", OriginalTitle: "Open Season"}, catalog + "temporada-de-caca/", "Open Season", false},
		{starckFilmesPage{Title: "S21: A Máquina de Morte do Khmer Vermelho"}, catalog + "s21-a-maquina-de-morte/", "S21: A Máquina de Morte do Khmer Vermelho", false},
	}
	for _, c := range cases {
		if title, series := starckFilmesIMDBSearch(c.page, c.link); title != c.title || series != c.series {
			t.Errorf("%+v: got %q %v, want %q %v", c.page, title, series, c.title, c.series)
		}
	}
}

// A season page never gets the movie of the same name and year: The Boys S03 is
// of 2022, and so is a Korean movie called The Boys.
func Test_starckSeasonPageDoesNotGetTheMovie(t *testing.T) {
	apis := startFakeTitleAPIs(t)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<div class="post"><div class="capa"><div class="post-description"><h2>The Boys 3º Temporada</h2>
		<p><span>Nome Original:</span><span>The Boys</span></p><p><span>Lançamento:</span><span>2022</span></p></div></div></div>`))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := parseStarckFilmesPage(doc)
	title, series := starckFilmesIMDBSearch(page, "https://starckfilmes-v37.com/catalog/the-boys-3-temporada/")
	got := (&Indexer{}).imdbByTitle(context.Background(), title, page.Year, series)
	if calls := apis.takeCalls(); page.Year != "2022" || got != imdbLink("tt1190634") || !slices.Equal(calls, []string{"omdb t=The Boys type=series y="}) {
		t.Errorf("year %q, IMDb %q, calls %v", page.Year, got, calls)
	}
}

// The same decision on the other two sites that look the IMDb up by title.
func Test_seasonPagesAreSeries(t *testing.T) {
	for _, page := range []redeTorrentPage{
		{Title: "The Boys - 3ª Temporada", OriginalTitle: "The Boys", Series: true},
		{Title: "The Boys - 3ª Temporada", OriginalTitle: "The Boys"}, // no TVSeries in the JSON-LD
		{Title: "The Boys - Todas as Temporadas"},
		{Title: "The Boys", Series: true},
	} {
		if title, series := redeTorrentIMDBSearch(page); title != "The Boys" || !series {
			t.Errorf("rede_torrent %+v: got %q %v", page, title, series)
		}
	}
	if title, series := redeTorrentIMDBSearch(redeTorrentPage{Title: "Moana", OriginalTitle: "Moana"}); title != "Moana" || series {
		t.Errorf("rede_torrent movie: got %q %v", title, series)
	}

	for page, want := range map[string]string{
		"The Boys 3ª Temporada (2022)":            "The Boys",
		"The Boys 3º Temporada (2022)":            "The Boys",
		"The Boys 3 Temporada Torrent Dual Áudio": "The Boys",
	} {
		if title, series := torrentFilmesHDsIMDBSearch(page); title != want || !series {
			t.Errorf("torrentfilmeshds %q: got %q %v", page, title, series)
		}
	}
	if title, series := torrentFilmesHDsIMDBSearch("Moana (2026)"); title != "Moana" || series {
		t.Errorf("torrentfilmeshds movie: got %q %v", title, series)
	}
}

func Test_yearFits(t *testing.T) {
	cases := []struct {
		omdb   string
		y      int
		series bool
		want   bool
	}{
		{"2016", 2026, false, false}, // Moana (2016) não é Moana (2026)
		{"2026", 2026, false, true},
		{"2025", 2026, false, true},
		{"2021–", 2026, true, true},
		{"2021–2023", 2026, true, false},
		{"2027–", 2026, true, false},
		{"N/A", 2026, false, false},
	}
	for _, c := range cases {
		if got := yearFits(c.omdb, c.y, c.series); got != c.want {
			t.Errorf("yearFits(%q, %d, %v) = %v, want %v", c.omdb, c.y, c.series, got, c.want)
		}
	}
}

// The own OMDb key goes first, and only a refusal (401) moves to the public
// one: it is no cure for a server that is down.
func TestOMDbOwnKeyThenPublic(t *testing.T) {
	const found = `{"Title":"Nosferatu","Year":"1922","imdbID":"tt0013442","Response":"True"}`
	cases := []struct {
		name, ownKey string
		status       int // of the own key
		wantKeys     []string
		wantID       string
	}{
		{"no own key", "", 0, []string{omdbPublicKey}, "tt0013442"},
		{"own key accepted", "own", http.StatusOK, []string{"own"}, "tt0013442"},
		{"own key refused", "own", http.StatusUnauthorized, []string{"own", omdbPublicKey}, "tt0013442"},
		{"OMDb down", "own", http.StatusBadGateway, []string{"own"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var keys []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.URL.Query().Get("apikey")
				keys = append(keys, key)
				if key == "own" && c.status != http.StatusOK {
					w.WriteHeader(c.status)
					return
				}
				_, _ = w.Write([]byte(found))
			}))
			defer srv.Close()
			old := omdbAPIURL
			omdbAPIURL = srv.URL + "/"
			defer func() { omdbAPIURL = old }()

			id, err := IndexersConfig{OMDbAPIKey: c.ownKey}.lookupOMDb(context.Background(), imdbLookupQuery{title: "Nosferatu", year: "1922"})
			if id != c.wantID || !slices.Equal(keys, c.wantKeys) || (err != nil) != (c.wantID == "") {
				t.Errorf("id %q, keys %v, err %v; want %q, %v", id, keys, err, c.wantID, c.wantKeys)
			}
		})
	}
}
