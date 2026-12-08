BINARY := bin/openlede
CONFIG ?= config.yaml

.PHONY: build test test-integration verify-catalog export-tokens run ingest clean docker-up docker-down

build:
	@mkdir -p bin
	go build -trimpath -o $(BINARY) ./cmd/openlede

test:
	go test -v ./...

test-integration:
	go test -v -count=1 -tags=integration ./internal/integration

verify-catalog:
	go test -v -count=1 -tags=verify_catalog ./internal/catalog -run TestVerifyCatalogLive

export-tokens:
	go run ./scripts/penpot-tokens -input internal/web/static/style.css -output docs/design/tokens.json

run: build
	@test -f $(CONFIG) || cp config.example.yaml $(CONFIG)
	./$(BINARY) run -config $(CONFIG)

ingest: build
	@test -f $(CONFIG) || cp config.example.yaml $(CONFIG)
	./$(BINARY) ingest -config $(CONFIG)

docker-up:
	@test -f $(CONFIG) || cp config.example.yaml $(CONFIG)
	docker compose up -d --build

docker-down:
	docker compose down

clean:
	rm -rf bin
