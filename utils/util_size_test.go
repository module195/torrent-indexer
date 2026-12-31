package utils

import "testing"

func TestParseSizeAnyCase(t *testing.T) {
	for in, want := range map[string]int64{"5 GB": 5 << 30, "5 gB": 5 << 30, "700 kB": 700 << 10, "1,5 mB": 3 << 19, "2 tB": 2 << 40, "x": 0} {
		if got := ParseSize(in); got != want {
			t.Errorf("ParseSize(%q) = %d, want %d", in, got, want)
		}
	}
}
