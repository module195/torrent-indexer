package goscrape

/*
	This library partially implement BEP-0015.
	See http://www.bittorrent.org/beps/bep_0015.html
*/

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/rand"
	"net"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/module195/torrent-indexer/netguard"
)

const (
	pid            uint64 = 0x41727101980 // protocol id magic constant
	actionConnect  uint32 = 0
	actionAnnounce uint32 = 1
	actionScrap    uint32 = 2
	actionError    uint32 = 3
	defaultTimeout        = time.Second * 15
)

var (
	// ErrUnsupportedScheme is returned if the URL scheme is unsupported
	ErrUnsupportedScheme = errors.New("unsupported scrape scheme")
	// ErrTooManyInfohash is returned if more than 74 infohash are given
	ErrTooManyInfohash = errors.New("cannot lookup more than 74 infohash at once")
	// ErrRequest is returned if a write was not done completely
	ErrRequest = errors.New("udp packet was not entirely written")
	// ErrResponse is returned if the tracker sent an invalid response
	ErrResponse = errors.New("invalid response received from tracker")
	// ErrInvalidAction is returned if the tracker answered with an invalid action
	ErrInvalidAction = errors.New("invalid action")
	// ErrInvalidTransactionID is returned if the tracker answered with an invalid transaction id
	ErrInvalidTransactionID = errors.New("invalid transaction id received")
	// ErrRemote is returned if a remote error occured
	ErrRemote = errors.New("service unavailable")
	// ErrRetryLimit is returned when the maximum number of retries is exceeded
	ErrRetryLimit = errors.New("maximum number of retries exceeded")

	// ErrInternalTracker is returned for a tracker on a loopback, private,
	// link-local, multicast or unspecified address. Tracker URLs come from
	// magnets that third parties submit (POST /indexers/manual) and from scraped
	// sites, so they must not reach the server's own network.
	ErrInternalTracker = errors.New("tracker resolves to an internal address")
)

// ScrapeResult represents one result returned by the Scrape method
type ScrapeResult struct {
	Infohash  []byte
	Seeders   uint32
	Leechers  uint32
	Completed uint32
}

// TorrentScrape represents the internal structure of goscrape
type Goscrape struct {
	sync.Mutex
	url          string
	conn         net.Conn
	connectionID uint64
	session      time.Time
	retries      int
	timeout      time.Duration
}

// New creates a new instance of goscrape for the given torrent tracker
func New(rawurl string) (*Goscrape, error) {
	u, err := url.Parse(rawurl)
	if err != nil {
		return nil, err
	}

	if u.Scheme != "udp" {
		return nil, ErrUnsupportedScheme
	}

	return &Goscrape{
		url:     u.Host,
		retries: 3,
		timeout: defaultTimeout,
	}, nil
}

// SetRetryLimit sets the maximum number of attempts to do before giving up
func (g *Goscrape) SetRetryLimit(retries int) {
	g.retries = retries
}

// SetTimeout configure the time to wait for a tracker to answer a query
func (g *Goscrape) SetTimeout(timeout time.Duration) {
	g.timeout = timeout
}

func (g *Goscrape) transactionID() uint32 {
	return uint32(rand.Int31())
}

