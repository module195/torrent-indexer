package handler

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hbollon/go-edlib"
	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/magnet"
	"github.com/module195/torrent-indexer/schema"
	"github.com/module195/torrent-indexer/utils"
)

// CleanupTitleWebsites removes unwanted characters from the title
func CleanupTitleWebsites(_ *Indexer, _ *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	for i := range torrents {
		torrents[i].Title = utils.TruncateRunes(splitGluedRelease(utils.RemoveKnownWebsites(html.UnescapeString(torrents[i].Title))), utils.MaxTitleRunes)
		torrents[i].OriginalTitle = utils.TruncateRunes(html.UnescapeString(torrents[i].OriginalTitle), utils.MaxTitleRunes)
	}
	return torrents
}

var (
	// "TedLassoS01E01": the episode marker glued to the name
	reGluedMarkerBefore = regexp.MustCompile(`([A-Za-z])(S\d{2}E\d{2})`)
	// "S01E01-05720p", "S01E111080p", "S04E07WEB-DL": the range end, the
	// resolution or the next tag glued after the two-digit episode
	reGluedMarkerAfter = regexp.MustCompile(`(S\d{2}E\d{2})(?:-E?(\d{2}))?(\d{3,4}p|[A-Za-z])`)
	// "TedLasso": a lowercase letter followed by an uppercase one
	reCamelCase   = regexp.MustCompile(`([a-z])([A-Z])`)
	reGluedMarker = regexp.MustCompile(`S\d{2}E\d{2}`)
)

// splitGluedRelease puts separators back in release names published without
// them, such as "COMANDO.TO-TedLassoS01E01-05720p". Glued, "E01-05720p" reads
// as episodes 1 to 57 and "E111080p" as episode 111.
func splitGluedRelease(title string) string {
	title = strings.TrimLeft(title, "-._ ")
	loc := reGluedMarker.FindStringIndex(title)
	if loc == nil {
		return title
	}
	if name := title[:loc[0]]; !strings.ContainsAny(name, " ._-") {
		title = reCamelCase.ReplaceAllString(name, "$1.$2") + title[loc[0]:]
	}
	title = reGluedMarkerBefore.ReplaceAllString(title, "$1.$2")
	return reGluedMarkerAfter.ReplaceAllStringFunc(title, func(m string) string {
		sm := reGluedMarkerAfter.FindStringSubmatch(m)
		out := sm[1]
		if sm[2] != "" {
			out += "-E" + sm[2]
		}
		return out + "." + sm[3]
	})
}

// PropagateIMDB fills the empty IMDb link of a result with the link of other
// results of the same work (same title core and year).
func PropagateIMDB(_ *Indexer, _ *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	ptrs := make([]*schema.IndexedTorrent, len(torrents))
	for i := range torrents {
		ptrs[i] = &torrents[i]
	}
	propagateIMDB(ptrs)
	return torrents
}

// imdbNoiseWords are release words that do not belong to the work's title.
var imdbNoiseWords = map[string]bool{
	"torrent": true, "download": true, "dublado": true, "dual": true, "audio": true,
	"legendado": true, "nacional": true, "4k": true, "uhd": true, "hd": true, "fullhd": true,
	"remux": true, "bluray": true, "brrip": true, "bdrip": true, "web": true, "dl": true,
	"webrip": true, "webdl": true, "3d": true, "hsbs": true, "imax": true, "open": true,
	"matte": true, "hdr": true, "hdr10": true, "dv": true, "x264": true, "x265": true,
	"hevc": true, "h264": true, "h265": true, "mkv": true, "mp4": true, "720p": true,
	"1080p": true, "2160p": true, "480p": true, "5": true, "1": true, "7": true,
	"filme": true, "versao": true, "estendida": true, "extended": true,
}

var reYearToken = regexp.MustCompile(`^(19|20)\d{2}$`)

// titleCore reduces a title to the words that name the work, so that releases
// of the same work from different sites produce the same key.
func titleCore(t schema.IndexedTorrent) string {
	title := t.OriginalTitle
	if strings.TrimSpace(title) == "" {
		title = t.Title
	}
	title = strings.SplitN(stripAudioSuffix(title), "\n", 2)[0]
	words := strings.Fields(reNonAlphanumeric.ReplaceAllString(normalizeForMatch(title), " "))
	core := words[:0]
	for _, w := range words {
		if imdbNoiseWords[w] || reYearToken.MatchString(w) {
			continue
		}
		core = append(core, w)
	}
	return strings.Join(core, " ")
}

