package handler

import (
	"regexp"
	"strings"
)

// labelAudio turns what a label or section says about the audio into a
// release-name marker getAudioFromTitle understands, or "".
func labelAudio(text string) string {
	l := " " + reNonAlphanumeric.ReplaceAllString(normalizeForMatch(text), " ") + " "
	switch {
	case strings.Contains(l, " nacional "):
		return "NACIONAL"
	case strings.Contains(l, " dual "):
		return "DUAL"
	case strings.Contains(l, " dublado "):
		return "DUBLADO"
	case strings.Contains(l, " legendado "):
		return "LEGENDADO"
	}
	return ""
}

// hasAudioMarker reports whether a release name already says its audio, using
// the same words as getAudioFromTitle.
func hasAudioMarker(releaseTitle string) bool {
	words := " " + strings.TrimSpace(reNonAlphanumeric.ReplaceAllString(normalizeForMatch(stripAudioSuffix(releaseTitle)), " ")) + " "
	for _, m := range append(append([]string{}, ptAudioMarkers...), subtitleMarkers...) {
		if strings.Contains(words, " "+m+" ") {
			return true
		}
	}
	for w := range otherAudioWords {
		if strings.Contains(words, " "+w+" ") {
			return true
		}
	}
	return false
}

// reLabelTags matches the quality tags a label may tell that a release name
// lacks: two YTS releases share "Mortal Kombat II (2026) [1080p] [YTS.BZ]"
// and only the label says one of them is x265.
var reLabelTags = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|x265|x264|hevc|hdr10\+?|hdr|dv|web-?dl|web-?rip|bluray|brrip)(?:\b|$)`)

// withLabelTags appends to releaseTitle the label's quality tags it lacks.
func withLabelTags(releaseTitle, label string) string {
	have := strings.ToLower(reNonAlphanumeric.ReplaceAllString(normalizeForMatch(releaseTitle), ""))
	var extra []string
	for _, tag := range reLabelTags.FindAllString(label, -1) {
		key := strings.ToLower(reNonAlphanumeric.ReplaceAllString(normalizeForMatch(tag), ""))
		switch {
		case strings.Contains(have, key):
			continue
		case key == "4k" && strings.Contains(have, "2160p"), key == "2160p" && strings.Contains(have, "4k"):
			continue
		case key == "hdr" && strings.Contains(have, "hdr10"):
			continue
		}
		have += key
		extra = append(extra, tag)
	}
	if len(extra) == 0 {
		return releaseTitle
	}
	return releaseTitle + " " + strings.Join(extra, " ")
}

// sizeFromButtonLabel devolve o tamanho escrito no rótulo do botão ("7.49 GB"),
// ou "" se o rótulo não tiver exatamente um.
func sizeFromButtonLabel(label string) string {
	if sizes := findSizesFromText(label); len(sizes) == 1 {
		return sizes[0]
	}
	return ""
}

// isGluedRelease reporta um dn sem separadores em volta do SxxEyy.
func isGluedRelease(title string) bool {
	return reGluedMarkerBefore.MatchString(title) || reGluedMarkerAfter.MatchString(title)
}
