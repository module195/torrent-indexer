# torrent-indexer

[![](https://dcbadge.limes.pink/api/server/7wqNywmpQW)](https://discord.gg/7wqNywmpQW)
[![Sponsor](https://img.shields.io/badge/Sponsor-❤-ff69b4?style=for-the-badge&logo=github)](https://github.com/sponsors/felipemarinho97)

This is a simple torrent indexer that can be used to index torrents from HTML pages. It is written in Golang and uses Redis as a cache.

This is a fork of [felipemarinho97/torrent-indexer](https://github.com/felipemarinho97/torrent-indexer), with its own list of sites and the API that [guindex](https://github.com/module195/guindex) uses. The Discord and Sponsor links above are the original author's.

## Supported sites

Active indexers and their default addresses (checked on 24/12/2026). Each one can be overridden with its `INDEXER_*_URL` variable.

- [bludv_ru](https://bludv.ru/)
- [rede_torrent](https://redestorrents.com/)
- [starck-filmes](https://starckfilmes-v37.com/)
- [betor](https://catalogo.betor.top/)
- [torrentfilmeshds](https://www.torrentfilmeshd12.com/)
- [torrent-dos-filmes](https://torrentdosfilmes-v2.xyz/)
- [baixarapido](https://baixarapido.com/)

`bludv2` was removed on 24/12/2026: its site (now bludv4.com) replaced the magnets with links to an ad page. It has no route anymore, and `/indexers/multi` reports it as `skipped: unknown_indexer`. The same goes for `comando_torrents`, removed on the same day: its searches are behind a Cloudflare check, and `bludv_ru` and `torrent-dos-filmes` publish the same posts.

## Deploy

If you have Docker + docker-compose installed, you can deploy it using the following command:

```bash
git clone https://github.com/module195/torrent-indexer.git
cd torrent-indexer
MEILI_MASTER_KEY=uma-chave-segura docker compose up -d --build
```

The reference `docker-compose.yml` builds this fork and starts Redis and Meilisearch, with `RESPONSE_CACHE_TTL=5m` and `REQUEST_COALESCE=true` enabled (the settings guindex benefits from). Remove the services you don't need. No active indexer needs FlareSolverr (checked on 24/12/2026), so it only starts with `FLARESOLVERR_ADDRESS=http://flaresolverr:8191 docker compose --profile flaresolverr up -d`.

To see which version an image has, run `docker compose exec torrent-indexer /app/app -version`: it prints the commit and the build time, also shown in `build` of `/sources`. The commit is read from the `.git` of the folder being built. If that says `unknown` (the folder came without `.git`), pass it: `GIT_SHA=$(git rev-parse HEAD) docker compose up -d --build`. Don't store `GIT_SHA` in `.env`: it wins over `.git`, so later builds would show an old commit.

The server will be available at [http://localhost:8080/](http://localhost:8080/).

### Backup of the index

The `meilisearch` service copies its index to the `meili-snapshots` volume every 6 hours; each copy replaces the one before, and a restart starts the count again. If the `meili-data` volume is lost or deleted, the service starts from the last copy by itself (don't stop it during that first start: a half-restored index is kept as if it were whole). The betor catalog catches up with what changed since the copy within 24 hours. Without it only the betor catalog comes back on its own: what the scrapers found returns as people search again. The two volumes live on the same machine, so copy `meili-snapshots` elsewhere to survive the loss of the server.

If you run Meilisearch another way (Easypanel, for example), set the same five `MEILI_*SNAPSHOT*` variables of `docker-compose.yml` and mount a volume on `/snapshots`.

### Updating Meilisearch

Meilisearch doesn't start on a database written by another version, so an image bump in `docker-compose.yml` needs one extra step on a server that already has data. Back up the `meili-data` volume first (the upgrade can't be undone), then start the new image once with `MEILI_UPGRADE_DB=true` in the `meilisearch` service's `environment`, and remove the variable when `docker compose logs meilisearch` shows it is up. Copies of the older version are only sure to restore on that version. Without a backup worth keeping, deleting `meili-data` and `meili-snapshots` also works: the betor dump and the next searches fill the index again. The indexer notices at the next sync (or restart) that the dump is gone and sends it again.

## Configuration

You can configure the server using the following environment variables:
  
- `PORT`: (optional) The port that the server will listen to. Default: `7006`
- `METRICS_PORT`: (optional) The port that the metrics server will listen to. Default: `8081`
  Worth watching in `/metrics`: `indexer_healthy{indexer}` (0 while `/sources?v=2` says it is out) and `indexer_consecutive_failures{indexer}`; `indexer_empty_results_total{indexer}` against `indexer_requests_total` (a site that suddenly lists nothing probably changed its layout); `multi_calls_total{indexer,state,reason}`; `betor_dump_last_success_timestamp_seconds`.
- `LOG_LEVEL`: (optional) The log level. Default: `1` (info). 
  - Possible values: `0` (debug), `1` (info), `2` (warn), `3` (error)
- `LOG_FORMAT`: (optional) The log format. Can be "json" or default to console logger.
- `FLARESOLVERR_ADDRESS`: (optional) The address of the FlareSolverr instance. Default: `N/A`
  Without it (or when it can't be reached), a page that needs it (the plain client failed, or the site answered with a Cloudflare challenge) makes the indexer answer HTTP 500, which counts as a failure in `/sources?v=2`; before 2026-12 it answered an empty list.
- `FLARESOLVERR_TIMEOUT_SECONDS`: (optional) Timeout for flaresolverr requests. Default: `30`
- `FLARESOLVERR_POOL_SIZE`: (optional) Number of FlareSolverr sessions in the pool. Default: `5`, at most `100`
  After a solve that returns `cf_clearance`, the plain client reuses that cookie and the solver's user agent for the other pages of the same host, for up to 25 minutes (or the cookie's expiry), so a challenged site costs about one solve per host instead of one per page. If the site still answers with a challenge, the clearance is dropped and reuse stops for that host for 30 minutes (for example when the solver leaves through another IP, since `cf_clearance` is bound to it).
- `FLARESOLVERR_HEALTHCHECK_SECONDS`: (optional) Interval to verify pooled FlareSolverr sessions and recreate the ones lost after a FlareSolverr restart. Default: `N/A` (disabled)
- `FLARESOLVERR_SESSIONS`: (optional) `true`/`false` forces whether the solver supports `sessions.*`. By default it is detected from `GET /`: FlareSolverr uses a pool of sessions; Byparr (which only speaks `request.get`) gets `FLARESOLVERR_POOL_SIZE` concurrency slots and is never sent `sessions.*`. Default: `N/A` (auto)
- `REQUEST_COALESCE`: (optional) `true` makes concurrent requests for the same page URL share a single fetch. Default: `false`
- `REQUESTER_ALLOW_PRIVATE_HOSTS`: (optional) `true` lets page fetches reach loopback, private and link-local addresses. By default a page URL (often taken from a scraped link) must be http(s) and resolve only to public addresses, and redirects are checked the same way, so a link can't point the indexer or FlareSolverr at Redis, Meilisearch or other internal services. Set it only when an indexed site runs on your own network. Default: `false`
- `RESPONSE_CACHE_TTL`: (optional) Caches indexer JSON responses (keyed by indexer + the query parameters the handlers read: `q`, `page`, `filter_results`, `min_similarity`, `limit`, `sortBy`, `sortDirection`, `audio`, `year`, `imdb`, `quality`, `season`, `episode`, first value only; any other parameter is dropped before the handler runs; a response with 0 results is kept for at most 2 minutes, and only when the site listed torrents that were all filtered out) and coalesces identical concurrent requests; the `X-Cache` header becomes `HIT|MISS|SHARED` (it is `BYPASS` while disabled). Duration format, e.g. `5m`. Default: `N/A` (disabled)
- `RESPONSE_CACHE_TTL_<NAME>`: (optional) Per-indexer override of `RESPONSE_CACHE_TTL`, where `NAME` is the indexer key in uppercase with underscores (e.g. `RESPONSE_CACHE_TTL_BETOR=30m`, `RESPONSE_CACHE_TTL_TORRENT_DOS_FILMES=2m`). `0` turns the response cache off for that indexer. Default: `N/A` (uses `RESPONSE_CACHE_TTL`)
- `MULTI_INDEXER_CONCURRENCY`: (optional) Most `/indexers/multi` calls running at once on one indexer, across all requests, including the ones that outlive their deadline. Default: `3`
- `MULTI_GLOBAL_CONCURRENCY`: (optional) Most `/indexers/multi` calls running at once in total. Default: `32`
- `TRACKER_SCRAPE_MAX_ADDITIONAL`: (optional) Max number of UDP trackers from the extra tracker list scraped per torrent (the magnet's own UDP trackers are always used, up to 20). Default: `N/A` (all)
- `TRACKER_SCRAPE_CONCURRENCY`: (optional) Global limit of concurrent UDP tracker scrapes. Default: `N/A` (unlimited)
- `TRACKER_SCRAPE_ALLOW_PRIVATE`: (optional) `true` lets the scraper reach trackers on loopback/private/link-local addresses (e.g. a tracker on your LAN). By default they are skipped, and a magnet's own trackers are capped at 20 UDP entries. Default: `false`
- `REDIS_NAMESPACED_KEYS`: (optional) `true` prefixes Redis keys by type (`doc:`, `doc:short:`, `peers:`, `meta:`). Old keys expire on their own. Default: `false`
- `REQUEST_TIMEOUT_MILLISECONDS`: (optional) Timeout for external scraping requests. Default: `5000`
- `RESPONSE_CACHE_BYPASS_TOKEN`: (optional) `nocache` and `Cache-Control: no-cache` are honored only with `Authorization: Bearer <token>` with this value; otherwise they are ignored and the cached response is served. Default: `N/A` (nobody may bypass the cache)
- `TMDB_API_READ_ACCESS_TOKEN` or `TMDB_API_KEY`: (optional) TMDB credential (the v4 read token wins when both are set; same names as in guindex). A title page without an IMDb link gets its IMDb ID looked up by title: on TMDB in pt-BR when there is a credential, then on OMDb and, for series, TVmaze. Only an answer with the same title and a matching year is accepted (a series must have been on the air in the page's year; a movie page without a year is not looked up), and all the calls for one page share a 2 s limit. The ID is kept in Redis for 7 days, and "not found" for 24 h, unless one of the APIs failed. Without a credential, titles that exist only in Portuguese usually stay without an ID. Default: `N/A`
- `OMDB_API_KEY`: (optional) Your own OMDb key (free at omdbapi.com) for the IMDb lookup by title. When OMDb refuses it (invalid key, or daily limit reached), the shared public key is used. Default: `N/A` (public key only, which may stop working without notice)
- `MANUAL_API_TOKEN`: (optional) `POST /indexers/manual` needs `Authorization: Bearer <token>` with this value. Default: `N/A` (the POST answers 401; the GET stays open)
- `MEILISEARCH_ADDRESS`: (optional) The address of the MeiliSearch instance. Default: `N/A`
- `MEILISEARCH_KEY`: (optional) The API key of the MeiliSearch instance. With the betor dump on, a key other than the master key also needs the actions `documents.get` and `tasks.get`. Default: `N/A`
- `BETOR_DUMP`: (optional) `true` or `false` to turn the betor dump sync on or off without touching `BETOR_DUMP_URL`. `false` keeps it off even when `BETOR_DUMP_URL` is set; `true` turns it on and uses `https://catalogo-data.betor.top/items.json` when `BETOR_DUMP_URL` is empty. Needs `MEILISEARCH_ADDRESS`. Default: `N/A` (on when `BETOR_DUMP_URL` is set)
- `BETOR_DUMP_URL`: (optional) URL of the betor catalog dump (e.g. `https://catalogo-data.betor.top/items.json`). When set, together with `MEILISEARCH_ADDRESS`, the indexer loads the whole catalog into Meilisearch at start and then on every interval, and `/indexers/betor?q=tt...` answers from it instead of the site (see "API for aggregating clients"). The route starts using a load only after Meilisearch finished indexing it (a load it does not finish in 10 minutes counts as failed). An unchanged file (same `ETag`) is not sent again, except once every 24 hours. Documents are upserted (PUT), so fields a scraper stored for the same hash and the dump doesn't have are kept (`files` and `date` come from the dump when it has them), and so is an IMDb link that came from another site (`imdb_src: site` in the document); base32 hashes become lowercase hex; a torrent whose name does not match the other names of its IMDb ID keeps its document but loses the IMDb link. So does a season or episode the catalog tags with a film (`item_type`: `movie`); when another entry of the same torrent has its series, that link is used. A Redis lock keeps several replicas from running it at once, and a replica skips it when another finished one less than half an interval ago. An entry the indexer can't read is skipped; with more than 5% of them the load fails. Default: `N/A` (disabled)
- `BETOR_DUMP_INTERVAL`: (optional) How often to reload `BETOR_DUMP_URL`, in duration format (minimum `1m`). Default: `2h` (`8h` before 2026-12). A failed load is retried after 1, 2 and 5 minutes before waiting for the next interval, and one that found another replica running tries again after 5 minutes
- `REDIS_HOST`: (optional) The address of the Redis instance. Default: `localhost`
- `REDIS_PASSWORD`: (optional) The password of the Redis instance. Default: `N/A`
- `SHORT_LIVED_CACHE_EXPIRATION` (optional) The expiration time of the short-lived cache in duration format. Default: `30m`
    - This cache is used to cache homepage or search results.
    - Example: `30m`, `1h`, `1h30m`, `1h30m30s`
- `LONG_LIVED_CACHE_EXPIRATION` (optional) The expiration time of the long-lived cache in duration format. Default: `24h`
    - This cache is used to store the torrent webpages (posts). You can set it to a higher value because the torrent pages are not updated frequently.

### Extra Configuration
- `FALLBACK_TITLE_ENABLED`: (optional) Enable the fallback title post-processor that sets the title to "[UNSAFE] {original_title}" (Page title) if the title is empty. Default: `false`
    - This is useful for sites that do not have a title for some torrents, but can lead to misleading titles.
- `MAGNET_METADATA_API_ENABLED`: (optional) Enable the magnet metadata API. (deploy instructions [here](https://github.com/felipemarinho97/magnet-metadata-api); with this repo's `docker-compose.yml`, run `MAGNET_METADATA_API_ENABLED=true docker compose --profile metadata up -d`) Default: `false`
- `MAGNET_METADATA_API_ADDRESS`: (optional) The address of your magnet metadata API. Default: `N/A`
- `MAGNET_METADATA_API_TIMEOUT_SECONDS`: (optional) The timeout for the magnet metadata API requests in seconds. Default: `50` (the API gives each magnet 45 s)
- `MAGNET_METADATA_API_CONCURRENCY`: (optional) How many magnets are looked up at once. Default: `8`
  The lookups run in the background: a search answers with the metadata already stored in Redis (kept for 7 days) and queues what is missing, so the first search for a title may come without some `size` and `files`, and the ones after it (once the response cache expires) have them. The result also goes to the torrent's Meilisearch document. A magnet the network has no answer for is asked again after 1 hour.
- `INDEXER_<NAME>_URL`: (optional) Set a custom URL for the indexer. Where the "NAME" will be always uppercase indexer key with underscores. ex: `INDEXER_REDE_TORRENT_URL=https://my-proxied-site.org`. The names are `BETOR`, `BLUDV_RU`, `REDE_TORRENT`, `STARCK_FILMES`, `TORRENTFILMESHDS`, `TORRENT_DOS_FILMES` and `BAIXARAPIDO`
- `INDEXER_BAIXARAPIDO_BUDGET_MS`: (optional) How long, in milliseconds, one `baixarapido` request may spend opening the pages of the posts; what is ready by then is returned. Default: `7000`

## API for aggregating clients (e.g. guindex)

These additions are optional: existing routes and their JSON are unchanged, except where noted below.

- **`X-Cache` header** on every `/indexers/<name>` route: `HIT`, `MISS` or `SHARED` when served through `RESPONSE_CACHE_TTL` (or by `torrentfilmeshds`' own cache), `BYPASS` otherwise.
- **`Server-Timing` header** (since 2026-12) on an `X-Cache: MISS` of `/indexers/<name>`: where the run spent its time, in ms, e.g. `listing;dur=412, pages;dur=1630, post;dur=35, page_max;dur=900, imdb_max;dur=0, peers_max;dur=700`. `listing` (search page read), `pages` (title pages, IMDb lookups and seeders) and `post` (filters, sort and JSON) add up to the whole run; `page_max`, `imdb_max` and `peers_max` are the slowest title page, IMDb lookup and seeders query, which run at once inside `pages` (0: none ran; `baixarapido` leaves out the pages it gave up on when its time ran out). It is absent in `HIT`, `SHARED` and `BYPASS`, from `torrentfilmeshds`, from `betor` when it answers from the dump and when the listing couldn't be read.
- **Query length**: every route answers `400` with `{"error": "q longer than 512 bytes"}` when any `q` is longer than 512 bytes, before the indexer runs.
- **Unknown indexer** (since 2026-12): `/indexers/<name>` with a name that isn't in `indexer_names` (a typo, or an indexer that was turned off) answers `404` with `{"error": "unknown indexer ..."}`. It used to answer `200` with the payload of `/`. In `/indexers/multi` an unknown name is still a `skipped` call.
- **Invalid values** (since 2026-12, the same on `/indexers/<name>`, `/indexers/multi` and `/search`): a parameter that can't be read (`limit=abc`, `season=0`, `year=abc`, `min_similarity=7` or `NaN`, an unknown `sortBy`) is ignored, as if it weren't there. A well-formed filter that matches nothing (`audio=klingon`) answers an empty list. `/search` without a valid `limit` returns up to 200. Every error body is JSON, `{"error": "..."}`.
- **`audio=eng` and "Dual Áudio"** (since 2026-12): a release named Dual whose page lists only Portuguese passes `audio=eng` too, because the other track is almost always the English original. Its `audio` field still has just what the source gave.
- **Cache bypass**: add `nocache=1` to an `/indexers/<name>` (or `/indexers/multi`) request, or send `Cache-Control: no-cache`, to skip the cached response and run the indexer again; the fresh result replaces the cached one. `nocache` is not part of the cache key. It skips only the response cache (for `torrentfilmeshds`, its own result cache), not the page cache of `SHORT_LIVED_CACHE_EXPIRATION`. It needs `Authorization: Bearer <RESPONSE_CACHE_BYPASS_TOKEN>`: without the header, or with the variable unset, the parameter is ignored and the cached response is served. On `/indexers/<name>` any method (`POST`, `HEAD`...) goes through the same cache; `/indexers/multi` accepts only `GET`.
- **`build` in `/sources`** (and `/`): `revision` (commit, 7 characters; a plain `go build` adds `-dirty` when the tree has local changes), `version` (release tag; `unknown` in an image built from the `Dockerfile`) and, since 2026-12, `time` (RFC 3339, UTC, when it was built; `unknown` in a plain `go build`).
- **`GET /sources?v=2`**: the same payload as `/sources` (including `indexer_names`) plus:
  - `api_version`: `2`
  - `indexers`: one entry per active indexer with `name`, `label` (display name, e.g. `BluDV`; since 2026-12), `site` (base URL the indexer scrapes, after any `INDEXER_<NAME>_URL` override, with only scheme, host and path, so credentials and query are left out; since 2026-12), `supports_text`, `supports_imdb` (true for `betor`, `bludv_ru` and, since 2026-12, `torrent-dos-filmes`), `tier` (`primary`, `secondary` or `reserve`, see `/indexers/multi`), `reserve_for` (reserves only: the primary it mirrors), `healthy` (false after 3 consecutive failed runs, where the queries of one `/indexers/multi` request count as a single run per indexer: HTTP 5xx/403/429, which includes the site itself answering 5xx/403/429 and, since 2026-12, a site that changed: a page 1 without posts that isn't its known "no results" page, or 3 or more posts listed without a single magnet, both answered as 500 `site changed (...)`; or a run cut by its own 2-minute limit, such as a Cloudflare challenge FlareSolverr can't solve; true again 5 minutes after it went out so clients retry it, doubling on every failed retry up to 1 hour; failures from calls made while it is already out don't change that; always true during the first 2 minutes after start), `retry_after_s` (only while unhealthy: seconds until it is offered again), `consecutive_failures`, `last_failure_at` (RFC 3339, absent until a failure), `p50_ms` (median of the last 50 successful runs; absent until one), `samples` and, since 2026-12 and only for `betor` with the dump on and already loaded, `dump`: `last_success_at` (RFC 3339, the last good sync, also counting the ones that found the file unchanged) and `items` (entries of the catalog). A dump that stopped updating does not change `healthy`. Stats live in memory and reset on restart; cached replays (`X-Cache: HIT`) are not counted.
  - `search`: `{"meilisearch": true|false}` (configured and answering; probed at most once a minute)
  - `features`: `{"multi": true, "x_cache": true, "response_cache": true|false}`

  An older server ignores `v=2` and answers the plain payload, so clients can check `api_version` and fall back.
- **`GET /indexers/multi?q=a&q=b&indexers=x,y&deadline_ms=8000&settle_ms=3000`**: runs every indexer x query pair on the server (same handlers, cache and stats as `/indexers/<name>`) and answers when all finish or at the deadline, whichever comes first.
  - `q`: repeatable, up to 10 distinct values (trimmed, inner whitespace collapsed, case-insensitive dedup). Required.
  - `indexers`: comma-separated names; default: all of `indexer_names`.
  - Tiers (from `ActiveIndexers`): **primary** (`bludv_ru`, `rede_torrent`, `starck-filmes`, `betor`) runs and is waited for; **secondary** (`torrentfilmeshds`) runs but the response doesn't wait for it: once the primaries are done it answers, and the secondary keeps going so its result reaches the response cache (`state: background`, not counted as `partial`); **reserve** (`torrent-dos-filmes` mirrors `bludv_ru`, `baixarapido` mirrors `rede_torrent`: same posts, same magnets) is skipped with `reason: reserve` while its primary is in the request, supports the query and is healthy, and called otherwise. The other way round, a primary that is not healthy is skipped with `reason: unhealthy` while a healthy reserve of it runs for the same query (since 2026-12), unless its answer is already in the response cache; without such a reserve it is still called. When a request has no primary, its secondaries are waited for as usual. `tiers=all` turns this off: every indexer runs and is waited for.
  - `deadline_ms`: default `8000`, clamped to `500..60000`. Calls still running at the deadline keep going in the background (up to 2 min) so their result lands in the response cache for the next request. At most 16 calls run at once, taken in order: every indexer for the first `q`, then the second, and so on, so the first `q` is never the one left waiting. Every request shares two more limits: `MULTI_INDEXER_CONCURRENCY` calls per indexer and `MULTI_GLOBAL_CONCURRENCY` in total; a call whose indexer is busy is passed over for the next one and started when a slot frees. A call whose response is already in the response cache takes no slot, so late runs holding an indexer's slots don't keep a cached answer out. With `RESPONSE_CACHE_TTL` on, calls still queued at the deadline also run in the background (waiting at most 30 s for a slot) so the next request finds them cached.
  - `settle_ms` (since 2026-12): optional; don't let one slow site hold what the others found. From this many ms after the start, the response goes out as soon as it has at least one torrent (from any indexer) and every awaited call still missing is of the same indexer. That is checked when `settle_ms` passes and whenever an awaited call ends. The missing calls come as `state: background`, `reason: settle` and make the response `partial: true`, with `duration_ms: 0` when the call was still queued; they keep running so their result lands in the response cache (one still queued runs only with `RESPONSE_CACHE_TTL` on). With that cache on, repeating the request for that indexer later gets it. With two or more indexers missing, or no torrent yet, it waits as usual, up to `deadline_ms`. Missing, invalid or not below `deadline_ms`: off.
  - Any other parameter (`sortBy`, `sortDirection`, `audio`, `year`, `imdb`, ...) is passed to each call and the sort is applied again to the merged list. `limit` is not passed on: it cuts the merged, sorted list only, so a torrent that ranks high only after merging isn't dropped by one indexer first.
  - Pairs an indexer can't answer are skipped instead of called (see `supports_imdb` and `supports_text` in `/sources?v=2`).
  - Response: `results` (deduplicated by info hash: highest seeders/leechers and similarity, union of audio/trackers, the file list of any copy that has one, a real title preferred over an `[UNSAFE]` fallback, plus `found_in` with every indexer that had it), `count`, `partial` (true if any call timed out or was left out by `settle_ms`) and `calls`: one entry per pair with `indexer`, `q`, `state` (`ok|error|skipped|timeout|background`), `status`, `count`, `duration_ms`, `cache` (the call's `X-Cache`), `phases_ms` (since 2026-12, only on a call with a `Server-Timing` header: an object with its values, `listing`, `pages`, `post`, `page_max`, `imdb_max` and `peers_max`) and `reason` (`settle`, `imdb_not_supported`, `text_not_supported`, `unknown_indexer`, `reserve`, `unhealthy`, `not_started` for a call still queued at the deadline, or a secondary still queued when the response went out (its `duration_ms` is 0), or the indexer's error).
  - `/search` is a separate route and still only queries Meilisearch.
- **`/indexers/betor` by IMDb id** (since 2026-12): with the betor dump on (`BETOR_DUMP_URL`) and loaded in the last 7 days, `q=tt1234567` is answered from Meilisearch, up to 500 torrents, newest first, without a request to the site. The format is the same as the scraped one, plus `files`, in the order of the torrent (the position is the file's index), at most 1000 per torrent. In each entry `path` starts with the torrent's folder when it has one, `size` is an empty string and `size_bytes` is absent: the size is unknown, not zero. `/search` returns these torrents with the same `files` and `date`. A new torrent of the catalog shows up at the next sync (2 hours by default). The site is scraped, as before, for the listing without `q`, with the dump off, before its first full load and when Meilisearch fails.
- **`/search` by IMDb id** (`q=tt1234567`): filters Meilisearch on `imdb_id` sorted by `date_ts` (newest first), merged with the older text match on the `imdb` link for documents indexed before `imdb_id` existed. At start the indexer applies the index settings this needs (`filterableAttributes: [imdb_id, betor_dump]`, `sortableAttributes: [date_ts, seed_count]`); Meilisearch then reindexes in the background. Documents get `imdb_id`/`date_ts` when they are next upserted (every betor dump sync, or a scrape).

## Integrating with Jackett

You can integrate this indexer with Jackett by adding a new Torznab custom indexer. Here is an example of how to do it for the `bludv_ru` indexer:

```yaml
---
id: bludv_indexer
name: BluDV Indexer
description: "BluDV - Custom indexer on from torrent-indexer"
language: pt-BR
type: public
encoding: UTF-8
links:
  - http://localhost:8080/

caps:
  categorymappings:
    - { id: Movie, cat: Movies, desc: "Movies" }
    - { id: TV, cat: TV, desc: "TV" }

  modes:
    search: [q]
    tv-search: [q, season, ep]
    movie-search: [q]
  allowrawsearch: true

settings: []

search:
  paths:
    - path: "indexers/bludv_ru?filter_results=true&q={{ .Keywords }}"
      response:
        type: json

  keywordsfilters:
    - name: tolower

  rows:
    selector: $.results
    count:
      selector: $.count

  fields:
    _id:
      selector: title
    download:
      selector: magnet_link
    title:
      selector: title
    description:
      selector: original_title
    details:
      selector: details
    infohash:
      selector: info_hash
    date:
      selector: date
    size:
      selector: size
    seeders:
      selector: seed_count
    leechers:
      selector: leech_count
    imdb:
      selector: imdb
    category_is_tv_show:
      selector: title
      filters:
        - name: regexp
          args: "\\b(S\\d+(?:E\\d+)?)\\b"
    category:
      text: "{{ if .Result.category_is_tv_show }}TV{{ else }}Movie{{ end }}"
# json engine n/a
```

## Integrating with Prowlarr

You can integrate this indexer with Prowlarr by adding a custom definition. See [Adding a custom YML definition](https://wiki.servarr.com/prowlarr/indexers#adding-a-custom-yml-definition).

```yaml
---
id: torrent-indexer
name: Torrent Indexer
description: "Indexing Brazilian Torrent websites into structured data. github.com/module195/torrent-indexer"
language: pt-BR
type: public
encoding: UTF-8
links:
  - http://localhost:8080/

caps:
  categories:
    Movies: Movies
    TV: TV

  modes:
    search: [q]
    tv-search: [q, season]
    movie-search: [q]

settings:
  - name: indexer
    type: select
    label: Indexer
    default: bludv_ru
    options:
      search: Torrent-Indexer Cache
      bludv_ru: BLUDV
      torrent-dos-filmes: Torrent dos Filmes
      starck-filmes: Starck Filmes
      rede_torrent: Rede Torrent

search:
  paths:
    - path: "{{ if eq .Config.indexer \"search\" }}/search{{ else }}/indexers/{{ .Config.indexer }}{{ end }}"
      response:
        type: json
  inputs:
    filter_results: "true"
    q: "{{ .Keywords }}"
  keywordsfilters:
    - name: tolower
    - name: re_replace
      args: ["(?i)(S0)(\\d{1,2})$", "temporada $2"]
    - name: re_replace
      args: ["(?i)(S)(\\d{1,3})$", "temporada $2"]

  rows:
    selector: $.results
    count:
      selector: $.count

  fields:
    download:
      selector: magnet_link
    title:
      selector: title
    description:
      selector: original_title
    details:
      selector: details
    infohash:
      selector: info_hash
    date:
      selector: date
    size:
      selector: size
    seeders:
      selector: seed_count
    leechers:
      selector: leech_count
    imdb:
      selector: imdb
    category_is_tv_show:
      selector: title
      filters:
        - name: regexp
          args: "\\b(S\\d+(?:E\\d+)?)\\b"
    category:
      text: "{{ if .Result.category_is_tv_show }}TV{{ else }}Movies{{ end }}"
```


# Public instance

This fork has no public instance: deploy your own. The original project runs one at [torrent-indexer.darklyn.org](https://torrent-indexer.darklyn.org/), with other indexers and its author's own rules of use, described in [its README](https://github.com/felipemarinho97/torrent-indexer#readme).