func (g *Goscrape) connect() (net.Conn, uint64, error) {
	var err error

	g.Lock()
	defer g.Unlock()

	if time.Since(g.session) > time.Minute {
		tid := g.transactionID()

		// Prepare our outgoing UDP packet
		buf := make([]byte, 16)
		binary.BigEndian.PutUint64(buf[0:], pid)  // magic constant
		binary.BigEndian.PutUint32(buf[8:], 0)    // action connect
		binary.BigEndian.PutUint32(buf[12:], tid) // transaction id

		var addr string
		addr, err = resolveTracker(g.url, g.timeout)
		if err != nil {
			return nil, 0, err
		}
		g.conn, err = net.DialTimeout("udp", addr, g.timeout)
		if err != nil {
			return nil, 0, err
		}

		var n, retries int

		for {
			retries++

			if err = g.conn.SetWriteDeadline(time.Now().Add(g.timeout)); err != nil {
				return nil, 0, err
			}

			n, err = g.conn.Write(buf)
			if err != nil {
				return nil, 0, err
			}
			if n != len(buf) {
				return nil, 0, ErrRequest
			}

			if err = g.conn.SetReadDeadline(time.Now().Add(g.timeout)); err != nil {
				return nil, 0, err
			}

			// Reuse our buffer to read the response
			n, err = g.conn.Read(buf)
			if err, ok := err.(net.Error); ok && err.Timeout() {
				if retries > g.retries {
					return nil, 0, ErrRetryLimit
				}
				continue
			} else if err != nil {
				return nil, 0, err
			}
			break
		}

		if n != len(buf) {
			return nil, 0, ErrResponse
		}

		if action := binary.BigEndian.Uint32(buf[0:]); action != actionConnect {
			return nil, 0, ErrInvalidAction
		}
		if got := binary.BigEndian.Uint32(buf[4:]); got != tid {
			return nil, 0, ErrInvalidTransactionID
		}

		g.connectionID = binary.BigEndian.Uint64(buf[8:])
		g.session = time.Now()
	}
	return g.conn, g.connectionID, nil
}

// Tracker host names are resolved once and kept for a while: every scrape
// used to do its own DNS lookup, and a search with many magnets sent hundreds
// of lookups at once, enough to make the resolver time out for other names
// (the log showed "lookup redis: i/o timeout").
const (
	trackerAddrTTL     = 30 * time.Minute
	trackerAddrFailTTL = 10 * time.Minute
)

type trackerAddr struct {
	addr    string
	err     error
	expires time.Time
}

var trackerAddrs sync.Map // "host:port" -> trackerAddr

// allowPrivateTrackers (TRACKER_SCRAPE_ALLOW_PRIVATE=true) turns off the
// internal-address check, for a tracker on the same LAN. Atomic because
// scrape goroutines can outlive the request that started them.
var allowPrivateTrackers atomic.Bool

func init() {
	allowPrivateTrackers.Store(os.Getenv("TRACKER_SCRAPE_ALLOW_PRIVATE") == "true")
}

func internalIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	return !ok || !netguard.IsPublic(addr)
}

// maxTrackerAddrs bounds trackerAddrs: the host comes from the magnets of the
// scraped pages, so nothing else limits how many different ones appear.
const maxTrackerAddrs = 5000

var trackerAddrsCount atomic.Int64

func storeTrackerAddr(hostport string, a trackerAddr) {
	if _, known := trackerAddrs.Swap(hostport, a); known || trackerAddrsCount.Add(1) <= maxTrackerAddrs {
		return
	}
	// drops the expired ones, or everything when all are still valid: it is a
	// cache, and the next scrape resolves again
	now := time.Now()
	var expired []any
	trackerAddrs.Range(func(k, v any) bool {
		if now.After(v.(trackerAddr).expires) {
			expired = append(expired, k)
		}
		return true
	})
	if len(expired) == 0 {
		trackerAddrs.Clear()
		trackerAddrsCount.Store(0)
		return
	}
	for _, k := range expired {
		if _, loaded := trackerAddrs.LoadAndDelete(k); loaded {
			trackerAddrsCount.Add(-1)
		}
	}
}

