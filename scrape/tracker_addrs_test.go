package goscrape

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/module195/torrent-indexer/cache"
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

func Test_BestTrackersFallsBackToStaticWithoutBlocking(t *testing.T) {
	resetTrackersMem(t)
	got := BestTrackers(nil, 3)
	if len(got) != 3 {
		t.Fatalf("got %v, want 3 trackers", got)
	}
	for _, tr := range got {
		if !strings.HasPrefix(tr, "udp://") && !strings.HasPrefix(tr, "http") {
			t.Fatalf("unexpected tracker %q", tr)
		}
	}
}

// With the static list pinned nothing downloads the dynamic one, even with a
// Redis at hand.
func TestUseStaticTrackersNeverDownloads(t *testing.T) {
	resetTrackersMem(t)
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = w.Write([]byte("udp://other.example:80/announce\n"))
	}))
	defer srv.Close()
	old := trackersListURLs
	trackersListURLs = []string{srv.URL}
	defer func() { trackersListURLs = old }()

	UseStaticTrackers()
	r := cache.NewRedis()
	got := BestTrackers(r, 2)
	getAdditionalTrackers(context.Background(), r)
	for trackersRefreshing.Load() {
		time.Sleep(time.Millisecond)
	}
	if n := downloads.Load(); n != 0 || len(got) != 2 || got[0] != staticAdditionalTrackers[0] {
		t.Errorf("%d downloads, trackers %v", n, got)
	}
}
