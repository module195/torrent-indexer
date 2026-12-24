package handler

import (
	"context"
	"fmt"
	"net/url"

	"github.com/PuerkitoBio/goquery"
)

// minDeadPosts is how many listed posts must all come out without a torrent
// for the run to count as a site failure. One or two can be a title announced
// before its release.
const minDeadPosts = 3

// siteChangedError is returned when a site answered 200 but what it served is
// not what its parser reads: it changed theme, or hid the magnets.
type siteChangedError struct {
	host   string
	reason string
}

func (e *siteChangedError) Error() string {
	return fmt.Sprintf("site changed (%s): %s", e.host, e.reason)
}

// checkListing tells a search that found nothing from a site the parser no
// longer reads. Both used to answer 200 with an empty list, so an indexer
// whose site had changed stayed healthy in /sources?v=2 (bludv2 and
// torrentfilmeshds, 24/12/2026).
//
// doc is the first listing page, links how many posts the run listed and
// torrents how many torrents came out of them, before any filter. It returns
// a *siteChangedError when
//   - nothing was listed and doc isn't the site's own "no results" page
//     (meta.EmptyResults). Only on page 1: past the last page, sites answer
//     with another template;
//   - minDeadPosts or more posts were listed and none gave a torrent, unless
//     the site is known to keep such posts (meta.PostsWithoutMagnet).
func checkListing(ctx context.Context, meta IndexerMeta, page string, doc *goquery.Document, links, torrents int) error {
	if ctx.Err() != nil {
		// cut short by the client or by the time limit: says nothing about the site
		return nil
	}
	host := meta.URL
	if u, err := url.Parse(meta.URL); err == nil && u.Host != "" {
		host = u.Host
	}
	if links == 0 {
		if meta.EmptyResults == "" || (page != "" && page != "1") || doc.Find(meta.EmptyResults).Length() > 0 {
			return nil
		}
		return &siteChangedError{host, "no posts found and the page is not its known empty search page"}
	}
	if torrents == 0 && links >= minDeadPosts && !meta.PostsWithoutMagnet {
		return &siteChangedError{host, fmt.Sprintf("%d posts listed, none with a magnet", links)}
	}
	return nil
}