func resolveTracker(hostport string, timeout time.Duration) (string, error) {
	if v, ok := trackerAddrs.Load(hostport); ok {
		if a := v.(trackerAddr); time.Now().Before(a.expires) {
			return a.addr, a.err
		}
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", err
	}
	if ip := net.ParseIP(host); ip != nil {
		if !allowPrivateTrackers.Load() && internalIP(ip) {
			return "", ErrInternalTracker
		}
		return hostport, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err == nil && len(ips) == 0 {
		err = errors.New("no IPv4 address")
	}
	if err != nil {
		var dnsErr *net.DNSError
		// a lookup that only timed out says nothing about the tracker, so it isn't kept
		if !errors.As(err, &dnsErr) || !dnsErr.IsTimeout {
			storeTrackerAddr(hostport, trackerAddr{err: err, expires: time.Now().Add(trackerAddrFailTTL)})
		}
		return "", err
	}
	var ip net.IP
	for _, cand := range ips {
		if allowPrivateTrackers.Load() || !internalIP(cand) {
			ip = cand
			break
		}
	}
	if ip == nil {
		storeTrackerAddr(hostport, trackerAddr{err: ErrInternalTracker, expires: time.Now().Add(trackerAddrFailTTL)})
		return "", ErrInternalTracker
	}
	addr := net.JoinHostPort(ip.String(), port)
	storeTrackerAddr(hostport, trackerAddr{addr: addr, expires: time.Now().Add(trackerAddrTTL)})
	return addr, nil
}

// Scrape will scrape the given list of infohash and return a ScrapeResult struct
func (g *Goscrape) Scrape(infohash ...[]byte) ([]*ScrapeResult, error) {

	if len(infohash) > 74 {
		return nil, ErrTooManyInfohash
	}

	conn, connectionid, err := g.connect()
	if err != nil {
		return nil, err
	}

	tid := g.transactionID()

	// Prepare our outgoing UDP packet
	buf := make([]byte, 16+(len(infohash)*20))
	binary.BigEndian.PutUint64(buf[0:], connectionid) // connection id
	binary.BigEndian.PutUint32(buf[8:], 2)            // action scrape
	binary.BigEndian.PutUint32(buf[12:], tid)         // transaction id

	// Pack all the infohash together
	src := bytes.Join(infohash, []byte(""))

	// Create our temporary hex-decoded buffer
	dst := make([]byte, hex.DecodedLen(len(src)))

	_, err = hex.Decode(dst, src)
	if err != nil {
		return nil, err
	}

	// Copy the binary representation of the infohash
	// to the packet buffer
	copy(buf[16:], dst)

	response := make([]byte, 8+(12*len(infohash)))

	var n, retries int
	for {
		retries++

		if err = conn.SetWriteDeadline(time.Now().Add(g.timeout)); err != nil {
			return nil, err
		}

		n, err = conn.Write(buf)
		if err != nil {
			return nil, err
		}

		if n != len(buf) {
			return nil, ErrRequest
		}

		if err = conn.SetReadDeadline(time.Now().Add(g.timeout)); err != nil {
			return nil, err
		}

		n, err = conn.Read(response)
		if err, ok := err.(net.Error); ok && err.Timeout() {
			if retries > g.retries {
				return nil, ErrRetryLimit
			}
			continue
		} else if err != nil {
			return nil, err
		}
		break
	}

	// Check expected packet size
	if n < 8+(12*len(infohash)) {
		return nil, ErrResponse
	}

	action := binary.BigEndian.Uint32(response[0:])

	if transactionid := binary.BigEndian.Uint32(response[4:]); transactionid != tid {
		return nil, ErrInvalidTransactionID
	}

	if action == actionError {
		return nil, ErrRemote
	}
	if action != actionScrap {
		return nil, ErrInvalidAction
	}

	r := make([]*ScrapeResult, len(infohash))

	offset := 8
	for i := 0; i < len(infohash); i++ {
		r[i] = &ScrapeResult{
			Infohash:  infohash[i],
			Seeders:   binary.BigEndian.Uint32(response[offset:]),
			Completed: binary.BigEndian.Uint32(response[offset+4:]),
			Leechers:  binary.BigEndian.Uint32(response[offset+8:]),
		}
		offset += 12
	}

	return r, nil
}

// Close releases the underlying UDP connection, if any.
func (g *Goscrape) Close() error {
	g.Lock()
	defer g.Unlock()
	if g.conn == nil {
		return nil
	}
	err := g.conn.Close()
	g.conn = nil
	g.session = time.Time{}
	return err
}
