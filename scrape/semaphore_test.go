package goscrape

import (
	"math"
	"testing"
)

// A typo in TRACKER_SCRAPE_CONCURRENCY used to panic the process at start.
func TestNewSemaphoreSurvivesAHugeLimit(t *testing.T) {
	if newSemaphore(math.MaxInt) == nil {
		t.Error("want a limit")
	}
	if newSemaphore(0) != nil {
		t.Error("0 means no limit")
	}
}
