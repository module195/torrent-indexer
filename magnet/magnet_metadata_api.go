package magnet

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/module195/torrent-indexer/cache"
	"github.com/module195/torrent-indexer/logging"
	"github.com/module195/torrent-indexer/utils"
)

type MetadataRequest struct {
	MagnetURI string `json:"magnet_uri"`
}

type TorrentFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Offset int64  `json:"offset"`
}

type MetadataResponse struct {
	InfoHash    string        `json:"info_hash"`
	Name        string        `json:"name"`
	Size        int64         `json:"size"`
	Files       []TorrentFile `json:"files"`
	CreatedBy   string        `json:"created_by"`
	CreatedAt   time.Time     `json:"created_at"`
	Comment     string        `json:"comment"`
	Trackers    []string      `json:"trackers"`
	DownloadURL string        `json:"download_url"`
}

// MetadataClient reads torrent metadata (size, files) from a Magnet Metadata
// API, which gets it from the BitTorrent network. That takes seconds, or never
// ends for a magnet nobody shares, so a search only reads what is already
// known (Lookup) and leaves the rest to the background (Enqueue).
type MetadataClient struct {
	baseURL    string
	httpClient *http.Client
	c          *cache.Redis

	// OnFetched, when set, receives each metadata fetched in the background.
	// Set it before the first Enqueue.
	OnFetched func(m *MetadataResponse)

	mu      sync.Mutex
	queue   []queuedMagnet
	queued  map[string]bool      // in queue or being fetched
	retryAt map[string]time.Time // failed, not to be tried before this
	workers int
}

type queuedMagnet struct {
	hash string
	uri  string
}

const (
	// maxMetadataBody bounds the Magnet Metadata API response.
	maxMetadataBody = 1 << 20
	// metadataTTL: metadata never changes for an info hash, this only bounds
	// what Redis holds.
	metadataTTL = 7 * 24 * time.Hour
	// maxMetadataQueue bounds the magnets waiting; past it new ones are
	// dropped, and come back with the next search that lists them.
	maxMetadataQueue = 1000
	// metadataRetryMissing is the wait before asking again for a magnet the
	// network didn't answer for. The API keeps retrying on its own meanwhile.
	metadataRetryMissing = time.Hour
	// metadataRetryDown is the wait when the API itself can't be reached.
	metadataRetryDown = time.Minute
	// maxMetadataFailures bounds the failures remembered.
	maxMetadataFailures = 10000
	// defaultMetadataTimeout is above the 45 s the API gives each magnet.
	defaultMetadataTimeout = 50 * time.Second
)

// maxMetadataWorkers is how many magnets are fetched at once.
var maxMetadataWorkers = max(utils.EnvInt("MAGNET_METADATA_API_CONCURRENCY", 8), 1)

// NewClient returns a client for the API at baseURL. A timeout of 0 uses the
// default.
func NewClient(baseURL string, timeout time.Duration, c *cache.Redis) *MetadataClient {
	if timeout <= 0 {
		timeout = defaultMetadataTimeout
	}
	return &MetadataClient{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				MaxIdleConns:      100,
				IdleConnTimeout:   30 * time.Second,
				ForceAttemptHTTP2: true,
			},
		},
		c:       c,
		queued:  map[string]bool{},
		retryAt: map[string]time.Time{},
	}
}

func (c *MetadataClient) IsEnabled() bool {
	return c != nil && c.baseURL != ""
}

// metadataKey is not "metadata:<hash>": the API stores its own copy under that
// key, with the files in another order, and may share this Redis.
func metadataKey(hash string) string { return "magnet_metadata:" + hash }

// Lookup returns the metadata already stored for the info hashes (hex), keyed
// by hash. It never goes to the API.
func (c *MetadataClient) Lookup(ctx context.Context, hashes []string) map[string]*MetadataResponse {
	if !c.IsEnabled() || len(hashes) == 0 {
		return nil
	}
	keys := make([]string, len(hashes))
	for i, h := range hashes {
		keys[i] = metadataKey(h)
	}
	values, err := c.c.MGet(ctx, keys...)
	if err != nil {
		logging.Debug().Err(err).Msg("Failed to read stored magnet metadata")
		return nil
	}
	found := make(map[string]*MetadataResponse, len(hashes))
	for i, v := range values {
		var m MetadataResponse
		if v != nil && json.Unmarshal(v, &m) == nil {
			found[hashes[i]] = &m
		}
	}
	return found
}

