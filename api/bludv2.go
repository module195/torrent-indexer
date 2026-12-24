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

// bludv2 is bludv2.com, a BluDV site on its own WordPress theme
// ("bludv-2026"). It publishes the same titles as bludv.ru, often with other
// releases and magnets (06/12/2026 comparison), so it is not a mirror.
//
// Not in ActiveIndexers since 24/12/2026: the site moved to bludv4.com and its
// download buttons now open an ad page (/gate/go/<id>) instead of a magnet.
// The parser is kept, with its tests, for when the magnets are back on the
// page: add the entry back and update the URL.
var bludv2 = IndexerMeta{
	Label:       "bludv2",
	URL:         utils.GetIndexerURLFromEnv("INDEXER_BLUDV2_URL", "https://bludv2.com"),
	SearchURL:   "?s=",
	PagePattern: "page/%s/",
}

func (i *Indexer) HandlerBludv2Indexer(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	defer i.observeIndexerRequest(bludv2.Label, start)

	ctx := r.Context()
	q := r.URL.Query().Get("q")
	page := pageParam(r)
	if page == "" {
		page = "1"
	}

	// Like bludv.ru, the WordPress search reads the post body, which links
	// the IMDb page: "?s=tt22084616" finds that title's posts.
	imdbID := ""
	if id, isIMDb := IMDbIDFromQuery(q); isIMDb {
		imdbID, q = id, id
	}

	targetURL := bludv2ListingURL(q, page)
	logging.Info().
		Str("url", r.URL.String()).
		Str("target_url", targetURL).
		Str("method", r.Method).
		Msg("Processing indexer request")

	doc, err := getListingDocument(ctx, i, targetURL, bludv2.URL)
	if err != nil {
		logging.Error().Err(err).Str("url", targetURL).Msg("Failed to get document")
		i.writeIndexerError(w, bludv2.Label, err)
		return
	}

	links := extractBludv2Links(doc)

	if len(links) == 0 && q != "" && imdbID == "" && page == "1" {
		for _, altQ := range buildSmartFallbackQueries(q) {
			altURL := bludv2ListingURL(altQ, "1")
			logging.Info().
				Str("original_q", q).
				Str("fallback_q", altQ).
				Str("url", altURL).
				Msg("Trying fallback search")

			altDoc, err := getListingDocument(ctx, i, altURL, bludv2.URL)
			if err != nil {
				logging.Warn().Err(err).Str("url", altURL).Msg("Fallback search failed")
				continue
			}
			if links = extractBludv2Links(altDoc); len(links) > 0 {
				break
			}
		}
	}

	if len(links) == 0 {
		logging.Info().Str("url", targetURL).Msg("No links found")
	}

	indexedTorrents := utils.ParallelFlatMap(links, func(link string) ([]schema.IndexedTorrent, error) {
		return getTorrentsBludv2(ctx, i, link)
	})
	if err := checkListing(ctx, bludv2, page, doc, len(links), len(indexedTorrents)); err != nil {
		i.writeIndexerError(w, bludv2.Label, err)
		return
	}
	if imdbID != "" {
		for k := range indexedTorrents {
			if indexedTorrents[k].IMDB == "" {
				indexedTorrents[k].IMDB = "https://www.imdb.com/title/" + imdbID + "/"
			}
		}
	}

	i.writeIndexerResults(w, r, bludv2.Label, indexedTorrents)
}

// bludv2ListingURL is the search page for q (the home without q). Search
// pages go as "/page/N/?s=q", the form the site's own pagination links use.
func bludv2ListingURL(q, page string) string {
	base := bludv2.URL
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	if page != "1" {
		base += fmt.Sprintf(bludv2.PagePattern, page)
	}
	if q == "" {
		return base
	}
	return base + bludv2.SearchURL + url.QueryEscape(q)
}

// extractBludv2Links returns the post links of a listing (search or home):
// the title of each card. The "Top Séries" and "Veja também" boxes link posts
// too, but not as card titles.
func extractBludv2Links(doc *goquery.Document) []string {
	seen := make(map[string]bool)
	var links []string
	doc.Find("article h2.post-titulo a[href]").Each(func(_ int, s *goquery.Selection) {
		href := strings.TrimSpace(s.AttrOr("href", ""))
		if href == "" || seen[href] {
			return
		}
		seen[href] = true
		links = append(links, href)
	})
	return links
}