// propagateIMDB copies the IMDb link across results of the same work. A key
// with more than one distinct link is ambiguous and is left alone.
func propagateIMDB(torrents []*schema.IndexedTorrent) {
	key := func(t *schema.IndexedTorrent) string {
		core := titleCore(*t)
		if core == "" || t.Year == "" {
			return ""
		}
		return core + "|" + t.Year
	}
	links := map[string]string{}
	ambiguous := map[string]bool{}
	for _, t := range torrents {
		k := key(t)
		if k == "" || t.IMDB == "" {
			continue
		}
		if prev, ok := links[k]; ok && prev != t.IMDB {
			ambiguous[k] = true
		}
		links[k] = t.IMDB
	}
	for _, t := range torrents {
		if t.IMDB != "" {
			continue
		}
		k := key(t)
		if link, ok := links[k]; ok && !ambiguous[k] {
			t.IMDB = link
		}
	}
}

func AppendAudioTags(_ *Indexer, _ *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	for i, it := range torrents {
		if it.Title == "" {
			continue
		}
		// reprocess audio tags in case any middleware has changed the title
		torrents[i].Audio = getAudioFromTitle(it.Title, it.Audio)

		// for each video file, get audio ISO639-2 code and append to title
		for _, file := range it.Files {
			if !utils.IsVideoFile(file.Path) {
				continue
			}
			torrents[i].Audio = getAudioFromTitle(file.Path, torrents[i].Audio)
		}

		torrents[i].Title = appendAudioISO639_2Code(torrents[i].Title, torrents[i].Audio)
	}

	return torrents
}

type skipSearchIndexingKey struct{}

// withoutSearchIndexing marks r so SendToSearchIndexer leaves the torrents
// alone: a replay of a cached result was already sent when it was scraped.
func withoutSearchIndexing(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), skipSearchIndexingKey{}, true))
}

func searchIndexingSkipped(r *http.Request) bool {
	if r == nil {
		return false
	}
	skip, _ := r.Context().Value(skipSearchIndexingKey{}).(bool)
	return skip
}

// SendToSearchIndexer sends the indexed torrents to the search indexer
func SendToSearchIndexer(i *Indexer, r *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	// nothing to do when Meilisearch is not configured or there is nothing to index
	if i.search == nil || i.search.BaseURL == "" || len(torrents) == 0 || searchIndexingSkipped(r) {
		return torrents
	}
	// Upsert without empty fields, as the betor dump does: replacing the whole
	// document would wipe the IMDb link the dump stored for the same hash, and
	// the IMDb search of /search would stop finding the release. The similarity
	// is left out too, it belongs to this request's query.
	docs := make([]map[string]any, 0, len(torrents))
	for _, it := range torrents {
		if it.InfoHash == "" {
			continue // Meilisearch fails the whole batch over one document without id
		}
		doc := compactTorrentDocument(it)
		if it.SeedCount == 0 && it.LeechCount == 0 {
			// the tracker scrape failed or was skipped: keep the counts the
			// dump or an earlier scrape stored, /search sorts by them
			delete(doc, "seed_count")
			delete(doc, "leech_count")
		}
		docs = append(docs, doc)
	}
	if len(docs) == 0 {
		return torrents
	}
	go func() {
		if err := i.search.UpsertDocuments(docs); err != nil {
			logging.Warn().Err(err).Int("documents", len(docs)).Msg("Failed to send torrents to Meilisearch")
		}
	}()
	return torrents
}

// PreferReleaseSize replaces the size taken from the page with the one the
// magnet states for itself (xl= or a size in the release name), when there is
// one: a page lists the sizes of all its releases, and pairing them with the
// magnets by position goes wrong whenever the counts differ.
func PreferReleaseSize(_ *Indexer, _ *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	for i, it := range torrents {
		if s := releaseSize(it.MagnetLink, stripAudioSuffix(it.Title)); s != "" {
			torrents[i].Size = s
		}
	}
	return torrents
}

// FullfilMissingMetadata fills in the size and the file list the site didn't
// give, from the magnet metadata already stored. What isn't stored yet is
// fetched in the background for the next searches: asking the BitTorrent
// network here would hold the response for seconds.
func FullfilMissingMetadata(i *Indexer, r *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	if r == nil || !i.magnetMetadataAPI.IsEnabled() {
		return torrents
	}

	seriesRequest := positiveIntParam(r, "season") > 0 || positiveIntParam(r, "episode") > 0
	hashes := make([]string, 0, len(torrents))
	missing := map[string]int{} // hash -> position in torrents
	for idx, it := range torrents {
		if it.Size != "" && it.Title != "" && it.OriginalTitle != "" && !needsFileList(it, seriesRequest) {
			continue
		}
		m, err := magnet.ParseMagnetUri(it.MagnetLink)
		if err != nil {
			continue
		}
		hash := m.InfoHash.String()
		if _, dup := missing[hash]; !dup {
			hashes = append(hashes, hash)
			missing[hash] = idx
		}
	}
	found := i.magnetMetadataAPI.Lookup(r.Context(), hashes)
	for _, hash := range hashes {
		idx := missing[hash]
		if m := found[hash]; m != nil {
			applyMetadata(&torrents[idx], m)
		} else {
			i.magnetMetadataAPI.Enqueue(hash, torrents[idx].MagnetLink)
		}
	}
	return torrents
}

