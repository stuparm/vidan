.PHONY: build install test vet check

build:
	go build -o bin/vidan ./cmd/vidan

# go install stamps the module version from git (vidan version prints it).
install:
	go install ./cmd/vidan

test:
	go test -race ./...

vet:
	go vet ./...

check:
	./scripts/denylist.sh
