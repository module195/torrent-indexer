package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/logging"
)

// URLs das APIs de título; variáveis para os testes.
var (
	tmdbAPIURL   = "https://api.themoviedb.org/3"
	omdbAPIURL   = "https://www.omdbapi.com/"
	tvmazeAPIURL = "https://api.tvmaze.com/singlesearch/shows"
)

const (
	// imdbAPIMaxBody caps an API answer (one small JSON object or one page of
	// TMDB search results).
	imdbAPIMaxBody = 1 << 20
	// imdbLookupTimeout é o teto da busca de uma página, somando todas as APIs.
	imdbLookupTimeout = 2 * time.Second
	// tmdbMaxCandidates limita os resultados do TMDB com o mesmo título que são
	// abertos (uma chamada cada).
	tmdbMaxCandidates = 3

	imdbLookupTTL     = 7 * 24 * time.Hour
	imdbLookupMissTTL = 24 * time.Hour
	// imdbLookupMiss é o valor guardado para "não achei".
	imdbLookupMiss = "-"
)

var imdbAPIClient = &http.Client{Timeout: 5 * time.Second}

// imdbAPIStatusError é uma resposta com status diferente de 200.
type imdbAPIStatusError int

func (e imdbAPIStatusError) Error() string { return "status " + strconv.Itoa(int(e)) }

// imdbAPIGet decodifica em out o JSON de u. bearer vazio não vai no pedido.
func imdbAPIGet(ctx context.Context, u, bearer string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return errors.New("invalid request URL")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := imdbAPIClient.Do(req)
	if err != nil {
		// url.Error traz a URL inteira, com a chave da API
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return imdbAPIStatusError(resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, imdbAPIMaxBody)).Decode(out)
}

var (
	reIMDBLookupTags  = regexp.MustCompile(`(?i)\s*[-:]?\s*(torrent|download|dublado|legendado|dual|audio|mkv|mp4|1080p|720p|4k|bluray|web-dl|webrip|camrip|x264|x265|hevc|aac|5\.1|remake).*$`)
	reIMDBLookupYear  = regexp.MustCompile(`(?i)\s*\b(19|20)\d{2}\b\s*`)
	reIMDBLookupSpace = regexp.MustCompile(`\s+`)
)

// cleanIMDBTitle tira do título as tags de release e os anos. Estraga títulos
// como "Blade Runner 2049" e "1917", por isso só vale como segunda tentativa.
func cleanIMDBTitle(title string) string {
	title = reIMDBLookupTags.ReplaceAllString(title, "")
	title = reIMDBLookupYear.ReplaceAllString(title, " ")
	title = reIMDBLookupSpace.ReplaceAllString(strings.TrimSpace(title), " ")
	return strings.Trim(title, " -:")
}

// reAllSeasonsTail é o fim do título de uma página com a série inteira.
var reAllSeasonsTail = regexp.MustCompile(`(?i)[\s:–-]*\btodas\s+as\s+temporadas\b.*$`)

// cutSeason tira a temporada do fim do título ("Lupin 4ª Temporada" -> "Lupin")
// e diz se ela estava lá. Página com temporada no título é de série: buscada
// como filme, pega o filme de mesmo nome que saiu no ano da temporada. Num
// título que começa pelo que parece temporada ("S21") não sobra nome, e found é
// false.
func cutSeason(title string) (name string, found bool) {
	title = strings.TrimSpace(title)
	name = strings.TrimSpace(reSeasonTitleTail.ReplaceAllString(reAllSeasonsTail.ReplaceAllString(title, ""), ""))
	return name, name != "" && name != title
}

// imdbTitleLookup acha o link do IMDb de um título, ou "" (ver Indexer.imdbByTitle).
type imdbTitleLookup func(ctx context.Context, title, year string, series bool) string

