package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/sync/singleflight"

	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/magnet"
	"github.com/module195/torrent-indexer/schema"
	goscrape "github.com/module195/torrent-indexer/scrape"
	"github.com/module195/torrent-indexer/utils"
)

var torrentFilmesHDs = IndexerMeta{
	Label:       "torrentfilmeshds",
	URL:         utils.GetIndexerURLFromEnv("INDEXER_TORRENTFILMESHDS_URL", "https://www.torrentfilmeshd12.com"),
	SearchURL:   "?s=",
	PagePattern: "page/%s/",

	EmptyResults: ".film-grid .empty-state",
	// some posts (all of The Boys, Mortal Kombat 2) have an empty download block
	PostsWithoutMagnet: true,
}

// torrentFilmesHDsPeers busca os seeders; variável para os testes não saírem à rede.
var torrentFilmesHDsPeers = goscrape.GetLeechsAndSeeds

// singleflight para coalescer requests idênticos concorrentes
var tfhdsSF singleflight.Group

// Cache de resultado por query (TTL curto, complementa o cache de documentos do Redis)
const tfhdsResultCacheTTL = 5 * time.Minute

// Tempo máximo de uma busca compartilhada via singleflight
const tfhdsFetchTimeout = 2 * time.Minute

// Bounds on what a scraped page can make the indexer fetch at once. A page
// with hundreds of link.php anchors used to start one fetch per anchor, all
// at the same time, each able to buffer 16 MiB (security audit 18/11).
const (
	// tfhdsPageConcurrency limits how many detail pages are opened at once.
	tfhdsPageConcurrency = 6
	// tfhdsLinkPHPConcurrency limits the link.php fetches of one page.
	tfhdsLinkPHPConcurrency = 6
	// tfhdsMaxLinkPHP caps the distinct link.php anchors followed per page;
	// a season page has one per episode and quality.
	tfhdsMaxLinkPHP = 64
)

// tfhdsResultKey is the Redis key of the raw result of q on page ("" is "1").
func tfhdsResultKey(q, page string) string {
	if page == "" {
		page = "1"
	}
	return fmt.Sprintf("tfhds:raw:%s:%s", q, page)
}

// TorrentFilmesHDsCached reports whether the handler would answer query from
// its own result cache, without scraping (the cached hook of its capability).
func (i *Indexer) TorrentFilmesHDsCached(ctx context.Context, query url.Values) bool {
	q := query.Get("q")
	if _, isIMDb := IMDbIDFromQuery(q); q == "" || isIMDb || i.redis == nil {
		return false
	}
	ok, err := i.redis.Exists(ctx, tfhdsResultKey(q, pageValue(query.Get("page"))))
	return err == nil && ok
}

