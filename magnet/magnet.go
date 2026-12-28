package magnet

import (
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Magnet link components.
type Magnet struct {
	InfoHash    T          // Expected in this implementation
	Trackers    []string   // "tr" values
	DisplayName string     // "dn" value, if not empty
	Params      url.Values // All other values, such as "x.pe", "as", "xs" etc.
}

const xtPrefix = "urn:btih:"

// brokenXtStarts are the starts some posts print when "xt=urn:btih:", percent
// encoded, loses a "%": "xt=urn%3Abtih:" and "xt%3Durn:btih:".
var brokenXtStarts = []string{"magnet:?xt=urn3abtih:", "magnet:?xt3durn:btih:"}

// Repair rewrites the start of a malformed magnet of the BR sites, so any
// client can open it. The rest of the link stays as the site wrote it.
func Repair(uri string) string {
	uri = strings.TrimSpace(uri)
	uri = strings.ReplaceAll(uri, "magnet:xt=", "magnet:?xt=")
	uri = strings.ReplaceAll(uri, "magnet:? ", "magnet:?")
	for _, start := range brokenXtStarts {
		if len(uri) >= len(start) && strings.EqualFold(uri[:len(start)], start) {
			return "magnet:?xt=" + xtPrefix + uri[len(start):]
		}
	}
	return uri
}

// ParseMagnetUri parses Magnet-formatted URIs into a Magnet instance
func ParseMagnetUri(uri string) (m Magnet, err error) {
	uri = Repair(uri)

	u, err := url.Parse(uri)
	if err != nil {
		err = fmt.Errorf("error parsing uri: %w", err)
		return
	}
	if u.Scheme != "magnet" {
		err = fmt.Errorf("unexpected scheme %q", u.Scheme)
		return
	}
	q := u.Query()
	xt := q.Get("xt")
	m.InfoHash, err = parseInfohash(xt)
	if err != nil {
		err = fmt.Errorf("error parsing infohash %q: %w", xt, err)
		return
	}
	dropFirst(q, "xt")
	m.DisplayName = q.Get("dn")
	if name, key, ok := firstDisplayName(u.RawQuery); ok {
		// the first dn in the link wins, even when the post printed it without
		// "=" ("&dnStick.S02E05.1080p"): sites append their own dn later
		m.DisplayName = name
		delete(q, key)
	}
	dropFirst(q, "dn")
	for k, v := range q {
		if len(k) > 2 && strings.EqualFold(k[:2], "dn") && len(v) == 1 && v[0] == "" {
			delete(q, k) // another dn without "="
		}
	}
	m.Trackers = q["tr"]
	delete(q, "tr")
	if len(q) == 0 {
		q = nil
	}
	m.Params = q
	return
}

func parseInfohash(xt string) (ih T, err error) {
	if !strings.HasPrefix(xt, xtPrefix) {
		err = errors.New("bad xt parameter prefix")
		return
	}
	encoded := strings.ToUpper(xt[len(xtPrefix):])
	decode := func() func(dst, src []byte) (int, error) {
		switch len(encoded) {
		case 40:
			return hex.Decode
		case 32:
			return base32.StdEncoding.Decode
		}
		return nil
	}()
	if decode == nil {
		err = fmt.Errorf("unhandled xt parameter encoding (encoded length %d)", len(encoded))
		return
	}
	n, err := decode(ih[:], []byte(encoded))
	if err != nil {
		err = fmt.Errorf("error decoding xt: %w", err)
		return
	}
	if n != 20 {
		// base32 with '=' padding decodes fewer bytes from 32 characters:
		// malformed input from a scraped page, not an internal invariant
		err = fmt.Errorf("xt decodes to %d bytes, want 20", n)
		return
	}
	return
}

func dropFirst(vs url.Values, key string) {
	sl := vs[key]
	switch len(sl) {
	case 0, 1:
		vs.Del(key)
	default:
		vs[key] = sl[1:]
	}
}

// firstDisplayName returns the first dn of the raw query in link order. A dn
// printed without "=" arrives from url.Query as a key with no value; key is
// that key, to drop it from Params. ok is false when the first dn is the
// well-formed one (or there is none), which q.Get("dn") already gives.
func firstDisplayName(rawQuery string) (name, key string, ok bool) {
	for _, part := range strings.Split(rawQuery, "&") {
		if len(part) < 2 || !strings.EqualFold(part[:2], "dn") {
			continue
		}
		if strings.HasPrefix(part[2:], "=") {
			return "", "", false
		}
		if len(part) == 2 || strings.Contains(part, "=") {
			continue
		}
		k, err := url.QueryUnescape(part)
		if err != nil {
			continue
		}
		return strings.TrimSpace(k[2:]), k, true
	}
	return "", "", false
}
