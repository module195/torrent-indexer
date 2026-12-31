package goscrape

import (
	"fmt"
	"testing"
	"time"
)

// The hosts come from scraped magnets: the cache of their addresses is bounded.
func TestTrackerAddrsAreBounded(t *testing.T) {
	trackerAddrs.Clear()
	trackerAddrsCount.Store(0)
	defer func() { trackerAddrs.Clear(); trackerAddrsCount.Store(0) }()
	size := func() (n int) {
		trackerAddrs.Range(func(_, _ any) bool { n++; return true })
		return n
	}
	for k := range 2*maxTrackerAddrs + 10 {
		expires := time.Now().Add(time.Hour)
		if k%2 == 0 {
			expires = time.Now().Add(-time.Second)
		}
		storeTrackerAddr(fmt.Sprintf("t%d.example:80", k), trackerAddr{addr: "x", expires: expires})
		storeTrackerAddr(fmt.Sprintf("t%d.example:80", k), trackerAddr{addr: "x", expires: expires}) // same key, not counted twice
		if n := size(); k%500 == 0 && n > maxTrackerAddrs+1 {
			t.Fatalf("%d addresses kept", n)
		}
	}
	if n := size(); n == 0 || n > maxTrackerAddrs+1 || int64(n) != trackerAddrsCount.Load() {
		t.Errorf("%d addresses kept, counter %d", n, trackerAddrsCount.Load())
	}
}
