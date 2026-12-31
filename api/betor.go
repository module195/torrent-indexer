package handler

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/magnet"
	"github.com/module195/torrent-indexer/schema"
	"github.com/module195/torrent-indexer/utils"
)

var betor = IndexerMeta{
	Label:     "betor",
	URL:       utils.GetIndexerURLFromEnv("INDEXER_BETOR_URL", "https://catalogo.betor.top/"),
	SearchURL: "/search/?q=",

	EmptyResults: "main h1:contains('Nada por aqui')",
}

func (i *Indexer) HandlerBetorIndexer(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	metadata := betor

	defer i.observeIndexerRequest(metadata.Label, start)

	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	page := pageParam(r)

	var targetURL string
	base := strings.TrimRight(metadata.URL, "/")

	imdbID, isIMDb := IMDbIDFromQuery(q)

	if isIMDb && i.config.BetorDump {
		if torrents, ok := i.betorFromIndex(ctx, imdbID); ok {
			// they came from the index: no point in sending them back
			i.writeIndexedResults(w, r, metadata.Label, torrents)
			return
		}
	}

	if isIMDb {
		page = "" // an IMDb page has no pagination
		// Página dedicada por IMDb (mais estável e precisa)
		targetURL = base + "/imdb/" + imdbID + "/"
	} else if page != "" && page != "1" {
		targetURL = base + "/filmes-e-series/page/" + page + "/"
	} else {
		targetURL = base + "/filmes-e-series/"
	}

	logging.InfoWithRequest(r).
		Str("target_url", targetURL).
		Msg("Processing betor indexer request")

	resp, err := i.requester.GetDocument(ctx, targetURL)
	if err != nil {
		logging.ErrorWithRequest(r).Err(err).Str("url", targetURL).Msg("Failed to fetch betor page")
		i.writeIndexerError(w, metadata.Label, err)
		return
	}
	defer resp.Close()

	doc, err := goquery.NewDocumentFromReader(resp)
	if err != nil {
		i.writeIndexerError(w, metadata.Label, err)
		return
	}

	phaseMeterFrom(ctx).listingDone()

	var items []*goquery.Selection
	// Prefer data-attribute based items
	doc.Find("div.item[data-torrent-magnet-uri], div.item[data-torrent-name]").Each(func(_ int, s *goquery.Selection) {
		items = append(items, s)
	})

	// Fallback for older/alternative markup
	if len(items) == 0 {
		doc.Find(".items-list .item, .results .item, .item").Each(func(_ int, s *goquery.Selection) {
			if _, ok := s.Attr("data-torrent-magnet-uri"); ok {
				items = append(items, s)
			}
		})
	}

	// Extract expected title from page <title> for relevance filtering
	// Example: "Homem-Aranha: Um Novo Dia - Catálogo BeTor" → "Homem-Aranha: Um Novo Dia"
	pageTitle := strings.TrimSpace(doc.Find("title").First().Text())
	expectedTitle := pageTitle
	if idx := strings.Index(pageTitle, " - "); idx > 0 {
		expectedTitle = strings.TrimSpace(pageTitle[:idx])
	}
	expectedNorm := normalizeWords(expectedTitle)

	// at the same time: an item with no seeders in the catalog asks the
	// trackers, over half a second each when nobody answers
	parsed := buildEach(metadata.Label, items, func(_ int, item *goquery.Selection) (schema.IndexedTorrent, bool) {
		ixt, err := parseBetorItem(ctx, i, item)
		return ixt, err == nil && ixt.InfoHash != ""
	})
	withMagnet := len(parsed)

	var indexedTorrents []schema.IndexedTorrent
	for _, ixt := range parsed {
		// Relevance filter: discard results that don't reasonably match the page title
		// This removes polluted entries (Supergirl, O Diabo Veste Prada 2, etc.)
		// that the catalog incorrectly associates with this IMDb ID.
		if expectedNorm != "" && !isRelevantToTitleBetor(ixt.Title, expectedNorm) && !isRelevantToTitleBetor(ixt.OriginalTitle, expectedNorm) {
			continue
		}

		indexedTorrents = append(indexedTorrents, ixt)
	}

	// the counts before the relevance filter: a page whose items were all
	// filtered out was read fine
	if err := checkListing(ctx, metadata, page, doc, len(items), withMagnet); err != nil {
		i.writeIndexerError(w, metadata.Label, err)
		return
	}

	i.writeIndexerResults(w, r, metadata.Label, indexedTorrents)
}

