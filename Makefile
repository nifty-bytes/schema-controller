.PHONY: build test lint it

VERSION ?= dev
PGSCHEMA ?= pgschema

build:
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/schema-controller ./cmd/service

test:
	go test -race ./...

lint:
	gofmt -l . | (! grep .)
	go vet ./...
	helm lint charts/schema-controller --set planDatabase.host=x --set planDatabase.existingSecret=x

# Integration test against two throwaway TimescaleDB servers (app + plan).
it:
	docker run -d --rm --name sc-it-app -p 5433:5432 -e POSTGRES_PASSWORD=postgres timescale/timescaledb:2.32.2-pg18
	docker run -d --rm --name sc-it-plan -p 5434:5432 -e POSTGRES_PASSWORD=postgres timescale/timescaledb:2.32.2-pg18
	sleep 8
	SCHEMA_IT_HOST=127.0.0.1 SCHEMA_IT_PORT=5433 SCHEMA_IT_PLAN_PORT=5434 PGSCHEMA_BIN=$(PGSCHEMA) \
	  go test -count=1 -run Integration -v ./internal/services; \
	  status=$$?; docker stop sc-it-app sc-it-plan; exit $$status