func applyMetadata(it *schema.IndexedTorrent, m *magnet.MetadataResponse) {
	it.Size = utils.FormatBytes(m.Size)
	// the torrent's own name is more accurate than the one in the magnet
	if m.Name != "" {
		it.Title = m.Name
	}
	if files := metadataFiles(m); len(files) > 0 {
		it.Files = files
	}
	if it.Date.IsZero() {
		it.Date = m.CreatedAt
	}
}

// maxListedFiles bounds files[] in a response. The list is cut at the end, so
// the position of each file is still its index in the torrent.
const maxListedFiles = 1000

func metadataFiles(m *magnet.MetadataResponse) []schema.File {
	files := make([]schema.File, 0, min(len(m.Files), maxListedFiles))
	for _, f := range m.Files[:min(len(m.Files), maxListedFiles)] {
		files = append(files, schema.File{Path: f.Path, Size: utils.FormatBytes(f.Size), SizeBytes: f.Size})
	}
	return files
}

// indexMetadata adds metadata fetched in the background to the torrent's
// Meilisearch document, so /search has it without a new scrape.
func (i *Indexer) indexMetadata(m *magnet.MetadataResponse) {
	doc := map[string]any{"id": m.InfoHash, "info_hash": m.InfoHash, "size": utils.FormatBytes(m.Size)}
	if files := metadataFiles(m); len(files) > 0 {
		doc["files"] = files
	}
	if err := i.search.UpsertDocuments([]map[string]any{doc}); err != nil {
		logging.Warn().Err(err).Str("info_hash", m.InfoHash).Msg("Failed to send magnet metadata to Meilisearch")
	}
}

// needsFileList reports whether a torrent still lacks the files[] that let a
// client pick the episode inside a pack: any release on a season/episode
// request, or one whose release name announces a pack. A release name that
// says nothing about seasons defers to the page title ("4ª Temporada"); one
// that names a single episode does not, or every episode listed on a season
// page would cost a metadata lookup.
func needsFileList(it schema.IndexedTorrent, seriesRequest bool) bool {
	if len(it.Files) > 0 {
		return false
	}
	if seriesRequest {
		return true
	}
	release := parseReleaseInfo(it.Title)
	if !release.empty() {
		return isMultiEpisodeRelease(it.Title)
	}
	return isMultiEpisodeRelease(it.OriginalTitle)
}

func FallbackPostTitle(i *Indexer, r *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	if r == nil {
		return torrents
	}
	emptyTitles := 0

	for idx := range torrents {
		if torrents[idx].Title == "" {
			if i.config.FallbackTitleEnabled {
				torrents[idx].Title = fmt.Sprintf("[UNSAFE] %s", torrents[idx].OriginalTitle)
			} else {
				emptyTitles++
			}
		}
	}

	if emptyTitles > 0 && !i.magnetMetadataAPI.IsEnabled() {
		logging.WarnWithRequest(r).
			Int("empty_titles", emptyTitles).
			Msg("Some torrents have empty titles. Consider setting up MAGNET_METADATA_API (recommended) or set FALLBACK_TITLE_ENABLED=true.")
	}

	return torrents
}

func AddSimilarityCheck(i *Indexer, r *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	if r == nil {
		return torrents
	}
	q := r.URL.Query().Get("q")
	if id, isIMDb := IMDbIDFromQuery(q); isIMDb {
		// An IMDb ID has no text to compare titles with: score by the ID
		// itself, so these results don't sink to the bottom of a merged
		// list (/indexers/multi) and get cut first by limit.
		for i, it := range torrents {
			if reIMDbIDInText.FindString(strings.ToLower(it.IMDB)) == id {
				torrents[i].Similarity = 1
			} else {
				torrents[i].Similarity = 0
			}
		}
		sortBySimilarity(torrents)
		return torrents
	}
	qNorm := normalize(q)

	// Season, episode and year in the query ("The Boys S05E03", "The Boys
	// temporada 5 episodio 3", "Duna Parte Dois 2024") are checked against
	// the release, not matched as text: the title match uses what is left
	qq := parseQueryTarget(qNorm)
	episodeQuery := qq.episode > 0

	for i, it := range torrents {
		// Extract main title (before year/quality patterns)
		mainTitle := extractMainTitle(stripAudioSuffix(it.Title))
		originalTitle := extractMainTitle(cleanOriginalTitleForMatch(it.OriginalTitle))

		combined := normalize(mainTitle + " " + originalTitle)

		splitLength := 2
		sim := edlib.JaccardSimilarity(combined, qNorm, splitLength)

		// Check if main title matches (without season/episode/year); an empty
		// title is a substring of every query, so it never counts as a match
		titleMatches := combined != "" && qq.title != "" &&
			(strings.Contains(combined, qq.title) || strings.Contains(qq.title, combined)) &&
			releaseYearFits(it, qq)

		if titleMatches && releaseFitsQuery(it, qq) {
			sim = max(sim, 0.5)
		}

		torrents[i].Similarity = sim
	}

	// Filter low similarity, unless filter_results=false
	if q != "" && filterResults(r) {
		threshold := defaultMinSimilarity
		if episodeQuery {
			// Query has episode: require either boost (0.5) or high base similarity
			threshold = 0.45
		}
		if minSim, ok := minSimilarityParam(r); ok {
			threshold = minSim
		}
		torrents = utils.Filter(torrents, func(it schema.IndexedTorrent) bool {
			// A release that names only other seasons (the 6ª Temporada
			// pack for "Round 6 temporada 2") is never it, however close
			// the names are
			// parsing the release name is the costly part of this filter:
			// skip it when the query names no season or episode, and parse
			// it once when it does
			var info releaseInfo
			if qq.season > 0 || episodeQuery {
				info = releaseInfoOf(it)
			}
			if qq.season > 0 && !info.empty() && !info.hasSeason(qq.season) {
				return false
			}
			if episodeQuery {
				// Must have the episode OR very high similarity; a release
				// that names other episodes (S05E02 for S05E03) is never it,
				// however much "temporada" it shares with the query
				if info.hasEpisode(qq.season, qq.episode) {
					return it.Similarity >= threshold
				}
				return len(info.episodes) == 0 && it.Similarity >= max(threshold, 0.48)
			}
			return it.Similarity >= threshold
		})
	}

	sortBySimilarity(torrents)
	return torrents
}