func (i *Indexer) HandlerTorrentFilmesHDsIndexer(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	defer i.observeIndexerRequest(torrentFilmesHDs.Label, start)

	ctx := r.Context()
	// this route has its own cache instead of the response cache, so nocache is honored here
	fresh := wantsFresh(r)
	q := r.URL.Query().Get("q")
	page := pageParam(r)
	if page == "" {
		page = "1"
	}

	// Chave de cache/singleflight: query + página.
	// O cache guarda o resultado BRUTO (antes dos post-processors), pois os
	// post-processors dependem de parâmetros do request que não estão na chave.
	cacheKey := tfhdsResultKey(q, page)

	cacheStatus := "MISS"
	// fetchedHere: this request ran the scrape (not a cache hit nor a
	// follower of the singleflight), so it is the one that feeds Meilisearch
	fetchedHere := false

	// 1. Tenta cache de resultado (Redis)
	var raw []byte
	var err error
	if !fresh {
		raw, err = i.redis.Get(ctx, cacheKey)
	}
	if !fresh && err == nil && len(raw) > 0 {
		i.metrics.CacheHits.WithLabelValues("tfhds_result").Inc()
		cacheStatus = "HIT"
	} else {
		i.metrics.CacheMisses.WithLabelValues("tfhds_result").Inc()

		// 2. Singleflight: só uma execução por cacheKey concorrente.
		// O contexto não é cancelado se o primeiro cliente desconectar, para não
		// derrubar os demais requests que compartilham o resultado.
		v, err, shared := tfhdsSF.Do(cacheKey, func() (interface{}, error) {
			fetchedHere = true
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tfhdsFetchTimeout)
			defer cancel()
			resp, err := i.fetchTorrentFilmesHDs(fetchCtx, q, page)
			if err != nil {
				return nil, err
			}
			body, err := json.Marshal(resp)
			if err != nil {
				return nil, err
			}
			_ = i.redis.SetWithExpiration(fetchCtx, cacheKey, body, tfhdsResultCacheTTL)
			return body, nil
		})
		if err != nil {
			logging.Error().Err(err).Str("q", q).Msg("Failed to fetch torrentfilmeshds")
			i.writeIndexerError(w, torrentFilmesHDs.Label, err)
			return
		}
		raw = v.([]byte)
		if shared {
			cacheStatus = "SHARED"
		}
	}

	// cada request decodifica sua própria cópia, evitando data race entre
	// post-processors de requests que compartilharam o singleflight
	var resp Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		logging.Error().Err(err).Str("q", q).Msg("Failed to decode torrentfilmeshds result")
		i.writeIndexerError(w, torrentFilmesHDs.Label, err)
		return
	}

	// Aplica post-processors no handler, com os parâmetros deste request. Um HIT
	// (ou quem só esperou o singleflight) não reenvia ao Meilisearch o que
	// quem fez o scrape já enviou.
	query := parseSearchQuery(ctx, r.URL.Query())
	query.indexer = torrentFilmesHDs.Label
	query.skipIndexing = !fetchedHere
	if fetchedHere {
		i.countEmpty(torrentFilmesHDs.Label, len(resp.Results))
	}
	resp.Results = i.postProcess(query, resp.Results)
	resp.Count = len(resp.Results)

	body, err := json.Marshal(resp)
	if err != nil {
		i.writeIndexerError(w, torrentFilmesHDs.Label, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cache", cacheStatus)
	_, _ = w.Write(body)
}

// fetchTorrentFilmesHDs faz o trabalho pesado (busca + scrape) isolado do handler HTTP.
func (i *Indexer) fetchTorrentFilmesHDs(ctx context.Context, q, page string) (Response, error) {
	var targetURL string
	if q != "" {
		targetURL = torrentFilmesHDs.URL + torrentFilmesHDs.SearchURL + url.QueryEscape(q)
		if page != "1" {
			targetURL += "&paged=" + page
		}
	} else if page != "1" {
		targetURL = torrentFilmesHDs.URL + fmt.Sprintf(torrentFilmesHDs.PagePattern, page)
	} else {
		targetURL = torrentFilmesHDs.URL
	}

	logging.Info().
		Str("target_url", targetURL).
		Str("q", q).
		Msg("Processing indexer request")

	// listagem muda a cada lançamento: só o cache curto do requester
	doc, err := getListingDocument(ctx, i, targetURL, torrentFilmesHDs.URL)
	if err != nil {
		return Response{}, fmt.Errorf("failed to get document: %w", err)
	}

	links := extractTorrentFilmesHDsLinks(doc)
	if isNumericQuery(q) && len(links) > 0 {
		links = numericTitleLinks(doc, links, q)
		if len(links) == 0 {
			return Response{Results: []schema.IndexedTorrent{}, Count: 0}, nil
		}
	}

	// Fallback: se não achou nada e é uma busca, tenta queries simplificadas
	if len(links) == 0 && q != "" && page == "1" {
		for _, altQ := range buildSmartFallbackQueries(q) {
			altURL := torrentFilmesHDs.URL + torrentFilmesHDs.SearchURL + url.QueryEscape(altQ)
			logging.Info().
				Str("original_q", q).
				Str("fallback_q", altQ).
				Str("url", altURL).
				Msg("Trying fallback search")

			altDoc, err := getListingDocument(ctx, i, altURL, torrentFilmesHDs.URL)
			if err != nil {
				continue
			}
			links = extractTorrentFilmesHDsLinks(altDoc)
			if len(links) > 0 {
				logging.Info().
					Str("fallback_q", altQ).
					Int("links", len(links)).
					Msg("Fallback search found results")
				break
			}
		}
	}

	if len(links) == 0 {
		if err := checkListing(ctx, torrentFilmesHDs, page, doc, 0, 0); err != nil {
			return Response{}, err
		}
		logging.Info().Str("url", targetURL).Msg("No links found")
		return Response{Results: []schema.IndexedTorrent{}, Count: 0}, nil
	}

	var pageErrs []error // only touched by the error handler, which runs in this goroutine
	sem := make(chan struct{}, tfhdsPageConcurrency)
	indexedTorrents := utils.ParallelFlatMap(links, func(link string) ([]schema.IndexedTorrent, error) {
		sem <- struct{}{}
		defer func() { <-sem }()
		return getTorrentsTorrentFilmesHDs(ctx, i, link)
	}, func(err error) {
		logging.Error().Err(err).Str("q", q).Msg("Failed to open torrentfilmeshds post")
		pageErrs = append(pageErrs, err)
	})
	// PostsWithoutMagnet spares posts that opened and had no magnet; posts that
	// didn't open (the site answers 429 to bursts) are a failure, not an empty
	// result to keep in the cache.
	if len(indexedTorrents) == 0 && len(pageErrs) > 0 {
		return Response{}, fmt.Errorf("no torrents, %d of %d posts failed to open: %w", len(pageErrs), len(links), pageErrs[0])
	}

	// Post-processors são aplicados no handler (dependem dos parâmetros de cada request)
	return Response{
		Results:      indexedTorrents,
		Count:        len(indexedTorrents),
		IndexedCount: len(indexedTorrents),
	}, nil
}

func extractTorrentFilmesHDsLinks(doc *goquery.Document) []string {
	seen := make(map[string]bool)
	var links []string

	// card do tema novo (torrentfilmeshd12.com) e do antigo
	doc.Find("a.film-card-link[href], .item > a[href]").Each(func(_ int, s *goquery.Selection) {
		href, exists := s.Attr("href")
		if !exists || href == "" {
			return
		}
		if seen[href] {
			return
		}
		if strings.Contains(href, "/genero/") || strings.Contains(href, "/page/") ||
			strings.Contains(href, "/category/") || strings.Contains(href, "/tag/") ||
			strings.Contains(href, "/author/") || strings.Contains(href, "xmlrpc") {
			return
		}
		if strings.Count(href, "/") <= 3 {
			return
		}
		seen[href] = true
		links = append(links, href)
	})

	return links
}

// isNumericQuery diz se a busca é só número ("300", "1917").
func isNumericQuery(q string) bool {
	q = strings.TrimSpace(q)
	return q != "" && strings.Trim(q, "0123456789") == ""
}

// tfhdsCardYear é o ano do lançamento no título do card: "(2012)".
var tfhdsCardYear = regexp.MustCompile(`\(\s*(?:19|20)\d{2}\s*\)`)

// numericTitleLinks fica só com os posts que têm o número no título. A busca do
// site também acha o número no texto do post ("300 MB"), e abrir uma página
// inteira de posts alheios de uma vez faz o site responder 429 a todos, inclusive
// ao certo. Card sem título fica.
func numericTitleLinks(doc *goquery.Document, links []string, q string) []string {
	titles := make(map[string]string, len(links))
	doc.Find("a.film-card-link[href], .item > a[href]").Each(func(_ int, s *goquery.Selection) {
		title := strings.TrimSpace(s.Find(".film-card-title").First().Text())
		if title == "" {
			title = strings.TrimSpace(s.AttrOr("aria-label", s.AttrOr("title", "")))
		}
		if href := s.AttrOr("href", ""); titles[href] == "" {
			titles[href] = title
		}
	})
	number := strings.TrimSpace(q)
	var kept []string
	for _, link := range links {
		title := titles[link]
		words := strings.FieldsFunc(tfhdsCardYear.ReplaceAllString(title, " "), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if title == "" || slices.Contains(words, number) {
			kept = append(kept, link)
		}
	}
	return kept
}

// torrentFilmesHDsPageTitle devolve o título do post sem o sufixo de SEO:
// "O Instituto 2ª Temporada (2026)".
func torrentFilmesHDsPageTitle(doc *goquery.Document) string {
	// tema antigo: .titulo (o h1 era o logo)
	if title := strings.TrimSpace(doc.Find(".titulo").First().Text()); title != "" {
		return title
	}
	// tema novo: <h1>Nome (ano) <span class="title-suffix">Torrent Dual Áudio Download</span></h1>
	title := ""
	doc.Find("h1").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		if strings.Contains(s.AttrOr("class", ""), "logo") {
			return true
		}
		h1 := s.Clone()
		h1.Find(".title-suffix").Remove()
		title = strings.Join(strings.Fields(h1.Text()), " ")
		return title == ""
	})
	if title == "" {
		title = strings.TrimSpace(doc.Find("title").First().Text())
	}
	return title
}

