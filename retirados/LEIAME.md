# O que saiu na faxina de 31/12/2026

Tudo está no git: rode o comando na raiz do repositório. Nada foi guardado fora dele.

| Saiu | Por quê | Volta com |
|---|---|---|
| `.goreleaser.yml`, `docker/pipeline.dockerfile`, tarefas `binaries` e `docker` do CI, gatilho de tag `v*`, entrada `/docker` do Dependabot | Nunca publicaram nada (envio pulado nas 26 execuções vistas, 0 releases) e gastavam de 5 a 7 minutos por push ou PR. A tarefa que testa o `Dockerfile` ficou. | `git checkout 07da196 -- .goreleaser.yml docker/pipeline.dockerfile .github/workflows/pipeline.yml .github/dependabot.yml` |
| `vercel.json` | Vazio, e nenhum deploy usou. | `git checkout 07da196 -- vercel.json` |
| Métodos `Format`, `Bytes`, `AsString`, `FromHexString`, `UnmarshalText` e `MarshalText` de `magnet/infohash.go`; constante `IndexerComandoTorrents` de `cache/redis.go` | Ninguém os chamava, nem os testes. | `git checkout 07da196 -- magnet/infohash.go cache/redis.go` |

## Parecia sobra e fica

- Parsers `bludv2` e `comando_torrents`: decisão de 24/12/2026, para reativar se os sites voltarem.
- FlareSolverr e Magnet Metadata API: opcionais, usados só em emergência.
- Indexer manual, `/search/health`, `/search/stats` e `/ui/`: usados pela página e pelo dono.
- Rótulos `vaca_torrent` e `comando1`: documentos antigos do índice ainda os têm.
- `UseStaticTrackers` e `SupportsSessions`: os testes usam.
- `FUNDING.yml`: crédito dos autores do projeto original.
