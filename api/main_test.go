package handler

import (
	"os"
	"testing"

	goscrape "github.com/module195/torrent-indexer/scrape"
)

// The golden files hold the static tracker list. Any handler with a Redis
// starts the download of the dynamic one in the background, and the result of
// the run then depended on the order of the tests and on the network.
func TestMain(m *testing.M) {
	goscrape.UseStaticTrackers()
	os.Exit(m.Run())
}
