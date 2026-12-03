package magnet

import "testing"

// bludv publicou o magnet do Stick S02E05 com "&dnStick..." (sem "="): o nome
// sumia, o release ficava sem episódio e o guindex o tratava como pack da
// temporada, tocando o E05 quando o pedido era o E06.
func TestParseMagnetUri_dnWithoutEquals(t *testing.T) {
	cases := []struct{ uri, want string }{
		{"magnet:?xt=urn:btih:00313d8a73fa29ad6898b0e0d3ae6bd8a8f4f7f6&dnStick.S02E05.1080p.DUAL.5.1+%5D&tr=udp://tracker.opentrackr.org:1337/announce", "Stick.S02E05.1080p.DUAL.5.1 ]"},
		// baixarapido acrescenta o próprio dn depois: o primeiro do link vale
		{"magnet:?xt=urn:btih:00313d8a73fa29ad6898b0e0d3ae6bd8a8f4f7f6&dnStick.S02E05.1080p&tr=udp://a:1/announce&dn=BAIXARAPIDO.COM-.EPISODIO-05.WEB-DL", "Stick.S02E05.1080p"},
		{"magnet:?xt=urn:btih:00313d8a73fa29ad6898b0e0d3ae6bd8a8f4f7f6&dn=Show.S01E02&dnOutro", "Show.S01E02"},
		{"magnet:?xt=urn:btih:00313d8a73fa29ad6898b0e0d3ae6bd8a8f4f7f6&tr=udp://a:1/announce", ""},
	}
	for _, c := range cases {
		m, err := ParseMagnetUri(c.uri)
		if err != nil {
			t.Fatalf("%s: %v", c.uri, err)
		}
		if m.DisplayName != c.want {
			t.Errorf("%s: dn = %q, want %q", c.uri, m.DisplayName, c.want)
		}
		if len(m.Params) != 0 {
			t.Errorf("%s: params = %v, want none", c.uri, m.Params)
		}
		if len(m.Trackers) == 0 && c.want != "Show.S01E02" {
			t.Errorf("%s: trackers lost", c.uri)
		}
	}
}
