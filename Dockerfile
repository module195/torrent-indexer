# Imagens fixadas por digest (o Dependabot atualiza): uma tag pode ser
# republicada com outro conteúdo.
FROM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS builder
WORKDIR /go/src/app

# Dependências numa camada própria: só voltam a ser baixadas quando go.mod/go.sum mudam.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o app .

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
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