// imdbByTitle acha o IMDb de uma página que não traz o link. O título vem sem o
// sufixo de temporada. year é o ano da página: num filme é obrigatório; numa
// série é o da temporada, então só confere se ela estava no ar.
//
// Só aceita título igual e ano compatível: na dúvida devolve "", porque um ID
// errado faz o guindex descartar o torrent, e vazio não.
func (i *Indexer) imdbByTitle(ctx context.Context, title, year string, series bool) string {
	defer phaseMeterFrom(ctx).time(stepIMDb)()

	title = strings.Join(strings.Fields(title), " ")
	year = reYearWord.FindString(year)
	if normalizeWords(title) == "" || (!series && year == "") {
		return ""
	}

	// tmdb na chave: ligar o TMDB não herda os "não achei" de antes
	key := cache.Key(cache.KindMeta, fmt.Sprintf("imdb:title:tmdb=%t:series=%t:%s:%s",
		i.config.tmdbEnabled(), series, year, strings.ToLower(title)), "")
	if i.store != nil {
		if v, err := i.store.Get(ctx, key); err == nil && len(v) > 0 {
			if string(v) == imdbLookupMiss {
				return ""
			}
			return string(v)
		}
	}

	link, complete := i.lookupIMDBByTitle(ctx, title, year, series)
	if i.store == nil || (link == "" && !complete) {
		return link
	}
	value, ttl := link, imdbLookupTTL
	if link == "" {
		value, ttl = imdbLookupMiss, imdbLookupMissTTL
	}
	if err := i.store.SetWithExpiration(ctx, key, []byte(value), ttl); err != nil {
		logging.Debug().Err(err).Str("title", title).Msg("Failed to cache IMDb lookup")
	}
	return link
}

// lookupIMDBByTitle consulta as APIs dentro de imdbLookupTimeout: primeiro com o
// título como veio, depois com o título limpo. complete diz que todas as APIs
// consultadas responderam; sem isso, link vazio não quer dizer "não existe".
func (i *Indexer) lookupIMDBByTitle(ctx context.Context, title, year string, series bool) (link string, complete bool) {
	ctx, cancel := context.WithTimeout(ctx, imdbLookupTimeout)
	defer cancel()

	type api struct {
		name   string
		lookup func(context.Context, imdbLookupQuery) (string, error)
	}
	var apis []api
	if i.config.tmdbEnabled() {
		apis = append(apis, api{"tmdb", i.config.lookupTMDB})
	}
	apis = append(apis, api{"omdb", i.config.lookupOMDb})
	if series {
		apis = append(apis, api{"tvmaze", lookupTVmaze})
	}

	titles := []string{title}
	if clean := cleanIMDBTitle(title); clean != title && normalizeWords(clean) != "" {
		titles = append(titles, clean)
	}
	complete = true
	for _, t := range titles {
		for _, a := range apis {
			id, err := a.lookup(ctx, imdbLookupQuery{title: t, year: year, series: series})
			if err != nil {
				logging.Warn().Err(err).Str("api", a.name).Str("title", t).Msg("IMDb lookup by title failed")
				complete = false
				if ctx.Err() != nil {
					return "", false
				}
				continue
			}
			if id = reIMDbIDInText.FindString(id); id != "" {
				return "https://www.imdb.com/title/" + id + "/", true
			}
		}
	}
	return "", complete
}

// imdbLookupQuery é uma consulta a uma API de título. year são 4 dígitos, ou
// vazio (só em série).
type imdbLookupQuery struct {
	title, year string
	series      bool
}

// fits confere o ano ou período que a API devolveu ("2016", "2021–2023").
func (q imdbLookupQuery) fits(period string) bool {
	y, err := strconv.Atoi(q.year)
	if err != nil {
		return q.series
	}
	return yearFits(period, y, q.series)
}

// As funções lookup* devolvem o ID do IMDb, "" quando a API respondeu e não tem
// o título, ou erro quando ela falhou.

// omdbPublicKey é uma chave conhecida, que não é nossa e pode parar sem aviso:
// serve sem OMDB_API_KEY, ou quando o OMDb recusa a própria.
const omdbPublicKey = "trilogy"

// lookupOMDb usa a chave própria (OMDB_API_KEY) e só passa para a pública
// quando o OMDb responde 401, que é chave inválida ou limite do dia atingido.
func (c IndexersConfig) lookupOMDb(ctx context.Context, q imdbLookupQuery) (string, error) {
	if c.OMDbAPIKey != "" {
		id, err := lookupOMDbWithKey(ctx, q, c.OMDbAPIKey)
		if !errors.Is(err, imdbAPIStatusError(http.StatusUnauthorized)) {
			return id, err
		}
		logging.Warn().Msg("OMDb refused OMDB_API_KEY (invalid, or over its daily limit); using the public key")
	}
	return lookupOMDbWithKey(ctx, q, omdbPublicKey)
}

