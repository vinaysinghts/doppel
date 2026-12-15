.PHONY: test bench vet build

test:
	go test -race ./...

bench:
	go test -run x -bench . -benchmem ./internal/...

vet:
	gofmt -l . && go vet ./...

build:
	go build -o bin/dupfind ./cmd/dupfind
	go build -o bin/chunkstat ./cmd/chunkstat
