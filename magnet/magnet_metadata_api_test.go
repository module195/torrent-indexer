package magnet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/module195/torrent-indexer/cache"
)

func magnetOf(n int) (hash, uri string) {
	hash = fmt.Sprintf("%040x", n)
	return hash, "magnet:?xt=urn:btih:" + hash
}

func newTestClient(t *testing.T, h http.HandlerFunc, timeout time.Duration) *MetadataClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, timeout, cache.NewRedis())
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (c *MetadataClient) idle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.workers == 0 && len(c.queue) == 0 && len(c.queued) == 0
}

// The position in files[] is the file's index in the torrent (guindex sends
// it as fileIdx), and the API sorts the files by size.
func TestNormalizeFilesRestoresTorrentOrder(t *testing.T) {
	m := &MetadataResponse{Name: "Pack", Size: 111, Files: []TorrentFile{
		{Path: "E02.mkv", Size: 60, Offset: 10},
		{Path: "E03.mkv", Size: 41, Offset: 70},
		{Path: "E01.mkv", Size: 10, Offset: 0},
		{Path: "vazio.txt", Size: 0, Offset: 10},
	}}
	normalizeFiles(m)
	var got []string
	for _, f := range m.Files {
		got = append(got, f.Path)
	}
	if s := strings.Join(got, " "); s != "E01.mkv vazio.txt E02.mkv E03.mkv" {
		t.Errorf("order = %s", s)
	}

	single := &MetadataResponse{Name: "Filme.mkv", Size: 7}
	normalizeFiles(single)
	if len(single.Files) != 1 || single.Files[0].Path != "Filme.mkv" || single.Files[0].Size != 7 {
		t.Errorf("single file = %+v", single.Files)
	}
}

func TestEnqueueFetchesOnceInBackground(t *testing.T) {
	release := make(chan struct{})
	var calls, running, peak atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		n := running.Add(1)
		defer running.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		<-release
		_ = json.NewEncoder(w).Encode(MetadataResponse{Name: "x", Size: 5})
	}, 0)
	var fetched atomic.Int32
	c.OnFetched = func(m *MetadataResponse) {
		if len(m.InfoHash) == 40 {
			fetched.Add(1)
		}
	}
	const magnets = 20
	start := time.Now()
	for range 3 {
		for n := range magnets {
			c.Enqueue(magnetOf(n + 1))
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Enqueue waited %v for the API", d)
	}
	waitFor(t, "every worker busy", func() bool { return int(running.Load()) == maxMetadataWorkers })
	close(release)
	waitFor(t, "the queue to empty", c.idle)
	if calls.Load() != magnets || fetched.Load() != magnets {
		t.Errorf("%d calls, %d fetched; want %d of each", calls.Load(), fetched.Load(), magnets)
	}
	if int(peak.Load()) > maxMetadataWorkers {
		t.Errorf("%d lookups at once, limit is %d", peak.Load(), maxMetadataWorkers)
	}
}

func TestQueueIsBounded(t *testing.T) {
	release := make(chan struct{})
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusGatewayTimeout)
	}, 0)
	for n := range maxMetadataQueue + 500 {
		c.Enqueue(magnetOf(n + 1))
	}
	c.mu.Lock()
	n := len(c.queue)
	// nothing left for the workers once released
	for _, q := range c.queue {
		delete(c.queued, q.hash)
	}
	c.queue = nil
	c.mu.Unlock()
	if n > maxMetadataQueue {
		t.Errorf("queue has %d magnets, limit is %d", n, maxMetadataQueue)
	}
	close(release)
	waitFor(t, "the workers to stop", c.idle)
}

// A magnet without an answer waits an hour; an API that is down, a minute.
func TestFailureIsRemembered(t *testing.T) {
	var calls atomic.Int32
	missing := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusGatewayTimeout)
	}, 0)
	slow := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}, 50*time.Millisecond)
	down := NewClient("http://127.0.0.1:1", 0, cache.NewRedis())

	hash, uri := magnetOf(1)
	for name, tt := range map[string]struct {
		c    *MetadataClient
		want time.Duration
	}{
		"API without an answer": {missing, metadataRetryMissing},
		"API too slow":          {slow, metadataRetryMissing},
		"API down":              {down, metadataRetryDown},
	} {
		tt.c.Enqueue(hash, uri)
		waitFor(t, name, tt.c.idle)
		tt.c.mu.Lock()
		left := time.Until(tt.c.retryAt[hash])
		tt.c.mu.Unlock()
		if left > tt.want || left < tt.want-30*time.Second {
			t.Errorf("%s: retry in %v, want about %v", name, left, tt.want)
		}
	}
	missing.Enqueue(hash, uri)
	if !missing.idle() || calls.Load() != 1 {
		t.Errorf("asked %d times for a magnet that just failed", calls.Load())
	}
}

func TestDisabledClientDoesNothing(t *testing.T) {
	var c *MetadataClient
	hash, uri := magnetOf(1)
	c.Enqueue(hash, uri)
	if got := c.Lookup(context.Background(), []string{hash}); got != nil {
		t.Errorf("Lookup = %v", got)
	}
}
