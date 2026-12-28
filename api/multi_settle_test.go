package handler

import (
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/module195/torrent-indexer/schema"
)

// fakeSite is one indexer of a settle_ms test: it answers after a while, with
// one torrent or none.
type fakeSite struct {
	name  string
	after time.Duration
	empty bool
}

// hangs is the after of a site that only ends once the response went out.
const hangs = time.Duration(-1)

// The clock is the fake one of synctest, so the times are exact.
func Test_multiHandlerSettle(t *testing.T) {
	const (
		ms       = time.Millisecond
		settle   = "&settle_ms=1000&deadline_ms=5000"
		a, b, c  = "bludv_ru", "rede_torrent", "starck-filmes"
		second   = "torrentfilmeshds"
		deadline = 5 * time.Second
	)
	for _, tc := range []struct {
		name   string
		params string // default: settle
		sites  []fakeSite
		took   time.Duration
		count  int
		states string // of each site, in order
	}{
		{"one site hangs", "", []fakeSite{{a, 100 * ms, false}, {b, 200 * ms, false}, {c, hangs, false}}, time.Second, 2, "ok ok background/settle"},
		{"everything in time", "", []fakeSite{{a, 10 * ms, false}, {b, 800 * ms, false}}, 800 * ms, 2, "ok ok"},
		{"two missing, then one", "", []fakeSite{{a, 100 * ms, false}, {b, 1500 * ms, false}, {c, hangs, false}}, 1500 * ms, 2, "ok ok background/settle"},
		{"waits for the first torrent", "", []fakeSite{{a, 100 * ms, true}, {b, 1200 * ms, false}, {c, hangs, false}}, 1200 * ms, 1, "ok ok background/settle"},
		{"nothing found", "", []fakeSite{{a, 100 * ms, true}, {c, hangs, false}}, deadline, 0, "ok timeout"},
		{"two sites hang", "", []fakeSite{{a, 100 * ms, false}, {b, hangs, false}, {c, hangs, false}}, deadline, 1, "ok timeout timeout"},
		{"torrent of a secondary", "", []fakeSite{{second, 100 * ms, false}, {a, 200 * ms, true}, {c, hangs, false}}, time.Second, 1, "ok ok background/settle"},
		{"secondary still running", "", []fakeSite{{a, 100 * ms, false}, {second, hangs, false}, {c, hangs, false}}, time.Second, 1, "ok background background/settle"},
		{"no settle_ms", "&deadline_ms=5000", []fakeSite{{a, 100 * ms, false}, {c, hangs, false}}, deadline, 1, "ok timeout"},
		{"settle_ms at the deadline", "&settle_ms=5000&deadline_ms=5000", []fakeSite{{a, 100 * ms, false}, {c, hangs, false}}, deadline, 1, "ok timeout"},
		{"invalid settle_ms", "&settle_ms=-1&deadline_ms=5000", []fakeSite{{a, 100 * ms, false}, {c, hangs, false}}, deadline, 1, "ok timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var ended atomic.Int32
				answered := make(chan struct{})
				routes := map[string]http.HandlerFunc{}
				var names []string
				for i, s := range tc.sites {
					names = append(names, s.name)
					routes[s.name] = func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Query().Has("settle_ms") {
							t.Error("settle_ms passed on to the indexer")
						}
						if s.after == hangs {
							<-answered
						} else {
							time.Sleep(s.after)
						}
						if s.empty {
							fakeIndexer()(w, r)
						} else {
							fakeIndexer(schema.IndexedTorrent{Title: s.name, InfoHash: strconv.Itoa(i)})(w, r)
						}
						ended.Add(1)
					}
				}
				params := tc.params
				if params == "" {
					params = settle
				}
				start := time.Now()
				_, p := runMulti(t, NewMultiHandler(routes), "/indexers/multi?q=x&indexers="+strings.Join(names, ",")+params)
				if took := time.Since(start); took != tc.took {
					t.Errorf("answered in %v, want %v", took, tc.took)
				}
				var states []string
				for _, call := range p.Calls {
					state := call.State
					if call.Reason != "" {
						state += "/" + call.Reason
					}
					states = append(states, state)
					if call.State == "background" && call.DurationMs != tc.took.Milliseconds() {
						t.Errorf("%s: duration_ms = %d, want %d", call.Indexer, call.DurationMs, tc.took.Milliseconds())
					}
				}
				if got := strings.Join(states, " "); got != tc.states {
					t.Errorf("states = %q, want %q", got, tc.states)
				}
				if partial := strings.Contains(tc.states, "settle") || strings.Contains(tc.states, "timeout"); p.Partial != partial || p.Count != tc.count {
					t.Errorf("partial = %v, count = %d; want %v, %d", p.Partial, p.Count, partial, tc.count)
				}

				// what was left out still runs to its end
				close(answered)
				synctest.Wait()
				if n := int(ended.Load()); n != len(tc.sites) {
					t.Errorf("%d calls ended, want %d", n, len(tc.sites))
				}
			})
		})
	}
}

// Several queries of the one missing site are cut together; the one still
// queued only runs afterwards with the response cache on.
func Test_multiHandlerSettleQueuedCalls(t *testing.T) {
	for _, warm := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var ran atomic.Int32
			answered := make(chan struct{})
			h := NewMultiHandler(map[string]http.HandlerFunc{
				"bludv_ru": fakeIndexer(schema.IndexedTorrent{Title: "A", InfoHash: "aaaa"}),
				"rede_torrent": func(w http.ResponseWriter, r *http.Request) {
					ran.Add(1)
					<-answered
					fakeIndexer()(w, r)
				},
			})
			h.WarmCache = warm
			target := "/indexers/multi?indexers=bludv_ru,rede_torrent&settle_ms=1000&deadline_ms=5000"
			for i := range multiPerIndexer + 1 {
				target += "&q=t" + strconv.Itoa(i)
			}
			start := time.Now()
			_, p := runMulti(t, h, target)
			if took := time.Since(start); took != time.Second || !p.Partial {
				t.Errorf("warm=%v: answered in %v, partial %v", warm, took, p.Partial)
			}
			for _, c := range p.Calls {
				if c.Indexer == "rede_torrent" && (c.State != "background" || c.Reason != "settle") {
					t.Errorf("warm=%v: %+v", warm, c)
				}
			}
			if last := p.Calls[len(p.Calls)-1]; last.DurationMs != 0 {
				t.Errorf("warm=%v: a queued call has duration %d", warm, last.DurationMs)
			}
			close(answered)
			synctest.Wait()
			want := int32(multiPerIndexer)
			if warm {
				want++
			}
			if got := ran.Load(); got != want {
				t.Errorf("warm=%v: %d calls ran, want %d", warm, got, want)
			}
		})
	}
}
