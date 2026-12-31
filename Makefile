
build:
	docker build -t torrent-indexer .

lint:
	GOTOOLCHAIN=go1.26.0 go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.2 run --timeout 5m

run:
	go run main.go

test:
	go test -race -shuffle=on ./...
