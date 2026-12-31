package goscrape

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/monitoring"
	"github.com/module195/torrent-indexer/utils"
	"golang.org/x/sync/singleflight"
)

type peers struct {
	Seeders  int `json:"seed"`
	Leechers int `json:"leech"`
}

func getPeersFromCache(ctx context.Context, r *cache.Redis, infoHash string) (int, int, error) {
	// get peers and seeds from redis first
	peersCache, err := r.Get(ctx, cache.Key(cache.KindPeers, infoHash, infoHash))
	if err == nil {
		var peers peers
		err = json.Unmarshal(peersCache, &peers)
		if err != nil {
			return 0, 0, err
		}
		return peers.Leechers, peers.Seeders, nil
	}
	return 0, 0, err
}

func setPeersToCache(ctx context.Context, r *cache.Redis, infoHash string, peer, seed int) error {
	peers := peers{
		Seeders:  seed,
		Leechers: peer,
	}
	peersJSON, err := json.Marshal(peers)
	if err != nil {
		return err
	}
	err = r.SetWithExpiration(ctx, cache.Key(cache.KindPeers, infoHash, infoHash), peersJSON, peersTTL(seed))
	if err != nil {
		return err
	}
	return nil
}

// peersTTL is how long a scrape result stays cached. A 0 often only means the
// trackers that know the torrent answered after the scrape window while one
// that doesn't answered 0/0 at once; keeping that for a day buried new
// releases. Few seeders change fast too; many seeders are stable.
func peersTTL(seeders int) time.Duration {
	switch {
	case seeders <= 0:
		return noPeersTTL
	case seeders <= 10:
		return 2 * time.Hour
	default:
		return 12 * time.Hour
	}
}

// Phase 2 (opt-in) scrape limits. Zero/unset keeps the previous behaviour
// (every tracker, unbounded concurrency).
var (
	// maxAdditionalTrackers caps how many trackers from the dynamic/static
	// list are scraped (the list is ordered best-first). The magnet's own
	// trackers are always scraped (up to maxMagnetTrackers).
	maxAdditionalTrackers = envInt("TRACKER_SCRAPE_MAX_ADDITIONAL")
	// scrapeSem bounds concurrent UDP scrapes across all requests.
	scrapeSem = newSemaphore(envInt("TRACKER_SCRAPE_CONCURRENCY"))
)

// maxMagnetTrackers caps the magnet's own UDP trackers. A magnet posted to
// /indexers/manual can carry hundreds of tr= entries, and each one is a
// scrape (S-02, security audit 2026-11-09).
var maxMagnetTrackers = 20

// envInt is utils.EnvInt with 0 (no limit) for unset, invalid or negative.
func envInt(name string) int {
	return max(utils.EnvInt(name, 0), 0)
}

func newSemaphore(n int) chan struct{} {
	if n <= 0 {
		return nil
	}
	// makechan panics on a huge size; past 1M there is no limit in practice
	return make(chan struct{}, min(n, 1<<20))
}

// limitTrackers keeps the first n UDP trackers (only UDP can be scraped;
// others fail immediately anyway). n <= 0 returns the list unchanged.
func limitTrackers(list []string, n int) []string {
	if n <= 0 {
		return list
	}
	out := make([]string, 0, n)
	for _, t := range list {
		if strings.HasPrefix(t, "udp://") {
			out = append(out, t)
			if len(out) == n {
				break
			}
		}
	}
	return out
}

func GetLeechsAndSeeds(ctx context.Context, r *cache.Redis, m *monitoring.Metrics, infoHash string, trackers []string) (int, int, error) {
	leech, seed, err := getPeersFromCache(ctx, r, infoHash)
	if err != nil {
		if m != nil {
			m.CacheMisses.WithLabelValues("peers").Inc()
		}
		logging.Debug().Str("info_hash", infoHash).Msg("Unable to get peers from cache")
	} else {
		if m != nil {
			m.CacheHits.WithLabelValues("peers").Inc()
		}
		logging.Debug().Str("info_hash", infoHash).Int("leech", leech).Int("seed", seed).Msg("Retrieved peers from cache")
		return leech, seed, nil
	}

	// two indexers (or two queries of one multi) often bring the same magnet
	// at the same time; scrape it once and give both the answer
	// the shared scrape outlives a caller that gives up: it runs without
	// that caller's cancellation, so the others waiting on it still get the
	// answer and it still reaches the cache
	flightCtx := context.WithoutCancel(ctx)
	ch := peersFlight.DoChan(infoHash, func() (interface{}, error) {
		leech, seed, err := scrapePeers(flightCtx, r, infoHash, trackers)
		return peers{Leechers: leech, Seeders: seed}, err
	})
	var res singleflight.Result
	select {
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	case res = <-ch:
	}
	p, err := res.Val.(peers), res.Err
	if m != nil && m.PeerScrapes != nil {
		switch {
		case err != nil:
			m.PeerScrapes.WithLabelValues("failed").Inc()
		case p.Seeders > 0:
			m.PeerScrapes.WithLabelValues("seeders").Inc()
		default:
			m.PeerScrapes.WithLabelValues("no_seeders").Inc()
		}
	}
	return p.Leechers, p.Seeders, err
}

