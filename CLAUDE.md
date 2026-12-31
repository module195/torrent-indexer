# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

# torrent-indexer (fork module195)

Indexador em Go 1.26 que raspa sites brasileiros de torrent e expõe JSON. É a fonte de busca do **guindex** (addon Stremio, repo `module195/guindex`), que entrega streams via TorBox/Real-Debrid e é consumido pelo AIOStreams.

## Comandos

- Build: `go build ./...` · Rodar: `go run main.go` (porta 7006, métricas em 8081)
- Testes: `go test -race -shuffle=on ./...` (é o que o CI roda). Um teste só: `go test -race -run 'Test_activeIndexersMatchIndexerNames' ./api/`
- Lint: `GOTOOLCHAIN=go1.26.0 go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.2 run` (mesma versão do CI; com o Go 1.27 ela acusa erros falsos de `typecheck`). O `make lint` está quebrado: instala a v1, que recusa o `.golangci.yml` no formato v2. O CI também falha se `go mod tidy` mudar algo: rode-o e commite o resultado
- Stack completa: `MEILI_MASTER_KEY=... docker compose up -d --build` → http://localhost:8080 (indexer + Redis + Meilisearch; o FlareSolverr só sobe com `--profile flaresolverr`, porque nenhum indexer ativo precisa dele)

## Mapa do código

- `main.go`: lê env e monta as rotas; as dos indexers vêm de `handler.IndexerRoutes`.
- `api/`: um arquivo por site (`bludv_ru.go`, `bludv2.go`, `rede_torrent.go`, `starck_filmes.go`, `betor.go`, `torrentfilmeshds.go`, `baixarapido.go`…), mais `multi.go` (`/indexers/multi`), `capabilities.go` (`ActiveIndexers`: o registro de cada indexer, com handler, tier e capacidades; `IndexerRoutes`), `response_cache.go`, `imdb_lookup.go` (`imdbByTitle`: a busca única de IMDb por título, TMDB → OMDb → TVmaze, para página sem link), `value_store.go` (a parte do Redis que os testes trocam por memória; o CI não tem Redis), `search.go`, `post_processors.go`, `phases.go` (`phaseMeter`: tempo de cada etapa de um MISS, em `Server-Timing` e `calls[].phases_ms`; handler novo chama `listingDone` quando a listagem está lida), `betor_dump.go` (sincroniza o catálogo do betor no Meilisearch; com ele ligado, `/indexers/betor?q=tt…` responde do índice e só raspa o site se não der. Mudou o documento gravado? Suba `betorDumpFormat`. `imdb_src` diz quem deu o IMDb: o dump não troca o que veio de outro site).
- `api/testdata/<indexer>/`: HTML real usado nos testes de parser. `api/testdata/golden/`: saída congelada dos parsers e da cadeia de post-processors; só regrave depois de uma mudança de comportamento aprovada, com `go test ./api -run Test_golden -update`.
- Fluxo de um `GET /indexers/<nome>`: `SkipUnsupportedQuery` (lista vazia se o indexer não aceita a consulta, IMDb ou texto) → `respCache.Wrap` (ou o cache próprio do indexer) → `stats.Track` → handler do site em `api/<site>.go` (busca a página via `requester`, parseia com goquery, pega seeders em `scrape/`) → cadeia de `PostProcessorFunc` de `api/post_processors.go`, que recebe os parâmetros já lidos num `SearchQuery` (`api/search_query.go`) (limpeza de título, IMDb, áudio, envio ao Meilisearch, similaridade, sort/limit). `/indexers/multi` chama esses mesmos handlers em processo, por isso cache e stats valem nos dois caminhos.
- `requester/`: HTTP + FlareSolverr/Byparr (pool de sessões). `scrape/`: seeders via UDP trackers. `search/meilisearch.go`. `schema/`: `IndexedTorrent`, regex de áudio. `monitoring/prometheus.go`: métricas. `netguard/`: bloqueia hosts e trackers não públicos vindos do HTML raspado; teste que sobe um site em loopback precisa de `REQUESTER_ALLOW_PRIVATE_HOSTS=true`.

## Contrato com o guindex (não quebrar)

