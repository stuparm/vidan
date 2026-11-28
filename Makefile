.PHONY: build install test vet check roadmap deploy-site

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

# Draws docs/roadmap.yaml into site/assets and site/index.html.
roadmap:
	go run ./scripts/roadmap

# Deploys site/ from origin/main to Cloudflare Pages (see the script).
deploy-site:
	./scripts/deploy-site.sh
