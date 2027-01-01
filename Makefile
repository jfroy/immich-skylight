VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  = -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

.PHONY: build test lint docker docker-multiarch run generate check-generated docs-assets
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/immich-skylight ./cmd/immich-skylight
test:
	go test -race ./...
lint:
	go vet ./... && test -z "$$(gofmt -l .)"
docker:
	docker buildx build --load -t immich-skylight:$(VERSION) \
	  --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) .
docker-multiarch:
	docker buildx build --platform linux/amd64,linux/arm64 -t immich-skylight:$(VERSION) \
	  --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) .
run: build
	set -a; . ./.env; set +a; STATE_FILE=$${STATE_FILE:-./data/state.json} ./bin/immich-skylight $(ARGS)

# Create a new migration pair: make migration NAME=add_widgets
MIGRATIONS_DIR = migrations/sqlite
.PHONY: migration
migration:
	@test -n "$(NAME)" || { echo "usage: make migration NAME=description"; exit 1; }
	@next=$$(printf '%06d' $$(( $$(ls $(MIGRATIONS_DIR)/*.up.sql 2>/dev/null | wc -l) + 1 ))); \
	 for d in up down; do f="$(MIGRATIONS_DIR)/$${next}_$(NAME).$$d.sql"; \
	   printf -- "-- %s: %s\n" "$$d" "$(NAME)" > "$$f"; echo "created $$f"; done

# Regenerate the ogen server/client from api/openapi.yaml (ogen is pinned via
# the go.mod tool directive) and the published assessment schema.
generate:
	go generate ./api
	UPDATE_SCHEMAS=1 go test ./internal/inference -run TestAssessmentSchemaFileInSync >/dev/null

# Fail when generated artifacts drift from their sources (CI).
check-generated: generate
	git diff --exit-code -- internal/api/oas schemas/assessment-v2.schema.json

# Refresh the bundled Swagger UI from the checksum-verified swgui module.
SWGUI ?= v1.8.9
docs-assets:
	go mod download github.com/swaggest/swgui@$(SWGUI)
	cp "$$(go env GOMODCACHE)/github.com/swaggest/swgui@$(SWGUI)/v5/static/swagger-ui-bundle.js.gz" web/docs/
	cp "$$(go env GOMODCACHE)/github.com/swaggest/swgui@$(SWGUI)/v5/static/swagger-ui.css.gz" web/docs/
	chmod 644 web/docs/*.gz
	cd web/docs && sha256sum swagger-ui-bundle.js.gz swagger-ui.css.gz