var peersFlight singleflight.Group

func scrapePeers(ctx context.Context, r *cache.Redis, infoHash string, trackers []string) (int, int, error) {
	var err error
	trackers = limitTrackers(utils.StableUniq(trackers), maxMagnetTrackers)
	additionalTrackers := limitTrackers(getAdditionalTrackers(ctx, r), maxAdditionalTrackers)
	allTrackers := make([]string, 0, len(trackers)+len(additionalTrackers))
	allTrackers = append(allTrackers, trackers...)
	allTrackers = append(allTrackers, additionalTrackers...)
	allTrackers = utils.StableUniq(allTrackers)

	// buffered so tracker goroutines never block after we stop listening
	var peerChan = make(chan peers, len(allTrackers))
	var errChan = make(chan error, len(allTrackers))

	for _, tracker := range allTrackers {
		go func(tracker string) {
			p, err := scrapeBatched(tracker, infoHash)
			if err != nil {
				errChan <- err
				return
			}
			peerChan <- p
		}(tracker)
	}

	// prefer the first non-zero response; the window covers the batch wait
	// plus the tracker's own timeout
	timeout := time.After(batchWindow + scrapeTimeout + 50*time.Millisecond)
	var fallbackPeer peers
	hasFallback := false
	responsesReceived := 0

	for responsesReceived < len(allTrackers) {
		select {
		case <-timeout:
			// Timeout reached, use fallback if available
			if hasFallback {
				err = setPeersToCache(ctx, r, infoHash, fallbackPeer.Leechers, fallbackPeer.Seeders)
				if err != nil {
					logging.Error().Err(err).Str("info_hash", infoHash).Msg("Failed to cache peer data")
				} else {
					logging.Debug().Str("info_hash", infoHash).Int("leech", fallbackPeer.Leechers).Int("seed", fallbackPeer.Seeders).Msg("Retrieved peers from tracker (fallback)")
				}
				return fallbackPeer.Leechers, fallbackPeer.Seeders, nil
			}
			cacheNoPeers(ctx, r, infoHash)
			return 0, 0, fmt.Errorf("unable to get peers from trackers for infohash: %s (timeout)", infoHash)
		case <-errChan:
			responsesReceived++
		case peer := <-peerChan:
			responsesReceived++
			// Store the first response as fallback
			if !hasFallback {
				fallbackPeer = peer
				hasFallback = true
			}
			// If we get a non-zero response, return immediately
			if peer.Seeders > 0 {
				err = setPeersToCache(ctx, r, infoHash, peer.Leechers, peer.Seeders)
				if err != nil {
					logging.Error().Err(err).Str("info_hash", infoHash).Msg("Failed to cache peer data")
				} else {
					logging.Debug().Str("info_hash", infoHash).Int("leech", peer.Leechers).Int("seed", peer.Seeders).Msg("Retrieved peers from tracker")
				}
				return peer.Leechers, peer.Seeders, nil
			} else if peer.Leechers > 0 {
				fallbackPeer = peer
			}
		}
	}

	// All trackers responded but none had non-zero peers, use fallback if available
	if hasFallback {
		err = setPeersToCache(ctx, r, infoHash, fallbackPeer.Leechers, fallbackPeer.Seeders)
		if err != nil {
			logging.Error().Err(err).Str("info_hash", infoHash).Msg("Failed to cache peer data")
		}
		return fallbackPeer.Leechers, fallbackPeer.Seeders, nil
	}

	cacheNoPeers(ctx, r, infoHash)
	return 0, 0, fmt.Errorf("unable to get peers from trackers for infohash: %s", infoHash)
}

// noPeersTTL keeps a failed scrape as 0/0 for a while, so the next search for
// the same title doesn't scrape every tracker again for a torrent nobody answers for.
const noPeersTTL = 15 * time.Minute

func cacheNoPeers(ctx context.Context, r *cache.Redis, infoHash string) {
	peersJSON, err := json.Marshal(peers{})
	if err != nil {
		return
	}
	if err := r.SetWithExpiration(ctx, cache.Key(cache.KindPeers, infoHash, infoHash), peersJSON, noPeersTTL); err != nil {
		logging.Debug().Err(err).Str("info_hash", infoHash).Msg("Failed to cache empty peer data")
	}
}