const (
	// betorIndexMaxResults is the most releases one IMDb ID answers with.
	betorIndexMaxResults = 500
	// betorIndexTimeout leaves time to scrape the site when Meilisearch hangs.
	betorIndexTimeout = 2 * time.Second
)

// betorFromIndex returns what the dump sync stored for an IMDb ID, newest
// first. ok is false when the index can't answer for the catalog (no full
// sync yet, or the search failed): the caller then scrapes the site.
func (i *Indexer) betorFromIndex(ctx context.Context, imdbID string) (torrents []schema.IndexedTorrent, ok bool) {
	if i.search == nil || !readBetorDumpRecord(ctx, i.store).indexed() {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, betorIndexTimeout)
	defer cancel()
	torrents, err := i.search.SearchBetorDump(ctx, imdbID, betorIndexMaxResults)
	if err != nil {
		logging.Warn().Err(err).Str("imdb", imdbID).Msg("Betor search in Meilisearch failed; scraping the site")
		return nil, false
	}
	for k := range torrents {
		// a label the index keeps; the scraped answer doesn't have it
		torrents[k].Indexer = ""
	}
	return torrents, true
}

// BetorDumpStatus is the "dump" of betor in /sources?v=2.
type BetorDumpStatus struct {
	LastSuccessAt string `json:"last_success_at"` // RFC 3339, UTC
	Items         int    `json:"items"`           // entries of the dump
}

// betorDumpStatusTimeout caps the wait for the record in /sources?v=2, which
// guindex reads with a 1.5 s timeout.
const betorDumpStatusTimeout = 200 * time.Millisecond

// BetorDumpStatus returns nil when the dump is off, never synced, or its
// record can't be read in betorDumpStatusTimeout.
func (i *Indexer) BetorDumpStatus(ctx context.Context) *BetorDumpStatus {
	if !i.config.BetorDump {
		return nil
	}
	// go-redis doesn't stop at a context deadline by default, so the wait is
	// cut here
	found := make(chan *betorDumpRecord, 1)
	go func() { found <- readBetorDumpRecord(context.WithoutCancel(ctx), i.store) }()
	select {
	case rec := <-found:
		if rec == nil {
			return nil
		}
		return &BetorDumpStatus{LastSuccessAt: rec.SuccessAt.UTC().Format(time.RFC3339), Items: rec.Items}
	case <-time.After(betorDumpStatusTimeout):
		return nil
	}
}

