# Imagens fixadas por digest (o Dependabot atualiza): uma tag pode ser
# republicada com outro conteúdo.
FROM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS builder
WORKDIR /go/src/app

# Dependências numa camada própria: só voltam a ser baixadas quando go.mod/go.sum mudam.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Commit e data da imagem ("app -version" e o "build" de /sources). O commit
# sai do .git do contexto; GIT_SHA serve para quando ele não vem junto.
# buildvcs=false: o Go chamaria o git de novo e pararia o build se ele recusasse.
ARG GIT_SHA=
RUN pkg=github.com/module195/torrent-indexer/consts \
    && sha="$(sh docker/git-sha.sh "$GIT_SHA")" \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false \
        -ldflags="-s -w -X $pkg.gitSha=$sha -X $pkg.buildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" -o app .

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
LABEL org.opencontainers.image.source="https://github.com/module195/torrent-indexer"

RUN apk --no-cache add ca-certificates tzdata \
    && adduser -D -H -u 10001 app

WORKDIR /app

COPY --from=builder /go/src/app/app .

# O processo não grava em disco; roda sem root para que uma falha nele não
# vire root no container.
USER 10001

EXPOSE 7006

CMD ["/app/app"]