// torrentFilmesHDsIMDBSearch tira do título da página a temporada e as tags, para
// achar o IMDb, e diz se é série.
func torrentFilmesHDsIMDBSearch(title string) (search string, series bool) {
	search = title
	search = regexp.MustCompile(`(?i)\s*\d+[ªºa]?\s*temporada\s*`).ReplaceAllString(search, " ")
	search = regexp.MustCompile(`(?i)\s*(torrent|download|dual|áudio|audio|dublado|legendado|brazilian)\s*`).ReplaceAllString(search, " ")
	search = regexp.MustCompile(`\([^)]*\)`).ReplaceAllString(search, " ")
	search = regexp.MustCompile(`\s+`).ReplaceAllString(strings.TrimSpace(search), " ")
	return search, reShowSeason.MatchString(title)
}

func getTorrentsTorrentFilmesHDs(ctx context.Context, i *Indexer, link string) ([]schema.IndexedTorrent, error) {
	doc, err := getDocument(ctx, i, link, torrentFilmesHDs.URL)
	if err != nil {
		return nil, err
	}

	title := torrentFilmesHDsPageTitle(doc)

	// ano entre parênteses primeiro: "Blade Runner 2049 (2017)"
	year := ""
	if m := reTfhdsYearParen.FindStringSubmatch(title); len(m) > 1 {
		year = m[1]
	} else if m := reTfhdsYear.FindStringSubmatch(title); len(m) > 1 {
		year = m[1]
	}

	// IMDB
	imdbLink := ""
	// 1. Links diretos
	doc.Find("a[href*='imdb.com/title']").Each(func(_ int, s *goquery.Selection) {
		href, _ := s.Attr("href")
		if m := reIMDbIDInText.FindString(href); m != "" {
			imdbLink = m
		}
	})
	// 2. Padrão ttXXXXXXX no texto
	if imdbLink == "" {
		if m := reIMDbIDInText.FindString(doc.Text()); m != "" {
			imdbLink = m
		}
	}
	// 3. Fallback: busca por título (limpa temporada/episódio/tags antes)
	if imdbLink == "" && title != "" {
		searchTitle, series := torrentFilmesHDsIMDBSearch(title)
		imdbLink = i.imdbByTitle(ctx, searchTitle, year, series)
	}
	// Normaliza para URL completa
	if imdbLink != "" && !strings.HasPrefix(imdbLink, "http") {
		imdbLink = "https://www.imdb.com/title/" + imdbLink + "/"
	}

	var audio []schema.Audio
	var size []string
	// Busca em mais elementos como torrent-dos-filmes
	doc.Find("p, div, span, li, .conteudo, .entry-content, article").Each(func(_ int, s *goquery.Selection) {
		text := strings.TrimSpace(s.Text())
		audio = append(audio, findAudioFromText(text)...)
		size = append(size, findSizesFromText(text)...)
		if y := findYearFromText(text, title); y != "" && year == "" {
			year = y
		}
	})
	// Também busca no título
	audio = append(audio, findAudioFromText(title)...)
	size = utils.StableUniq(size)

	// Collect magnets from link.php pages (paralelo)
	linkPHPURLs, linkPHPLabels := collectLinkPHP(doc, strings.TrimRight(torrentFilmesHDs.URL, "/"))

	// rótulo do botão de cada magnet ("S01.1080p | MKV | Ep.01/05 | Dual Áudio")
	labels := map[string]string{}
	addLabel := func(mag, label string) {
		if _, ok := labels[mag]; !ok {
			labels[mag] = label
		}
	}

	// resolvidos em paralelo, mas na ordem da página (o tamanho é casado por posição)
	var magnetLinks []string
	if len(linkPHPURLs) > 0 {
		resolved := resolveLinkPHPs(ctx, i, linkPHPURLs)
		for idx, mag := range resolved {
			if mag != "" {
				magnetLinks = append(magnetLinks, mag)
				addLabel(mag, linkPHPLabels[idx])
			}
		}
	}

	// Also check for direct magnets
	doc.Find("a[href^='magnet:']").Each(func(_ int, s *goquery.Selection) {
		if href, exists := s.Attr("href"); exists && href != "" {
			magnetLinks = append(magnetLinks, href)
			addLabel(href, torrentFilmesHDsButtonLabel(s))
		}
	})

	magnetLinks = utils.StableUniq(magnetLinks)
	if len(magnetLinks) == 0 {
		return nil, nil
	}

	date := getPublishedDateFromMeta(doc)
	indexedTorrents := buildEach(torrentFilmesHDs.Label, magnetLinks, func(it int, magnetLink string) (schema.IndexedTorrent, bool) {
		var pageSize string
		if len(size) == len(magnetLinks) {
			pageSize = size[it]
		}
		rel, ok := buildTorrentFilmesHDsRelease(title, magnetLink, labels[magnetLink], audio, pageSize)
		if !ok {
			return schema.IndexedTorrent{}, false
		}

		peer, seed, err := torrentFilmesHDsPeers(ctx, i.redis, i.metrics, rel.infoHash, rel.trackers)
		if err != nil {
			peer, seed = 0, 0
		}

		return schema.IndexedTorrent{
			Title:         rel.title,
			OriginalTitle: processTitle(title, rel.audio),
			Details:       link,
			Year:          year,
			IMDB:          imdbLink,
			Audio:         rel.audio,
			MagnetLink:    rel.magnet,
			Date:          date,
			InfoHash:      rel.infoHash,
			Trackers:      rel.trackers,
			LeechCount:    peer,
			SeedCount:     seed,
			Size:          rel.size,
		}, rel.infoHash != ""
	})

	return indexedTorrents, nil
}