func lookupOMDbWithKey(ctx context.Context, q imdbLookupQuery, key string) (string, error) {
	params := url.Values{"t": {q.title}, "apikey": {key}}
	if q.series {
		params.Set("type", "series")
	} else {
		params.Set("type", "movie")
		params.Set("y", q.year)
	}
	var res struct {
		IMDBID string `json:"imdbID"`
		Title  string `json:"Title"`
		Year   string `json:"Year"`
	}
	// "não achei" é 200 com {"Response":"False"}, que deixa res vazio
	if err := imdbAPIGet(ctx, omdbAPIURL+"?"+params.Encode(), "", &res); err != nil {
		return "", err
	}
	if !sameTitle(res.Title, q.title) || !q.fits(res.Year) {
		return "", nil
	}
	return res.IMDBID, nil
}

func lookupTVmaze(ctx context.Context, q imdbLookupQuery) (string, error) {
	var res struct {
		Name      string `json:"name"`
		Premiered string `json:"premiered"`
		Ended     string `json:"ended"`
		Externals struct {
			IMDB string `json:"imdb"`
		} `json:"externals"`
	}
	err := imdbAPIGet(ctx, tvmazeAPIURL+"?q="+url.QueryEscape(q.title), "", &res)
	if errors.Is(err, imdbAPIStatusError(http.StatusNotFound)) {
		return "", nil // é como o TVmaze diz que não achou
	}
	if err != nil {
		return "", err
	}
	if !sameTitle(res.Name, q.title) || !q.fits(firstN(res.Premiered, 4)+"–"+firstN(res.Ended, 4)) {
		return "", nil
	}
	return res.Externals.IMDB, nil
}

// tmdbEnabled diz se há credencial do TMDB.
func (c IndexersConfig) tmdbEnabled() bool {
	return c.TMDBReadToken != "" || c.TMDBAPIKey != ""
}

func (c IndexersConfig) tmdbGet(ctx context.Context, path string, params url.Values, out any) error {
	// a chave v3 só vai na query string; com o read token (v4) ela fica de fora
	if c.TMDBReadToken == "" {
		params.Set("api_key", c.TMDBAPIKey)
	}
	return imdbAPIGet(ctx, tmdbAPIURL+path+"?"+params.Encode(), c.TMDBReadToken, out)
}

// lookupTMDB busca o título em pt-BR e abre os resultados de título igual (o
// nome em português ou o original) para ler o IMDb.
func (c IndexersConfig) lookupTMDB(ctx context.Context, q imdbLookupQuery) (string, error) {
	kind := "movie"
	params := url.Values{"query": {q.title}, "language": {"pt-BR"}}
	if q.series {
		kind = "tv"
	} else {
		params.Set("year", q.year)
	}
	var found struct {
		Results []struct {
			ID            int    `json:"id"`
			Title         string `json:"title"` // filme
			OriginalTitle string `json:"original_title"`
			ReleaseDate   string `json:"release_date"`
			Name          string `json:"name"` // série
			OriginalName  string `json:"original_name"`
			FirstAirDate  string `json:"first_air_date"`
		} `json:"results"`
	}
	if err := c.tmdbGet(ctx, "/search/"+kind, params, &found); err != nil {
		return "", err
	}

	opened := 0
	for _, r := range found.Results {
		name, original, period := r.Title, r.OriginalTitle, firstN(r.ReleaseDate, 4)
		if q.series {
			name, original, period = r.Name, r.OriginalName, firstN(r.FirstAirDate, 4)+"–"
		}
		if (!sameTitle(name, q.title) && !sameTitle(original, q.title)) || !q.fits(period) {
			continue
		}
		if opened == tmdbMaxCandidates {
			break
		}
		opened++
		var details struct {
			IMDBID      string `json:"imdb_id"` // filme
			Status      string `json:"status"`  // série
			LastAirDate string `json:"last_air_date"`
			ExternalIDs struct {
				IMDBID string `json:"imdb_id"`
			} `json:"external_ids"`
		}
		// a busca não diz quando a série acabou; os detalhes dizem, e trazem os
		// IDs externos na mesma chamada
		params := url.Values{}
		if q.series {
			params.Set("append_to_response", "external_ids")
		}
		if err := c.tmdbGet(ctx, fmt.Sprintf("/%s/%d", kind, r.ID), params, &details); err != nil {
			return "", err
		}
		id := details.IMDBID
		if q.series {
			id = details.ExternalIDs.IMDBID
			if details.Status == "Ended" || details.Status == "Canceled" {
				period += firstN(details.LastAirDate, 4)
			}
		}
		if id != "" && q.fits(period) {
			return id, nil
		}
	}
	return "", nil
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