- `GET /indexers/<nome>`, `GET /indexers/multi?q=..&indexers=..&deadline_ms=..&settle_ms=..`, `GET /sources?v=2`, `GET /search` (só Meilisearch).
- Header `X-Cache: HIT|MISS|SHARED|BYPASS`; `nocache=1` pula o cache de resposta, só com `Authorization: Bearer <RESPONSE_CACHE_BYPASS_TOKEN>` (sem a variável, ninguém pula).
- Tiers em `api/capabilities.go`: primary (bludv_ru, rede_torrent, starck-filmes, betor), secondary (torrentfilmeshds), reserve (torrent-dos-filmes, baixarapido).
- Mudou JSON ou rota? Use `/mudar-contrato`: atualiza o README ("API for aggregating clients"), roda o `revisor-contrato` e acompanha o guindex.

## Regras

- Novo indexer: use a skill `novo-indexer-scraper`. O registro é uma entrada em `ActiveIndexers`; rota, cache e `indexer_names` saem dela.
- Site mudado conta como falha (`api/listing_check.go`): todo indexer novo define `EmptyResults` no `IndexerMeta` (seletor da página "nada encontrado" do site, com amostra `busca-vazia.html`) e chama `checkListing`.
- Fora do `ActiveIndexers` desde 24/12/2026, com o parser no repo: `bludv2` (o site escondeu os magnets) e `comando_torrents` (busca atrás do Cloudflare; mesmos posts do bludv_ru).
- Parser sempre testado contra HTML salvo em `api/testdata/`, nunca contra o site ao vivo.
- Não tire `respCache.Wrap`/`stats.Track` de `IndexerRoutes`: o `/sources?v=2` e o cache dependem deles.
- Respostas externas devem ter limite de tamanho e timeout (auditoria de segurança 28/10).

## Ferramentas do projeto (Claude Code)

- Plugins (`.claude/settings.json`): gopls-lsp, security-guidance, pr-review-toolkit, commit-commands, claude-md-management, playwright, context7. Precisa de `gopls` no PATH: `go install golang.org/x/tools/gopls@latest`.
- MCPs (`.mcp.json`): `gopls` (MCP do gopls), `meilisearch` (MCP nativo, só leitura) e `redis`. Variáveis: `MEILI_MCP_URL`, `MEILI_MCP_KEY`, `REDIS_MCP_URL`. Para criar a chave do Meilisearch: `scripts/meili-mcp-setup.sh`. O Redis MCP precisa de `uv` (`uvx`); na primeira vez o download leva ~30 s e pode estourar o timeout de conexão, então rode antes `uvx --from redis-mcp-server==0.5.1 redis-mcp-server --help` (a versão é fixada no `.mcp.json`: suba-a de propósito, não por `@latest`). Ele expõe ferramentas de escrita (`set`, `delete`...): aponte para um usuário Redis só leitura (ACL) fora do ambiente local.
- Hooks: `gofmt -w` em cada `.go` editado; `proteger-arquivos.sh` bloqueia edição manual de `go.sum`, `package-lock.json`, `.env*` (menos `.env.example`) e de HTML que já existe em `api/testdata/` (amostra nova pode). `go-vet-stop.sh` (Stop) roda `go vet ./...` no fim da resposta quando há `.go` alterado e devolve o erro ao Claude.
- ECC (plugin da conta): o `env` do `.claude/settings.json` desliga por `ECC_DISABLED_HOOKS` os hooks que só gravam estado local ou notificam o desktop (inúteis na nuvem) e alivia o GateGuard para Bash rotineiro (`GATEGUARD_BASH_ROUTINE_DISABLED=1`; comandos destrutivos continuam checados).
- Skills: `novo-indexer-scraper`, `testar-busca-stack`, `mudar-contrato` (só por `/mudar-contrato`).
- Subagente: `revisor-contrato` confere se o diff quebra o que o guindex consome; rode antes de PR que mexa em JSON ou rota.

## Contexto extra

Relatórios de investigação (scraping por site, comparação de indexers, auditoria, mapa funcional) ficam na pasta compartilhada do projeto Claude, não neste repo.