var (
	reTfhdsYearParen = regexp.MustCompile(`\(((?:19|20)\d{2})`)
	reTfhdsYear      = regexp.MustCompile(`\b((?:19|20)\d{2})\b`)
)

// tfhdsRelease é o que a página diz de um magnet, antes do scrape de seeders.
type tfhdsRelease struct {
	magnet   string
	title    string
	infoHash string
	trackers []string
	audio    []schema.Audio
	size     string
}

// buildTorrentFilmesHDsRelease monta um release a partir do magnet e do rótulo do
// seu botão ("S04.1080p | MKV | 7.49 GB | Dual Áudio"). pageAudio e pageSize vêm
// do texto da página e só valem quando o magnet e o rótulo não dizem nada.
// Retorna false quando o magnet não serve.
func buildTorrentFilmesHDsRelease(pageTitle, magnetLink, label string, pageAudio []schema.Audio, pageSize string) (tfhdsRelease, bool) {
	magnetLink = normalizeMagnet(magnetLink)

	magnetParsed, err := magnet.ParseMagnetUri(magnetLink)
	if err != nil {
		logging.Error().Err(err).Str("magnet_link", magnetLink).Msg("Failed to parse magnet URI")
		return tfhdsRelease{}, false
	}

	// Título do magnet sem limpar (mantém pontos como torrent-dos-filmes)
	releaseTitle := magnetParsed.DisplayName
	if releaseTitle == "" {
		// Fallback manual: extrai dn= da URL do magnet
		if m := reMagnetDN.FindStringSubmatch(magnetLink); len(m) > 1 {
			releaseTitle, _ = url.QueryUnescape(m[1])
			releaseTitle = strings.ReplaceAll(releaseTitle, "+", " ")
			releaseTitle = strings.TrimSpace(releaseTitle)
		}
	}
	if releaseTitle == "" {
		releaseTitle = pageTitle
	}

	// o site publica dn colado ("TedLassoS01E01-05720p"), que vira episódio errado
	// no parser; reconstrói pelo rótulo do botão ou descarta
	if isGluedRelease(releaseTitle) {
		rebuilt := releaseFromButtonLabel(pageTitle, label)
		if rebuilt == "" {
			logging.Debug().Str("title", releaseTitle).Str("label", label).Msg("Skipping glued release without usable label")
			return tfhdsRelease{}, false
		}
		releaseTitle = rebuilt
	}

	// o rótulo do botão diz o áudio daquele magnet ("Dual Áudio", "Inglês");
	// o dn só decide quando o rótulo não diz
	magnetAudio := audioFromButtonLabel(label)
	if len(magnetAudio) == 0 {
		magnetAudio = getAudioFromTitle(releaseTitle, pageAudio)
	}

	// Fallback: detecta áudio pelo título se vazio
	if len(magnetAudio) == 0 {
		titleLower := strings.ToLower(releaseTitle)
		// Dual = Português + Inglês
		if strings.Contains(titleLower, "dual") {
			magnetAudio = append(magnetAudio, "Português", "Inglês")
		} else if strings.Contains(titleLower, "brazilian") || strings.Contains(titleLower, "pt-br") ||
			strings.Contains(titleLower, "portugues") || strings.Contains(titleLower, "dublado") {
			magnetAudio = append(magnetAudio, "Português")
		} else if strings.Contains(titleLower, "legendado") || strings.Contains(titleLower, "eng") ||
			strings.Contains(titleLower, "english") {
			magnetAudio = append(magnetAudio, "Inglês")
		}
	}

	// xl= é o tamanho exato; depois o rótulo do botão, que é daquele magnet;
	// os tamanhos soltos da página só quando casam um a um com os magnets
	size := releaseSize(magnetLink, releaseTitle)
	if size == "" {
		size = sizeFromButtonLabel(label)
	}
	if size == "" {
		size = pageSize
	}

	return tfhdsRelease{
		magnet:   magnetLink,
		title:    releaseTitle,
		infoHash: magnetParsed.InfoHash.String(),
		trackers: magnetParsed.Trackers,
		audio:    magnetAudio,
		size:     size,
	}, true
}

