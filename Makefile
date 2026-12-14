.PHONY: test bench vet build

test:
	go test -race ./...

bench:
	go test -run x -bench . -benchmem ./internal/dupes

vet:
	gofmt -l . && go vet ./...

build:
	go build -o bin/dupfind ./cmd/dupfind