// queryTarget is what a search query asks for: the title, and the season,
// episode and year when it names them (0 / "" otherwise).
type queryTarget struct {
	title           string
	season, episode int
	year            string
}

var (
	reQuerySxxEyy    = regexp.MustCompile(`\bs(\d{1,2}) ?e(\d{1,3})\b`)
	reQuerySxx       = regexp.MustCompile(`\bs(\d{1,2})\b`)
	reQuerySeason    = regexp.MustCompile(`\b(?:temporada|season) (\d{1,2})\b`)
	reQueryNthSeason = regexp.MustCompile(`\b(\d{1,2}) ?(?:ª|º|a|o)? temporada\b`)
	reQueryEpisode   = regexp.MustCompile(`\b(?:episodio|episode) (\d{1,3})\b`)
	reQueryLastYear  = regexp.MustCompile(` ((?:19|20)\d{2})$`)
)

// parseQueryTarget splits a normalized query into title, season, episode and
// a trailing year. A number is only a year when it could be a release year
// ("Blade Runner 2049" keeps its 2049).
func parseQueryTarget(qNorm string) queryTarget {
	var qt queryTarget
	atoi := func(v string) int { n, _ := strconv.Atoi(v); return n }
	rest := qNorm
	if m := reQuerySxxEyy.FindStringSubmatch(rest); m != nil {
		qt.season, qt.episode = atoi(m[1]), atoi(m[2])
		rest = reQuerySxxEyy.ReplaceAllString(rest, " ")
	}
	// "temporada 2" first: in "Round 6 temporada 2" the 6 belongs to the
	// title, and "6 temporada" would read as the sixth season
	for _, re := range []*regexp.Regexp{reQuerySeason, reQueryNthSeason} {
		if m := re.FindStringSubmatch(rest); m != nil {
			qt.season = max(qt.season, atoi(m[1]))
			rest = re.ReplaceAllString(rest, " ")
			break
		}
	}
	if m := reQuerySxx.FindStringSubmatch(rest); m != nil {
		qt.season = max(qt.season, atoi(m[1]))
		rest = reQuerySxx.ReplaceAllString(rest, " ")
	}
	if m := reQueryEpisode.FindStringSubmatch(rest); m != nil {
		qt.episode = max(qt.episode, atoi(m[1]))
		rest = reQueryEpisode.ReplaceAllString(rest, " ")
	}
	rest = strings.TrimSpace(reWhitespace.ReplaceAllString(rest, " "))
	if m := reQueryLastYear.FindStringSubmatch(rest); m != nil && atoi(m[1]) <= time.Now().Year()+1 {
		qt.year = m[1]
		rest = strings.TrimSpace(strings.TrimSuffix(rest, m[0]))
	}
	qt.title = rest
	return qt
}

// releaseInfoOf reads season/episode from the release name, or from the
// post title when the name says nothing about them.
func releaseInfoOf(it schema.IndexedTorrent) releaseInfo {
	info := parseReleaseInfo(it.Title)
	if info.empty() {
		info = parseReleaseInfo(it.OriginalTitle)
	}
	return info
}

// releaseHasEpisode reports whether the release names that very episode
// (S05E03, S05E01-E04): a season pack does not count, as before.
func releaseHasEpisode(it schema.IndexedTorrent, season, episode int) bool {
	return releaseInfoOf(it).hasEpisode(season, episode)
}

