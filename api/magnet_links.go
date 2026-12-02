package handler

import (
	"regexp"
	"strings"
)

// reTranslatedAnnounce casa o "anunciar" no fim do caminho de um tracker,
// com a barra literal ou codificada (%2F).
var reTranslatedAnnounce = regexp.MustCompile(`(?i)(/|%2F)anunciar(&|$)`)

// reMangledTracker casa um tr= sem pontuação: protocolo, host (termina em letra),
// porta e "announce" colados.
var reMangledTracker = regexp.MustCompile(`(?i)([?&]tr=)(udp|https?)([a-z0-9][a-z0-9.-]*\.[a-z]{2,})(\d{2,5})announce\b`)

func normalizeMagnet(mag string) string {
	mag = strings.TrimSpace(mag)
	// Decodifica entidades HTML (necessário para extrair dn= e xl=)
	mag = strings.ReplaceAll(mag, "&amp;", "&")
	mag = strings.ReplaceAll(mag, "&#38;", "&")
	mag = strings.ReplaceAll(mag, "&#038;", "&")
	mag = strings.ReplaceAll(mag, "\n", "")
	mag = strings.ReplaceAll(mag, "\r", "")
	// Fix missing colon in urn:btih: (goquery strips it)
	mag = regexp.MustCompile(`xt=urnbtih`).ReplaceAllString(mag, "xt=urn:btih:")
	mag = regexp.MustCompile(`xt=urn:btih([^:])`).ReplaceAllString(mag, "xt=urn:btih:$1")
	// o site publica trackers sem "://", ":" e "/" ("udptracker.opentrackr.org1337announce")
	mag = reMangledTracker.ReplaceAllString(mag, "$1$2://$3:$4/announce")
	// o tradutor automático do site troca "announce" por "anunciar" em alguns trackers
	mag = reTranslatedAnnounce.ReplaceAllString(mag, "${1}announce$2")
	return mag
}
