package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/magnet"
	"github.com/module195/torrent-indexer/schema"
	goscrape "github.com/module195/torrent-indexer/scrape"
	"github.com/module195/torrent-indexer/utils"
)

var torrent_dos_filmes = IndexerMeta{
	Label:       "torrent_dos_filmes",
	URL:         utils.GetIndexerURLFromEnv("INDEXER_TORRENT_DOS_FILMES_URL", "https://torrentdosfilmes-v2.xyz/"),
	SearchURL:   "?s=",
	PagePattern: "category/dublado/page/%s",

	EmptyResults: ".titleGeral",
}

func (i *Indexer) HandlerTorrentDosFilmesIndexer(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	metadata := torrent_dos_filmes

	defer i.observeIndexerRequest(metadata.Label, start)

	ctx := r.Context()
	// supported query params: q, season, episode, page, filter_results
	q := r.URL.Query().Get("q")
	page := pageParam(r)
	// the site finds a post by its IMDb ID, like bludv_ru (same backend)
	imdbID, isIMDb := IMDbIDFromQuery(q)
	if isIMDb {
		q = imdbID
	}

	q = url.QueryEscape(q)
	url := metadata.URL
	if q != "" {
		url = fmt.Sprintf("%s%s%s", url, metadata.SearchURL, q)
	} else if page != "" {
		url = fmt.Sprintf(fmt.Sprintf("%s%s", url, metadata.PagePattern), page)
	}

	logging.InfoWithRequest(r).Str("target_url", url).Msg("Processing indexer request")
	resp, err := i.requester.GetDocument(ctx, url)
	if err != nil {
		i.writeIndexerError(w, metadata.Label, err)
		return
	}
	defer resp.Close()

	doc, err := goquery.NewDocumentFromReader(resp)
	if err != nil {
		i.writeIndexerError(w, metadata.Label, err)
		return
	}

	var links []string
	doc.Find(".post").Each(func(i int, s *goquery.Selection) {
		if link, _ := s.Find("div.title > a").Attr("href"); link != "" {
			links = append(links, link)
		}
	})

	// if no links were indexed, expire the document in cache
	if len(links) == 0 {
		_ = i.requester.ExpireDocument(ctx, url)
	}

	indexedTorrents := utils.ParallelFlatMap(links, func(link string) ([]schema.IndexedTorrent, error) {
		return getTorrentsTorrentDosFilmes(ctx, i, link, url)
	})
	fillSearchedIMDB(indexedTorrents, imdbID)
	if err := checkListing(ctx, metadata, page, doc, len(links), len(indexedTorrents)); err != nil {
		i.writeIndexerError(w, metadata.Label, err)
		return
	}

	i.writeIndexerResults(w, r, indexedTorrents)
}

func getTorrentsTorrentDosFilmes(ctx context.Context, i *Indexer, link, referer string) ([]schema.IndexedTorrent, error) {
	var indexedTorrents []schema.IndexedTorrent
	doc, err := getDocument(ctx, i, link, referer)
	if err != nil {
		return nil, err
	}

	article := doc.Find("article")
	title := strings.ReplaceAll(article.Find(".title > h1").Text(), " - Download", "")
	textContent := article.Find("div.content")
	date := getPublishedDateFromMeta(doc)
	magnets := textContent.Find("a[href^=\"magnet\"]")
	var magnetLinks []string
	magnets.Each(func(i int, s *goquery.Selection) {
		magnetLink, _ := s.Attr("href")
		magnetLinks = append(magnetLinks, magnetLink)
	})

	var audio []schema.Audio
	var year string
	var size []string
	article.Find("div.content p").Each(func(i int, s *goquery.Selection) {
		// pattern:
		// Título Traduzido: Fundação
		// Título Original: Foundation
		// IMDb: 7,5
		// Ano de Lançamento: 2023
		// Gênero: Ação | Aventura | Ficção
		// Formato: MKV
		// Qualidade: WEB-DL
		// Áudio: Português | Inglês
		// Idioma: Português | Inglês
		// Legenda: Português
		// Tamanho: –
		// Qualidade de Áudio: 10
		// Qualidade de Vídeo: 10
		// Duração: 59 Min.
		// Servidor: Torrent
		text := s.Text()

		audio = append(audio, findAudioFromText(text)...)
		y := findYearFromText(text, title)
		if y != "" {
			year = y
		}
		size = append(size, findSizesFromText(text)...)
	})

	// find any link from imdb
	imdbLink := ""
	article.Find("div.content a").Each(func(i int, s *goquery.Selection) {
		link, _ := s.Attr("href")
		_imdbLink, err := getIMDBLink(link)
		if err == nil {
			imdbLink = _imdbLink
		}
	})

	size = utils.StableUniq(size)

	indexedTorrents = buildEach(torrent_dos_filmes.Label, magnetLinks, func(it int, magnetLink string) (schema.IndexedTorrent, bool) {
		// Limpa espaço comum em magnets malformados
		magnetLink = strings.TrimSpace(magnetLink)
		magnetLink = strings.ReplaceAll(magnetLink, "magnet:? ", "magnet:?")
		magnetLink = strings.ReplaceAll(magnetLink, "magnet:?%20", "magnet:?")

		magnet, err := magnet.ParseMagnetUri(magnetLink)
		if err != nil {
			logging.Error().Err(err).Str("magnet_link", magnetLink).Msg("Failed to parse magnet URI")
			return schema.IndexedTorrent{}, false
		}
		releaseTitle := magnet.DisplayName
		infoHash := magnet.InfoHash.String()
		trackers := magnet.Trackers
		magnetAudio := getAudioFromTitle(releaseTitle, audio)

		peer, seed, err := goscrape.GetLeechsAndSeeds(ctx, i.redis, i.metrics, infoHash, trackers)
		if err != nil {
			logging.Debug().Err(err).Str("info_hash", infoHash).Msg("Failed to get leechers and seeders")
		}

		title := processTitle(title, magnetAudio)

		// if the number of sizes is equal to the number of magnets, then assign the size to each indexed torrent in order
		var mySize string
		if len(size) == len(magnetLinks) {
			mySize = size[it]
		}
		if mySize == "" {
			go func() {
				_, _ = i.magnetMetadataAPI.FetchMetadata(ctx, magnetLink)
			}()
		}

		ixt := schema.IndexedTorrent{
			Title:         releaseTitle,
			OriginalTitle: title,
			Details:       link,
			Year:          year,
			IMDB:          imdbLink,
			Audio:         magnetAudio,
			MagnetLink:    magnetLink,
			Date:          date,
			InfoHash:      infoHash,
			Trackers:      trackers,
			LeechCount:    peer,
			SeedCount:     seed,
			Size:          mySize,
		}
		return ixt, ixt.InfoHash != ""
	})

	return indexedTorrents, nil
}