// Enqueue asks for the metadata of a magnet in the background and returns at
// once. A magnet already queued, or that failed a short while ago, is ignored.
func (c *MetadataClient) Enqueue(hash, magnetURI string) {
	if !c.IsEnabled() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.queued[hash] || len(c.queue) >= maxMetadataQueue || time.Now().Before(c.retryAt[hash]) {
		return
	}
	c.queued[hash] = true
	c.queue = append(c.queue, queuedMagnet{hash: hash, uri: magnetURI})
	if c.workers < maxMetadataWorkers {
		c.workers++
		go c.work()
	}
}

// work fetches queued magnets until there are none left.
func (c *MetadataClient) work() {
	for {
		c.mu.Lock()
		if len(c.queue) == 0 {
			c.workers--
			c.mu.Unlock()
			return
		}
		next := c.queue[0]
		c.queue = c.queue[1:]
		c.mu.Unlock()

		err := c.fetchQueued(next)

		c.mu.Lock()
		delete(c.queued, next.hash)
		if err != nil {
			c.rememberFailure(next.hash, err)
		} else {
			delete(c.retryAt, next.hash)
		}
		c.mu.Unlock()
	}
}

func (c *MetadataClient) fetchQueued(next queuedMagnet) (err error) {
	// a panic here would end the process, not one request
	defer utils.RecoverAsError(&err, "magnet metadata")
	m, err := c.fetch(context.Background(), next)
	if err != nil {
		logging.Debug().Err(err).Str("info_hash", next.hash).Msg("Magnet metadata unavailable")
		return err
	}
	if c.OnFetched != nil {
		c.OnFetched(m)
	}
	return nil
}

// errMetadataMissing marks an answer (or a timeout) of a working API that has
// no metadata for the magnet, as opposed to an API that can't be reached.
var errMetadataMissing = errors.New("no metadata for this magnet")

// rememberFailure holds c.mu.
func (c *MetadataClient) rememberFailure(hash string, err error) {
	now := time.Now()
	if len(c.retryAt) >= maxMetadataFailures {
		for h, t := range c.retryAt {
			if now.After(t) {
				delete(c.retryAt, h)
			}
		}
		if len(c.retryAt) >= maxMetadataFailures {
			clear(c.retryAt)
		}
	}
	wait := metadataRetryDown
	if errors.Is(err, errMetadataMissing) {
		wait = metadataRetryMissing
	}
	c.retryAt[hash] = now.Add(wait)
}

func (c *MetadataClient) fetch(ctx context.Context, q queuedMagnet) (*MetadataResponse, error) {
	body, err := json.Marshal(MetadataRequest{MagnetURI: q.uri})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/metadata", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if os.IsTimeout(err) {
			return nil, fmt.Errorf("%w: %v", errMetadataMissing, err)
		}
		return nil, fmt.Errorf("failed to send POST request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: API responded with status %s", errMetadataMissing, resp.Status)
	}

	var m MetadataResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetadataBody)).Decode(&m); err != nil {
		return nil, fmt.Errorf("%w: failed to decode response: %v", errMetadataMissing, err)
	}
	if m.Size <= 0 {
		return nil, fmt.Errorf("%w: empty metadata", errMetadataMissing)
	}
	m.InfoHash = q.hash
	normalizeFiles(&m)

	data, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal metadata: %w", err)
	}
	if err := c.c.SetWithExpiration(ctx, metadataKey(q.hash), data, metadataTTL); err != nil {
		logging.Warn().Err(err).Str("info_hash", q.hash).Msg("Failed to store magnet metadata")
	}
	return &m, nil
}

// normalizeFiles puts the files in the order of the torrent. A client takes
// the position in the list as the file's index inside the torrent, and the
// API may sort them by size; the offsets tell the real order. A single-file
// torrent may come without a list: it is its own only file.
func normalizeFiles(m *MetadataResponse) {
	if len(m.Files) == 0 && m.Name != "" {
		m.Files = []TorrentFile{{Path: m.Name, Size: m.Size}}
	}
	slices.SortStableFunc(m.Files, func(a, b TorrentFile) int {
		// an empty file has the same offset as the one after it
		return cmp.Or(cmp.Compare(a.Offset, b.Offset), cmp.Compare(a.Size, b.Size))
	})
}