var reMagnetDN = regexp.MustCompile(`(?i)[?&]dn=([^&]+)`)

var magnetRegex = regexp.MustCompile(`magnet:\?[^\"'\s<>]+`)

// collectLinkPHP returns the distinct link.php hrefs of a detail page (at most
// tfhdsMaxLinkPHP, in page order) and the label of each one's first anchor.
// A repeated anchor resolves to the same magnet, which would be deduplicated
// later anyway.
func collectLinkPHP(doc *goquery.Document, baseURL string) (urls, labels []string) {
	seen := map[string]bool{}
	doc.Find("a[href*='link.php']").Each(func(_ int, s *goquery.Selection) {
		href, exists := s.Attr("href")
		if !exists || href == "" {
			return
		}
		fullURL := href
		if strings.HasPrefix(href, "/") {
			fullURL = baseURL + href
		}
		if seen[fullURL] || len(urls) >= tfhdsMaxLinkPHP {
			return
		}
		seen[fullURL] = true
		urls = append(urls, fullURL)
		labels = append(labels, s.Text())
	})
	return urls, labels
}

// resolveLinkPHPs resolves the link.php pages, at most tfhdsLinkPHPConcurrency
// at a time, keeping page order (the size is matched by position).
func resolveLinkPHPs(ctx context.Context, i *Indexer, urls []string) []string {
	resolved := make([]string, len(urls))
	sem := make(chan struct{}, tfhdsLinkPHPConcurrency)
	var wg sync.WaitGroup
	for idx, u := range urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			defer utils.RecoverAsError(nil, "link.php")
			resolved[idx] = resolveLinkPHP(ctx, i, u)
		}()
	}
	wg.Wait()
	return resolved
}