// hasEpisode reports whether the release names that very episode.
func (info releaseInfo) hasEpisode(season, episode int) bool {
	for _, e := range info.episodes {
		if (season == 0 || e.season == season) && e.from <= episode && episode <= e.to {
			return true
		}
	}
	return false
}

// releaseFitsQuery reports whether a release whose title matches may get the
// title boost: an episode query needs that episode; a season query, a
// release of that season (or one that names no season at all).
func releaseFitsQuery(it schema.IndexedTorrent, qt queryTarget) bool {
	if qt.episode > 0 {
		return releaseHasEpisode(it, qt.season, qt.episode)
	}
	if qt.season > 0 {
		info := releaseInfoOf(it)
		return info.empty() || info.hasSeason(qt.season)
	}
	return true
}

// releaseYearFits reports whether the release can be from the query's year:
// a release that states years, none of them within a year of it, is another
// work with the same name (Duna 1984 for "Duna 2021"). A number that is part
// of the title (the 1923 of "1923 2022") is not a release year.
func releaseYearFits(it schema.IndexedTorrent, qt queryTarget) bool {
	if qt.year == "" {
		return true
	}
	want, _ := strconv.Atoi(qt.year)
	titleWords := strings.Fields(qt.title)
	found := false
	for _, y := range reYearWord.FindAllString(stripAudioSuffix(it.Title)+" "+it.Year, -1) {
		if slices.Contains(titleWords, y) {
			continue
		}
		found = true
		if n, _ := strconv.Atoi(y); n >= want-1 && n <= want+1 {
			return true
		}
	}
	return !found
}

func sortBySimilarity(torrents []schema.IndexedTorrent) {
	// int((j-i)*1000) tied scores less than 0.001 apart, an ordering that is
	// not transitive
	slices.SortFunc(torrents, func(i, j schema.IndexedTorrent) int {
		return cmp.Compare(j.Similarity, i.Similarity)
	})
}

// defaultMinSimilarity drops what the sites' full-text search adds around the
// real hits (other shows that mention the title in the post body score up to
// ~0.29, close spellings and translations of the title score 0.4+).
const defaultMinSimilarity float32 = 0.35

// filterResults reads "filter_results"; only an explicit false turns the
// similarity filter off.
func filterResults(r *http.Request) bool {
	v, err := strconv.ParseBool(r.URL.Query().Get("filter_results"))
	return err != nil || v
}

// minSimilarityParam reads "min_similarity" (0 to 1).
func minSimilarityParam(r *http.Request) (float32, bool) {
	v, err := strconv.ParseFloat(r.URL.Query().Get("min_similarity"), 32)
	if err != nil || v < 0 || v > 1 {
		return 0, false
	}
	return float32(v), true
}

var accentReplacer = strings.NewReplacer(
	"á", "a", "à", "a", "ã", "a", "â", "a",
	"é", "e", "è", "e", "ê", "e",
	"í", "i", "ì", "i", "î", "i",
	"ó", "o", "ò", "o", "õ", "o", "ô", "o",
	"ú", "u", "ù", "u", "û", "u",
	"ç", "c",
)

// normalize removes accents and punctuation, and lowercases
func normalize(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, ".", " ")
	s = strings.ReplaceAll(s, "-", " ")
	s = strings.ReplaceAll(s, "_", " ")
	// "Star Wars: Andor" must still contain "star wars andor"
	s = reQueryNoise.ReplaceAllString(s, " ")
	s = accentReplacer.Replace(s)
	// "Duna - Parte" would keep three spaces and stop matching "duna parte"
	s = reWhitespace.ReplaceAllString(s, " ")
	s = reSequelNumberWord.ReplaceAllStringFunc(s, func(m string) string {
		f := strings.Fields(m)
		return f[0] + " " + sequelNumberWords[f[1]]
	})
	return strings.TrimSpace(s)
}

// "parte dois" and "parte 2" name the same sequel; only number words right
// after parte/part/volume/capitulo are converted ("um sonho" stays as is).
var (
	sequelNumberWords = map[string]string{
		"um": "1", "uma": "1", "dois": "2", "duas": "2", "tres": "3", "quatro": "4", "cinco": "5",
		"one": "1", "two": "2", "three": "3", "four": "4", "five": "5",
	}
	reSequelNumberWord = regexp.MustCompile(`\b(?:parte|part|volume|vol|capitulo|chapter) (?:um|uma|dois|duas|tres|quatro|cinco|one|two|three|four|five)\b`)
)

// cleanOriginalTitleForMatch keeps only the post title: some sites put the
// whole post header (several lines with date and tags) in original_title,
// and the audio tags the indexer appended are not part of the name.
func cleanOriginalTitleForMatch(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return stripAudioSuffix(strings.TrimSpace(s))
}