func parseBetorItem(ctx context.Context, i *Indexer, item *goquery.Selection) (schema.IndexedTorrent, error) {
	var ixt schema.IndexedTorrent

	magnetURI, _ := item.Attr("data-torrent-magnet-uri")
	if magnetURI == "" {
		return ixt, fmt.Errorf("no magnet URI")
	}

	torrentName, _ := item.Attr("data-torrent-name")
	languages, _ := item.Attr("data-torrent-languages")
	sizeStr, _ := item.Attr("data-torrent-size")
	seedsStr, _ := item.Attr("data-torrent-num-seeds")
	peersStr, _ := item.Attr("data-torrent-num-peers")
	imdbID, _ := item.Attr("data-item-imdb-id")
	providerURL, _ := item.Attr("data-provider-url")
	insertedAt, _ := item.Attr("data-torrent-inserted-at")

	// Parse size (bytes)
	var sizeBytes int64
	if sizeStr != "" {
		sizeBytes, _ = strconv.ParseInt(sizeStr, 10, 64)
	}

	seeds, _ := strconv.Atoi(seedsStr)
	peers, _ := strconv.Atoi(peersStr)

	mag, err := magnet.ParseMagnetUri(magnetURI)
	if err != nil {
		return ixt, fmt.Errorf("parse magnet: %w", err)
	}

	infoHash := mag.InfoHash.String()

	// Prefer the clean data-torrent-name from the catalog over the dirty magnet dn=
	// The catalog name is already well-formed; magnet DisplayName usually has site prefixes and junk.
	releaseName := torrentName // as the catalog has it, before the cleaning
	var releaseTitle string
	if torrentName != "" {
		releaseTitle = torrentName
	} else {
		releaseTitle = mag.DisplayName
	}

	// Extract audio BEFORE cleaning title (cleanBetorTitle removes DUAL/DUBLADO/LEGENDADO)
	audio := parseBetorLanguages(languages)
	audio = getAudioFromTitle(torrentName, audio)

	// Light cleaning only (keep quality tags that are useful)
	releaseTitle = cleanBetorTitle(releaseTitle)
	torrentName = cleanBetorTitle(torrentName)

	// Year extraction: try multiple sources
	year := extractBetorYear(torrentName, providerURL, item)

	imdbLink := ""
	itemType, _ := item.Attr("data-item-type")
	// The catalog tags part of the seasons with the film of the same name.
	wrongFilm := itemType == "movie" && reSeasonName.MatchString(releaseName)
	if imdbID != "" && !wrongFilm {
		imdbLink = "https://www.imdb.com/title/" + imdbID + "/"
	}

	// Prefer data attributes; fallback to scrape if empty
	seedCount := seeds
	peerCount := peers
	if seedCount == 0 && peerCount == 0 {
		peerCount, seedCount, _ = i.scrapePeers(ctx, infoHash, mag.Trackers)
	}

	processedTitle := appendAudioISO639_2Code(torrentName, audio)

	ixt = schema.IndexedTorrent{
		Title:         releaseTitle,
		OriginalTitle: processedTitle,
		Details:       providerURL,
		Year:          year,
		IMDB:          imdbLink,
		Audio:         audio,
		MagnetLink:    magnetURI,
		Date:          parseBetorDate(insertedAt),
		InfoHash:      infoHash,
		Trackers:      mag.Trackers,
		LeechCount:    peerCount,
		SeedCount:     seedCount,
		Size:          formatBetorSize(sizeBytes),
	}

	return ixt, nil
}

