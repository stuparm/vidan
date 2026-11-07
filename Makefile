.PHONY: build test vet check

build:
	go build -o bin/vidan ./cmd/vidan

test:
	go test -race ./...

vet:
	go vet ./...

check:
	./scripts/denylist.sh
