package handler

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// phaseMeter times the steps of one indexer run. The handler goes through
// three phases that add up to its whole time: listing (search page read),
// pages (results built: title pages, IMDb and seeders, in the order the site
// needs) and post (post-processors and JSON). It also keeps the slowest title
// page, IMDb lookup and seeders query, which run at once inside pages.
//
// ResponseCache.Wrap puts one in the request's context. Every method works on
// a nil meter (a run outside Wrap) and from several goroutines.
type phaseMeter struct {
	start time.Time

	mu             sync.Mutex
	listing, pages time.Time // when each phase ended; zero: not marked
	slowest        map[string]time.Duration
}

// Steps measured by their slowest run.
const (
	stepPage  = "page_max"
	stepIMDb  = "imdb_max"
	stepPeers = "peers_max"
)

type phaseMeterKey struct{}

func withPhaseMeter(ctx context.Context) (context.Context, *phaseMeter) {
	m := &phaseMeter{start: time.Now(), slowest: map[string]time.Duration{}}
	return context.WithValue(ctx, phaseMeterKey{}, m), m
}

func phaseMeterFrom(ctx context.Context) *phaseMeter {
	m, _ := ctx.Value(phaseMeterKey{}).(*phaseMeter)
	return m
}

// listingDone marks the end of the listing phase.
func (m *phaseMeter) listingDone() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listing = time.Now()
}

// pagesDone marks the end of the pages phase.
func (m *phaseMeter) pagesDone() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pages = time.Now()
}

// time starts timing one run of step; the function it returns ends it.
func (m *phaseMeter) time(step string) (done func()) {
	if m == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		took := time.Since(start)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.slowest[step] = max(m.slowest[step], took)
	}
}

// serverTiming is the Server-Timing header of a run that ends now, "" when the
// handler marked no phase. A run that stopped before the end of a phase (the
// site changed) has the rest of its time in that phase.
func (m *phaseMeter) serverTiming() string {
	end := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listing.IsZero() && m.pages.IsZero() {
		return ""
	}
	listing, pages := m.listing, m.pages
	if listing.IsZero() {
		listing = m.start
	}
	if pages.IsZero() {
		pages = end
	}
	var b strings.Builder
	add := func(name string, d time.Duration) {
		if b.Len() > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s;dur=%d", name, d.Milliseconds())
	}
	add("listing", listing.Sub(m.start))
	add("pages", pages.Sub(listing))
	add("post", end.Sub(pages))
	for _, step := range []string{stepPage, stepIMDb, stepPeers} {
		add(step, m.slowest[step])
	}
	return b.String()
}

// parseServerTiming reads what serverTiming wrote; nil for an empty header.
func parseServerTiming(header string) map[string]int64 {
	var phases map[string]int64
	for _, part := range strings.Split(header, ",") {
		name, dur, ok := strings.Cut(strings.TrimSpace(part), ";dur=")
		ms, err := strconv.ParseInt(dur, 10, 64)
		if !ok || err != nil {
			continue
		}
		if phases == nil {
			phases = map[string]int64{}
		}
		phases[name] = ms
	}
	return phases
}