// parseBetorDate reads an inserted_at of the catalog; the zero time when it is
// in no known format.
func parseBetorDate(s string) time.Time {
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// betorLanguageNames maps the catalog's language codes to the audio names of
// the API. One torrent in 16 of the catalog has a language besides the first
// three (31/12): it used to be dropped, and a Japanese release came out with no
// audio, or with only the dubbing.
var betorLanguageNames = map[string]schema.Audio{
	"pt": schema.AudioPortuguese, "pt-br": schema.AudioPortuguese, "ptbr": schema.AudioPortuguese, "pt-pt": schema.AudioPortuguese,
	"en": schema.AudioEnglish, "eng": schema.AudioEnglish, "english": schema.AudioEnglish,
	"es": schema.AudioSpanish, "spa": schema.AudioSpanish, "spanish": schema.AudioSpanish,
	"ar": schema.AudioArabic, "bn": schema.AudioBengali, "cn": schema.AudioCantonese, "da": schema.AudioDanish,
	"de": schema.AudioGerman, "el": schema.AudioGreek, "fa": schema.AudioFarsi, "fi": schema.AudioFinnish,
	"fil": schema.AudioFilipino, "fr": schema.AudioFrench, "gu": schema.AudioGujarati, "he": schema.AudioHebrew,
	"hi": schema.AudioHindi, "hu": schema.AudioHungarian, "id": schema.AudioIndonesian, "is": schema.AudioIcelandic,
	"it": schema.AudioItalian, "ja": schema.AudioJapanese, "ko": schema.AudioKorean, "mr": schema.AudioMarathi,
	"ms": schema.AudioMalay, "nl": schema.AudioDutch, "no": schema.AudioNorwegian, "pl": schema.AudioPolish,
	"ru": schema.AudioRussian, "sr": schema.AudioSerbian, "sv": schema.AudioSwedish, "ta": schema.AudioTamil,
	"te": schema.AudioTelugu, "th": schema.AudioThai, "tl": schema.AudioFilipino, "tr": schema.AudioTurkish,
	"uk": schema.AudioUkrainian, "vi": schema.AudioVietnamese, "yue": schema.AudioCantonese, "zh": schema.AudioMandarin,
}

func parseBetorLanguages(languages string) []schema.Audio {
	if languages == "" {
		return nil
	}
	parts := strings.Split(languages, ",")
	unknown := map[string]bool{}
	var result []schema.Audio
	seen := map[schema.Audio]bool{}

	for _, lang := range parts {
		lang = strings.TrimSpace(strings.ToLower(lang))
		if lang == "" {
			continue
		}
		name, ok := betorLanguageNames[lang]
		if !ok {
			unknown[lang] = true
			continue
		}
		if !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}
	if len(unknown) > 0 {
		logging.Debug().Interface("languages", slices.Sorted(maps.Keys(unknown))).Msg("Betor languages without an audio name")
	}
	return result
}

func formatBetorSize(bytes int64) string {
	if bytes <= 0 {
		return ""
	}
	const gb = 1024 * 1024 * 1024
	const mb = 1024 * 1024
	if bytes >= gb {
		return fmt.Sprintf("%.2f GB", float64(bytes)/float64(gb))
	}
	return fmt.Sprintf("%.0f MB", float64(bytes)/float64(mb))
}

// extractBetorYear looks for a 4-digit year in multiple sources:
// 1. torrent name, 2. provider URL, 3. file names.
func extractBetorYear(torrentName, providerURL string, item *goquery.Selection) string {
	yearRe := reYearWord

	// 1. torrent name
	if y := yearRe.FindString(torrentName); y != "" {
		return y
	}

	// 2. provider URL (often contains year like "...-2026-dual...")
	if y := yearRe.FindString(providerURL); y != "" {
		return y
	}

	// 3. file names from data-torrent-files
	if files, ok := item.Attr("data-torrent-files"); ok && files != "" {
		for _, f := range strings.Split(files, ";") {
			if y := yearRe.FindString(f); y != "" {
				return y
			}
		}
	}

	// not data-torrent-inserted-at: the year the catalog got the torrent is not
	// the year of the title, and a wrong year is worse than none
	return ""
}

// Removes site prefixes, residual .EPISODIO-XX patterns, quality tags, and normalizes separators.
func cleanBetorTitle(raw string) string {
	if raw == "" {
		return ""
	}
	s := raw

	s = regexp.MustCompile(`(?i)\.(mkv|mp4|avi|torrent)$`).ReplaceAllString(s, "")

	s = strings.ReplaceAll(s, ".", " ")
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.ReplaceAll(s, "+", " ")

	// Remove residual .EPISODIO-XX or EPISODIO XX patterns at start (Betor specific)
	s = regexp.MustCompile(`(?i)^[\s.-]*EPISODIO[\s.-]*\d+[\s.-]*`).ReplaceAllString(s, "")

	// Remove known site prefixes (case-insensitive)
	sitePrefixes := []string{
		"BAIXARAPIDO COM", "SITEDETORRENTS COM", "HIDRATORRENTS ORG",
		"VAMOSTORRENT COM", "TORRENTFILMESHDS", "BLUDV",
		"VEMTORRENT COM", "COMOEUBAIXO COM", "VACATORRENT COM",
		"HIDRATORRENT COM", "STARCKFILMES", "TDF",
		"COMANDO TORRENTS", "COMANDO1", "REDE TORRENT",
		"VACA TORRENT", "VIA FILMES", "BAIXANDO TORRENTS",
		"SEM TORRENT", "REDESTORRENTS",
	}
	for _, prefix := range sitePrefixes {
		s = regexp.MustCompile(`(?i)^`+regexp.QuoteMeta(prefix)+`\s*[-.]?\s*`).ReplaceAllString(s, "")
	}

	// Generic pattern: remove any "*TORRENT COM" or "*TORRENTS COM" at start
	s = regexp.MustCompile(`(?i)^[A-Z]+TORRENTS?\s+COM\s*[-.]?\s*`).ReplaceAllString(s, "")

	s = regexp.MustCompile(`(?i)^\[UNSAFE\]\s*`).ReplaceAllString(s, "")

	// Remove file type at start
	s = regexp.MustCompile(`(?i)^(MP4|MKV|AVI)\s+`).ReplaceAllString(s, "")

	// Remove audio/encoding type at start
	s = regexp.MustCompile(`(?i)^(LEGENDADO|DUBLADO|DUAL-AUDIO|DUAL)\s+`).ReplaceAllString(s, "")

	// Remove quality tags at start (loop to handle nested cases)
	qualityPrefix := `(?i)^[-.\s]*(WEB[\s-]?DL|WEB[\s-]?RIP|1080P|720P|4K|MKV|MP4|X264|X265|5[\s.]?1|DUBLADO|DUAL[\s-]?AUDIO|LEGENDADO)\s*[-.\s]*`
	for i := 0; i < 5; i++ {
		prev := s
		s = regexp.MustCompile(qualityPrefix).ReplaceAllString(s, "")
		if s == prev {
			break
		}
	}

	// Preserve known hyphenated tags
	knownHyphen := []string{"WEB-DL", "WEB-RIP", "BD-RIP", "DUAL-AUDIO", "CAM-RIP"}
	placeholders := map[string]string{}
	for i, tag := range knownHyphen {
		ph := fmt.Sprintf("⟦%d⟧", i)
		if strings.Contains(strings.ToUpper(s), tag) {
			s = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(tag)).ReplaceAllString(s, ph)
			placeholders[ph] = tag
		}
	}

	// Normalize spaces and hyphens
	s = strings.ReplaceAll(s, "-", " ")
	s = reWhitespace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)

	// Restore preserved tags
	for ph, tag := range placeholders {
		s = strings.ReplaceAll(s, ph, tag)
	}

	return strings.TrimSpace(s)
}