// extractMainTitle extracts the main title before year/quality patterns
func extractMainTitle(title string) string {
	// Remove quality/year patterns: S01E01, 1080p, WEB-DL, etc.
	title = reQualitySuffix.ReplaceAllString(title, "")
	// Remove years, but not one the title starts with: that one is the title
	// itself (1917, 2012, 1923), and removing it left nothing to compare
	lead := ""
	if loc := reYearWord.FindStringIndex(title); loc != nil &&
		strings.IndexFunc(title[:loc[0]], isLetterOrDigit) < 0 {
		lead, title = title[:loc[1]], title[loc[1]:]
	}
	return strings.TrimSpace(lead + reYearWord.ReplaceAllString(title, ""))
}

func isLetterOrDigit(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// ApplyLimit limits the number of results based on the "limit" query parameter
func ApplyLimit(_ *Indexer, r *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	if r == nil {
		return torrents
	}
	limitStr := r.URL.Query().Get("limit")
	if limitStr == "" {
		return torrents
	}

	limit, err := strconv.Atoi(limitStr)
	if err != nil || limit <= 0 {
		return torrents
	}

	if len(torrents) > limit {
		return torrents[:limit]
	}

	return torrents
}

// ApplySorting sorts the results based on "sortBy" and "sortDirection" query parameters
func ApplySorting(_ *Indexer, r *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	if r == nil {
		return torrents
	}
	slices.SortFunc(torrents, torrentComparator(r.URL.Query()))
	return torrents
}

// torrentComparator returns the ordering requested by the "sortBy" and
// "sortDirection" query parameters. Shared by ApplySorting and /indexers/multi.
func torrentComparator(params url.Values) func(i, j schema.IndexedTorrent) int {
	sortBy := params.Get("sortBy")
	q := params.Get("q")
	if sortBy == "" {
		if q == "" {
			sortBy = "date"
		} else {
			// for search queries, default to sorting by similarity
			sortBy = "similarity"
		}
	}

	sortDirection := params.Get("sortDirection")
	ascending := sortDirection == "asc"

	return func(i, j schema.IndexedTorrent) int {
		var cmp int
		switch sortBy {
		case "title":
			cmp = strings.Compare(strings.ToLower(i.Title), strings.ToLower(j.Title))
		case "original_title":
			cmp = strings.Compare(strings.ToLower(i.OriginalTitle), strings.ToLower(j.OriginalTitle))
		case "year":
			cmp = strings.Compare(i.Year, j.Year)
		case "date":
			if i.Date.Before(j.Date) {
				cmp = -1
			} else if i.Date.After(j.Date) {
				cmp = 1
			}
		case "seed_count", "seeders":
			cmp = i.SeedCount - j.SeedCount
		case "leech_count", "leechers":
			cmp = i.LeechCount - j.LeechCount
		case "size":
			// Parse size strings to bytes for accurate comparison
			iBytes := utils.ParseSize(i.Size)
			jBytes := utils.ParseSize(j.Size)
			if iBytes < jBytes {
				cmp = -1
			} else if iBytes > jBytes {
				cmp = 1
			}
		case "similarity":
			if i.Similarity < j.Similarity {
				cmp = -1
			} else if i.Similarity > j.Similarity {
				cmp = 1
			}
		default:
			return 0
		}

		if !ascending {
			cmp = -cmp
		}
		if cmp == 0 && sortBy != "seed_count" && sortBy != "seeders" {
			// ties go to the torrent with more seeds, whatever the direction
			cmp = j.SeedCount - i.SeedCount
		}
		return cmp
	}
}

// releaseHasQuality tells whether a release name states the asked resolution.
// Only the name is checked: a magnet's base32 info hash can contain "4K".
// 2160p, 4k and uhd are the same thing.
func releaseHasQuality(title, quality string) bool {
	name := " " + reNonAlphanumeric.ReplaceAllString(strings.ToLower(title), " ") + " "
	words := []string{quality}
	switch quality {
	case "2160p", "4k", "uhd":
		words = []string{"2160p", "4k", "uhd"}
	}
	for _, w := range words {
		if strings.Contains(name, " "+w+" ") {
			return true
		}
	}
	return false
}

// FilterBy filters the results based on various query parameters
func FilterBy(_ *Indexer, r *http.Request, torrents []schema.IndexedTorrent) []schema.IndexedTorrent {
	if r == nil {
		return torrents
	}
	audioParam := r.URL.Query().Get("audio")
	yearParam := r.URL.Query().Get("year")
	imdbParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("imdb")))
	season := positiveIntParam(r, "season")
	episode := positiveIntParam(r, "episode")
	quality := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("quality")))

	var requestedAudioTags []string
	if audioParam != "" {
		parts := strings.Split(audioParam, ",")
		for _, p := range parts {
			if t := audioFilterTag(p); t != "" {
				requestedAudioTags = append(requestedAudioTags, t)
			}
		}
	}

	// accept a full imdb link too, and compare IDs exactly (tt1234567 != tt12345678)
	if id := reIMDbIDInText.FindString(imdbParam); id != "" {
		imdbParam = id
	} else if id := reIMDbIDInText.FindString("tt" + imdbParam); id != "" {
		imdbParam = id // bare digits: 0903747
	}

	if len(requestedAudioTags) == 0 && yearParam == "" && imdbParam == "" && season == 0 && episode == 0 && quality == "" {
		return torrents
	}

	// Pages that list single episodes: a release from one of them that has no
	// name of its own (magnet without dn, title taken from the page) is most
	// likely one more episode, not the pack the page title announces.
	episodePages := map[string]bool{}
	if episode > 0 {
		for _, it := range torrents {
			if it.Details != "" && len(parseReleaseInfo(it.Title).episodes) > 0 {
				episodePages[it.Details] = true
			}
		}
	}

	return utils.Filter(torrents, func(it schema.IndexedTorrent) bool {
		if len(requestedAudioTags) > 0 {
			hasAudio := false
			for _, audio := range it.Audio {
				if slices.Contains(requestedAudioTags, strings.ToLower(audio.String())) {
					hasAudio = true
					break
				}
			}
			if !hasAudio {
				return false
			}
		}

		// Filter by resolution (quality=2160p, 4k, 1080p...)
		if quality != "" && !releaseHasQuality(it.Title, quality) {
			return false
		}

		if yearParam != "" {
			if it.Year != yearParam {
				return false
			}
		}

		if imdbParam != "" {
			if reIMDbIDInText.FindString(strings.ToLower(it.IMDB)) != imdbParam {
				return false
			}
		}

		// Filter by season / episode
		if season > 0 || episode > 0 {
			info := parseReleaseInfo(it.Title)
			if episode > 0 && len(info.episodes) == 0 && episodePages[it.Details] && titleFromPage(it) {
				return false
			}
			if info.empty() {
				info = parseReleaseInfo(it.OriginalTitle)
			}
			if !info.matches(season, episode) {
				return false
			}
		}

		return true
	})
}