func resolveLinkPHP(ctx context.Context, i *Indexer, linkURL string) string {
	doc, err := getDocument(ctx, i, linkURL, torrentFilmesHDs.URL)
	if err != nil {
		logging.Warn().Err(err).Str("url", linkURL).Msg("Failed to resolve link.php")
		return ""
	}

	html, err := doc.Html()
	if err != nil {
		return ""
	}

	matches := magnetRegex.FindAllString(html, -1)
	if len(matches) > 0 {
		return normalizeMagnet(matches[0])
	}

	return ""
}

var (
	reLabelSeason   = regexp.MustCompile(`(?i)\bS(\d{1,2})\b`)
	reLabelQuality  = regexp.MustCompile(`(?i)\b(\d{3,4}p|4k)\b`)
	reLabelEpisodes = regexp.MustCompile(`(?i)\bEp\.?\s*(\d{1,3})(?:\s*[/-]\s*(\d{1,3}))?`)
	reShowSeason    = regexp.MustCompile(`(?i)\s*\d+\s*[ªºa°]?\s*temporada.*$`)
	reShowYear      = regexp.MustCompile(`\s*\(\d{4}\).*$`)
	reNonNameChars  = regexp.MustCompile(`[^\p{L}\p{N}]+`)
)

// torrentFilmesHDsButtonLabel devolve o rótulo de um botão de magnet. O botão
// traz o rótulo num span próprio, entre ícones; botões antigos só têm texto.
func torrentFilmesHDsButtonLabel(s *goquery.Selection) string {
	if label := strings.TrimSpace(s.Find(".download-btn-label").Text()); label != "" {
		return label
	}
	return s.Text()
}