func getTorrentsBludv2(ctx context.Context, i *Indexer, link string) ([]schema.IndexedTorrent, error) {
	// Season posts get new episodes in place, as on bludv.ru.
	doc, err := getDocumentWithTTL(ctx, i, link, bludv2.URL, bludvRuPageTTL(link))
	if err != nil {
		return nil, err
	}

	page, releases := parseBludv2Page(doc)
	if len(releases) == 0 {
		return nil, nil
	}

	return buildEach(bludv2.Label, releases, func(_ int, rel bludvRuRelease) (schema.IndexedTorrent, bool) {
		peer, seed, err := goscrape.GetLeechsAndSeeds(ctx, i.redis, i.metrics, rel.InfoHash, rel.Trackers)
		if err != nil {
			peer, seed = 0, 0
		}
		return schema.IndexedTorrent{
			Title:         rel.Title,
			OriginalTitle: page.Title,
			Details:       link,
			Year:          page.Year,
			IMDB:          page.IMDB,
			Audio:         rel.Audio,
			MagnetLink:    rel.MagnetLink,
			Date:          page.Date,
			InfoHash:      rel.InfoHash,
			Trackers:      rel.Trackers,
			LeechCount:    peer,
			SeedCount:     seed,
			Size:          rel.Size,
		}, true
	}), nil
}

// parseBludv2Page reads a post. Every download is a row of the
// ".bp-download" block: a quality label (".bp-dl-q": "WEB-DL 2160p x265 DV
// HDR10+", "EPISÓDIO 03"), its size (".bp-dl-d", empty on most episode rows)
// and one or more magnet buttons, under a group header (".bp-dl-cab":
// "VERSÃO MP4 DUBLADO", "VERSÃO MKV DUAL ÁUDIO – SEM COMPACTAÇÃO"). The row and
// header say the audio and size of each magnet; the post's "Áudio:" field
// covers them all, so it is only the fallback.
func parseBludv2Page(doc *goquery.Document) (bludvRuPage, []bludvRuRelease) {
	article := doc.Find("article").First()
	title := strings.Join(strings.Fields(article.Find("h1").First().Text()), " ")
	if title == "" {
		title = strings.Join(strings.Fields(doc.Find("h1").First().Text()), " ")
	}
	page := bludvRuPage{Title: title, Date: getPublishedDateFromMeta(doc)}

	page.Year = strings.TrimSpace(doc.Find(".bp-ano .bp-v").First().Text())
	if !reYearWord.MatchString(page.Year) {
		page.Year = reYearWord.FindString(title)
	}

	doc.Find(".bp-imdb a[href*='imdb.com'], a[href*='imdb.com/']").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		if m := imdbLinkRE.FindStringSubmatch(s.AttrOr("href", "")); len(m) > 2 {
			// the site links the Portuguese page (imdb.com/pt/title/...)
			page.IMDB = "https://www.imdb.com/title/" + m[2] + "/"
			return false
		}
		return true
	})

	audio := findAudioFromText("Áudio: " + strings.TrimSpace(doc.Find(".bp-idioma .bp-v").First().Text()))

	seen := map[string]bool{}
	var releases []bludvRuRelease
	doc.Find("a[href^='magnet:']").Each(func(_ int, a *goquery.Selection) {
		magnetLink := strings.NewReplacer("\n", "", "\r", "").Replace(strings.TrimSpace(a.AttrOr("href", "")))
		if magnetLink == "" || seen[magnetLink] {
			return
		}
		seen[magnetLink] = true
		parsed, err := magnet.ParseMagnetUri(magnetLink)
		if err != nil {
			logging.Error().Err(err).Str("magnet_link", magnetLink).Msg("Failed to parse magnet URI")
			return
		}

		row := a.Closest(".bp-dl-linha")
		quality := strings.Join(strings.Fields(row.Find(".bp-dl-q").Text()), " ")
		section := strings.Join(strings.Fields(a.Closest(".bp-dl-grupo").Find(".bp-dl-cab").First().Text()), " ")
		// the button text is the resolution on episode rows ("1080p"), a
		// plain "DOWNLOAD" otherwise
		label := strings.Join(strings.Fields(quality+" "+a.Text()), " ")

		releaseTitle := strings.TrimSpace(parsed.DisplayName)
		if releaseTitle == "" {
			releaseTitle = strings.TrimSpace(title + " " + quality)
		}
		audioTitle := releaseTitle
		if hint := labelAudio(section + " " + label); hint != "" && !hasAudioMarker(releaseTitle) {
			audioTitle += " " + hint
		}

		size := releaseSize(magnetLink, releaseTitle)
		if size == "" && row.Find("a[href^='magnet:']").Length() == 1 {
			// a row with several buttons would share one size between them
			size = sizeFromButtonLabel(row.Find(".bp-dl-d").Text())
		}

		releases = append(releases, bludvRuRelease{
			Title:      withLabelTags(releaseTitle, label),
			MagnetLink: magnetLink,
			InfoHash:   parsed.InfoHash.String(),
			Trackers:   parsed.Trackers,
			Audio:      getAudioFromTitle(audioTitle, audio),
			Size:       size,
		})
	})
	return page, releases
}