// titleFromPage reports whether a release has no name of its own: its title
// is the post title (what the indexers use when the magnet has no dn).
func titleFromPage(it schema.IndexedTorrent) bool {
	t := strings.TrimSpace(stripAudioSuffix(it.Title))
	return t == "" || t == strings.TrimSpace(stripAudioSuffix(it.OriginalTitle))
}

// audioTagAliases maps the language codes clients send to the tags results
// carry ("brazilian", "eng"...): ISO 639-1/639-2 codes and common names.
var audioTagAliases = map[string]string{
	"por": "brazilian", "pt": "brazilian", "pt-br": "brazilian", "ptbr": "brazilian", "pob": "brazilian",
	"portuguese": "brazilian", "portugues": "brazilian", "dublado": "brazilian",
	"en": "eng", "english": "eng", "ingles": "eng",
	"es": "spa", "spanish": "spa", "fr": "fra", "fre": "fra", "french": "fra",
	"de": "deu", "ger": "deu", "german": "deu", "it": "ita", "italian": "ita",
	"ja": "jpn", "japanese": "jpn", "ko": "kor", "korean": "kor",
}

// audioFilterTag turns one value of the "audio" param into the tag results
// carry: "por", "pt-br" and "Português" all mean "brazilian".
func audioFilterTag(v string) string {
	t := accentReplacer.Replace(strings.TrimSpace(strings.ToLower(v)))
	if t == "" {
		return ""
	}
	if alias, ok := audioTagAliases[t]; ok {
		return alias
	}
	if a := schema.GetAudioFromString(strings.TrimSpace(v)); a != nil {
		return a.String()
	}
	return t
}

// positiveIntParam reads a query param that must be a positive integer; 0 means absent or invalid.
func positiveIntParam(r *http.Request, name string) int {
	n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get(name)))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

var (
	// "theboyss04e08": a season/episode marker glued to the name
	reGluedEpisode = regexp.MustCompile(`([a-z])(s\d{1,2} ?e\d)`)
	// S04E10, S04E08-E10, S01E01-03, S06E01-02-03, S01E01E02E03
	reReleaseEpisode = regexp.MustCompile(`\bs(\d{1,2}) ?e(\d{1,3})((?: ?- ?e?\d{1,3}\b| ?e\d{1,3})*)`)
	// one link of an episode chain: "-03", "-e03", "e03"
	reReleaseEpisodeLink = regexp.MustCompile(`( ?- ?e?| ?e)(\d{1,3})`)
	// S01-S05, S01 a S05
	reReleaseSeasonRange = regexp.MustCompile(`\bs(\d{1,2}) ?(?:-|a|ao|ate|to) ?s?(\d{1,2})\b`)
	// S04
	reReleaseSeason = regexp.MustCompile(`\bs(\d{1,2})\b`)
	// 4ª Temporada, 4a temporada, 5 Temporada, 1ª a 5ª Temporada
	reReleaseNthSeason = regexp.MustCompile(`\b(\d{1,2}) ?(?:ª|º|°|a|o)? ?(?:(?:-|a|ao|ate) ?(\d{1,2}) ?(?:ª|º|°|a|o)? ?)?temporadas?\b`)
	// Temporada 4, Season 4, Seasons 1-5
	reReleaseSeasonWord = regexp.MustCompile(`\b(?:temporadas?|seasons?) ?(\d{1,2})(?: ?(?:-|a|ao|ate|to) ?(\d{1,2}))?\b`)
	// Todas as Temporadas, Série Completa, Complete Series
	reReleaseAllSeasons = regexp.MustCompile(`\btodas (?:as )?temporadas\b|\bserie completa\b|\bcomplete series\b`)
)

