package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// URLs das APIs de título; variáveis para os testes.
var (
	omdbAPIURL   = "https://www.omdbapi.com/"
	tvmazeAPIURL = "https://api.tvmaze.com/singlesearch/shows"
)

// imdbAPIMaxBody caps an OMDb/TVmaze answer (one small JSON object).
const imdbAPIMaxBody = 1 << 20

var imdbAPIClient = &http.Client{Timeout: 5 * time.Second}

// imdbAPIGet decodes the JSON at u into out; false on any failure, since a
// missing ID is the answer either way.
func imdbAPIGet(ctx context.Context, u string, out any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false
	}
	resp, err := imdbAPIClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK &&
		json.NewDecoder(io.LimitReader(resp.Body, imdbAPIMaxBody)).Decode(out) == nil
}

func imdbTitleURL(id string) string {
	return "https://www.imdb.com/title/" + id + "/"
}

var (
	reIMDBLookupTags  = regexp.MustCompile(`(?i)\s*[-:]?\s*(torrent|download|dublado|legendado|dual|audio|mkv|mp4|1080p|720p|4k|bluray|web-dl|webrip|camrip|x264|x265|hevc|aac|5\.1|remake).*$`)
	reIMDBLookupYear  = regexp.MustCompile(`(?i)\s*\b(19|20)\d{2}\b\s*`)
	reIMDBLookupSpace = regexp.MustCompile(`\s+`)
)

// fetchIMDBByTitle acha o IMDb de um título de página: OMDb com e sem o ano,
// depois TVmaze. Aceita a resposta cujo título contém os 10 primeiros
// caracteres do pedido (rede_torrent, starck-filmes, baixarapido).
func fetchIMDBByTitle(title, year string) string {
	cleanTitle := reIMDBLookupTags.ReplaceAllString(title, "")
	cleanTitle = reIMDBLookupYear.ReplaceAllString(cleanTitle, " ")
	cleanTitle = reIMDBLookupSpace.ReplaceAllString(strings.TrimSpace(cleanTitle), " ")
	cleanTitle = strings.Trim(cleanTitle, " -:")
	if len(cleanTitle) < 2 {
		return ""
	}
	prefix := strings.ToLower(cleanTitle[:min(len(cleanTitle), 10)])
	matches := func(name string) bool { return strings.Contains(strings.ToLower(name), prefix) }
	ctx := context.Background()

	var queries []url.Values
	if year != "" {
		queries = append(queries, url.Values{"t": {cleanTitle}, "y": {year}, "apikey": {"trilogy"}})
	}
	queries = append(queries, url.Values{"t": {cleanTitle}, "apikey": {"trilogy"}})
	for _, q := range queries {
		var omdb struct {
			IMDBID string `json:"imdbID"`
			Title  string `json:"Title"`
		}
		if imdbAPIGet(ctx, omdbAPIURL+"?"+q.Encode(), &omdb) && omdb.IMDBID != "" && matches(omdb.Title) {
			return imdbTitleURL(omdb.IMDBID)
		}
	}

	var tv struct {
		Name      string `json:"name"`
		Externals struct {
			IMDB string `json:"imdb"`
		} `json:"externals"`
	}
	if imdbAPIGet(ctx, tvmazeAPIURL+"?q="+url.QueryEscape(cleanTitle), &tv) && tv.Externals.IMDB != "" && matches(tv.Name) {
		return imdbTitleURL(tv.Externals.IMDB)
	}
	return ""
}

// lookupIMDBByTitleAndYear consulta o OMDb (e o TVmaze, para séries) e só aceita
// um resultado com o mesmo título e um ano compatível.
func lookupIMDBByTitleAndYear(ctx context.Context, name, year string, series bool) string {
	y, err := strconv.Atoi(year)
	if err != nil {
		return ""
	}
	q := url.Values{"t": {name}, "apikey": {"trilogy"}}
	if series {
		q.Set("type", "series")
	} else {
		q.Set("type", "movie")
		q.Set("y", year)
	}
	var omdb struct {
		IMDBID string `json:"imdbID"`
		Title  string `json:"Title"`
		Year   string `json:"Year"`
	}
	if imdbAPIGet(ctx, omdbAPIURL+"?"+q.Encode(), &omdb) && omdb.IMDBID != "" &&
		sameTitle(omdb.Title, name) && yearFits(omdb.Year, y, series) {
		return imdbTitleURL(omdb.IMDBID)
	}

	if series {
		var tv struct {
			Name      string `json:"name"`
			Premiered string `json:"premiered"`
			Ended     string `json:"ended"`
			Externals struct {
				IMDB string `json:"imdb"`
			} `json:"externals"`
		}
		if imdbAPIGet(ctx, tvmazeAPIURL+"?q="+url.QueryEscape(name), &tv) && tv.Externals.IMDB != "" &&
			sameTitle(tv.Name, name) && yearFits(firstN(tv.Premiered, 4)+"–"+firstN(tv.Ended, 4), y, true) {
			return imdbTitleURL(tv.Externals.IMDB)
		}
	}
	return ""
}

// sameTitle compara títulos sem acento, caixa e pontuação.
func sameTitle(a, b string) bool {
	na := normalizeWords(a)
	return na != "" && na == normalizeWords(b)
}

// yearFits diz se o ano do OMDb ("2016", "2021–", "2021–2023") serve para o ano da
// página. Filme: mesmo ano, com 1 de folga (estreia no Brasil). Série: no ar naquele ano.
func yearFits(omdbYear string, y int, series bool) bool {
	parts := strings.SplitN(strings.ReplaceAll(omdbYear, "-", "–"), "–", 2)
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return false
	}
	if !series {
		return start >= y-1 && start <= y+1
	}
	if start > y {
		return false
	}
	if len(parts) == 2 {
		if end, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && end < y {
			return false
		}
	}
	return true
}

func firstN(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[:n]
}