// isRelevantToTitleBetor returns true if the torrent title shares significant keywords with the expected title.
// Requires at least 2 matching significant words (length >= 3), or 1 if the expected title is short.
func isRelevantToTitleBetor(torrentTitle, expectedNorm string) bool {
	if expectedNorm == "" || torrentTitle == "" {
		return true // don't filter when we have nothing to compare
	}
	torrentNorm := normalizeWords(torrentTitle)
	expectedWords := significantWordsBetor(expectedNorm)
	if len(expectedWords) == 0 {
		return true
	}
	torrentWords := map[string]bool{}
	for _, w := range strings.Fields(torrentNorm) {
		if len(w) >= 3 {
			torrentWords[w] = true
		}
	}
	matches := 0
	for _, w := range expectedWords {
		if torrentWords[w] {
			matches++
		}
	}
	threshold := 2
	if len(expectedWords) < 2 {
		threshold = 1
	}
	return matches >= threshold
}

func significantWordsBetor(s string) []string {
	var out []string
	stop := map[string]bool{"the": true, "a": true, "an": true, "of": true, "and": true, "um": true, "uma": true, "de": true, "do": true, "da": true, "dos": true, "das": true, "o": true, "os": true, "as": true}
	for _, w := range strings.Fields(s) {
		if len(w) >= 3 && !stop[w] {
			out = append(out, w)
		}
	}
	return out
}