type releaseEpisodeRange struct{ season, from, to int }

// releaseInfo is the season/episode coverage a release title announces.
type releaseInfo struct {
	seasons  [][2]int // inclusive ranges
	episodes []releaseEpisodeRange
	all      bool
}

// releaseDotReplacer turns the separators of release names into spaces.
var releaseDotReplacer = strings.NewReplacer(".", " ", "_", " ")

func parseReleaseInfo(title string) releaseInfo {
	s := accentReplacer.Replace(strings.ToLower(title))
	s = releaseDotReplacer.Replace(s)
	s = reGluedEpisode.ReplaceAllString(s, "$1 $2")
	s = reWhitespace.ReplaceAllString(s, " ")

	var info releaseInfo
	addSeasons := func(from, to string) {
		a, _ := strconv.Atoi(from)
		b, err := strconv.Atoi(to)
		if err != nil || b < a {
			b = a
		}
		if a > 0 {
			info.seasons = append(info.seasons, [2]int{a, b})
		}
	}
	for _, m := range reReleaseEpisode.FindAllStringSubmatch(s, -1) {
		info.episodes = append(info.episodes, episodeChain(m[1], m[2], m[3])...)
	}
	for _, re := range []*regexp.Regexp{reReleaseSeasonRange, reReleaseNthSeason, reReleaseSeasonWord} {
		for _, m := range re.FindAllStringSubmatch(s, -1) {
			addSeasons(m[1], m[2])
		}
	}
	for _, m := range reReleaseSeason.FindAllStringSubmatch(s, -1) {
		addSeasons(m[1], "")
	}
	info.all = reReleaseAllSeasons.MatchString(s)
	return info
}

// isMultiEpisodeRelease reports whether a release title announces more than
// one episode: a season pack, a season range or an episode range.
func isMultiEpisodeRelease(title string) bool {
	info := parseReleaseInfo(title)
	if info.all || len(info.seasons) > 0 && len(info.episodes) == 0 || len(info.episodes) > 1 {
		return true
	}
	for _, e := range info.episodes {
		if e.to > e.from {
			return true
		}
	}
	return false
}

// episodeChain reads the episodes after "sNN eNN": one "-NN" is a range
// (S04E08-E10), more links are a list (S06E01-02-03 is 1, 2 and 3, not 1-2),
// and glued "eNN" are a list too (S01E01E02E03).
func episodeChain(seasonStr, firstStr, links string) []releaseEpisodeRange {
	season, _ := strconv.Atoi(seasonStr)
	first, _ := strconv.Atoi(firstStr)
	parts := reReleaseEpisodeLink.FindAllStringSubmatch(links, -1)
	if len(parts) == 1 && strings.Contains(parts[0][1], "-") {
		to, _ := strconv.Atoi(parts[0][2])
		if to < first {
			to = first
		}
		return []releaseEpisodeRange{{season, first, to}}
	}
	out := []releaseEpisodeRange{{season, first, first}}
	for _, p := range parts {
		if n, _ := strconv.Atoi(p[2]); n > 0 {
			out = append(out, releaseEpisodeRange{season, n, n})
		}
	}
	return out
}

func (ri releaseInfo) empty() bool {
	return len(ri.seasons) == 0 && len(ri.episodes) == 0 && !ri.all
}

func (ri releaseInfo) hasSeason(n int) bool {
	if ri.all {
		return true
	}
	for _, r := range ri.seasons {
		if r[0] <= n && n <= r[1] {
			return true
		}
	}
	for _, e := range ri.episodes {
		if e.season == n {
			return true
		}
	}
	return false
}

// matches reports whether the release holds season (0 = any) and episode (0 = any).
// A season pack holds every episode of its seasons; without a season, only
// explicit episodes (S01E10) can match an episode.
func (ri releaseInfo) matches(season, episode int) bool {
	if episode == 0 {
		return ri.hasSeason(season)
	}
	for _, e := range ri.episodes {
		if (season == 0 || e.season == season) && e.from <= episode && episode <= e.to {
			return true
		}
	}
	return season > 0 && len(ri.episodes) == 0 && ri.hasSeason(season)
}