// audioFromButtonLabel lê o áudio do rótulo do botão ("S04.1080p | MKV | 7.49 GB | Dual Áudio").
// Retorna nil quando o rótulo não fala de áudio.
func audioFromButtonLabel(label string) []schema.Audio {
	l := normalizeForMatch(label)
	switch {
	case strings.Contains(l, "dual"):
		return []schema.Audio{schema.AudioPortuguese, schema.AudioEnglish}
	case strings.Contains(l, "dublado") || strings.Contains(l, "nacional") || strings.Contains(l, "portugues"):
		return []schema.Audio{schema.AudioPortuguese}
	case strings.Contains(l, "ingles"):
		return []schema.Audio{schema.AudioEnglish}
	}
	// "Legendado" não diz o idioma original (pode ser coreano, japonês...): fica com o dn
	return nil
}

// releaseFromButtonLabel monta um nome de release a partir do título da página
// ("Ted Lasso 1ª Temporada (2020)") e do rótulo do botão do magnet
// ("S01.1080p | MKV | Ep.01/05 | Dual Áudio" -> "Ted.Lasso.S01E01-E05.1080p.MKV.DUAL").
// Retorna "" quando o rótulo não diz a temporada.
func releaseFromButtonLabel(pageTitle, label string) string {
	season := reLabelSeason.FindStringSubmatch(label)
	if season == nil {
		return ""
	}
	name := reShowYear.ReplaceAllString(reShowSeason.ReplaceAllString(pageTitle, ""), "")
	name = strings.Trim(reNonNameChars.ReplaceAllString(name, "."), ".")
	if name == "" {
		return ""
	}

	num := func(s string) int { n, _ := strconv.Atoi(s); return n }
	marker := fmt.Sprintf("S%02d", num(season[1]))
	if ep := reLabelEpisodes.FindStringSubmatch(label); ep != nil {
		marker += fmt.Sprintf("E%02d", num(ep[1]))
		if ep[2] != "" {
			marker += fmt.Sprintf("-E%02d", num(ep[2]))
		}
	}

	parts := []string{name, marker}
	if q := reLabelQuality.FindString(label); q != "" {
		parts = append(parts, q)
	}
	lower := strings.ToLower(label)
	for _, tag := range []string{"mkv", "mp4"} {
		if strings.Contains(lower, tag) {
			parts = append(parts, strings.ToUpper(tag))
		}
	}
	if strings.Contains(lower, "dual") {
		parts = append(parts, "DUAL")
	}
	return strings.Join(parts, ".")
}
