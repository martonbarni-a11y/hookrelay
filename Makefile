TEST_DB ?= postgres://hookrelay:hookrelay@localhost:5432/hookrelay?sslmode=disable

.PHONY: run test test-postgres lint fmt build up down demo

## run: start hookrelay locally with the in-memory store
run:
	HOOKRELAY_API_KEY=dev-key HOOKRELAY_LOG_FORMAT=text go run ./cmd/hookrelay

## test: unit tests plus the in-memory store suite, with the race detector
test:
	go test -race -count=1 ./...

## test-postgres: also run the store suite against PostgreSQL (start it with `make up`)
test-postgres:
	HOOKRELAY_TEST_DATABASE_URL="$(TEST_DB)" go test -race -count=1 ./...

## lint: formatting and vet
lint:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed on:"; gofmt -l .; exit 1)
	go vet ./...

fmt:
	gofmt -w .

build:
	go build -o bin/ ./cmd/...

## up / down: the full docker compose demo
up:
	docker compose up --build -d

down:
	docker compose down

## demo: register the demo receiver and publish a few events (after `make up`)
demo:
	curl -s -X POST localhost:8080/v1/endpoints -H "Authorization: Bearer dev-key" \
	  -d '{"url":"http://receiver:9000/webhook","secret":"whsec_demo_change_me"}'
	@echo
	for i in 1 2 3 4 5; do \
	  curl -s -X POST localhost:8080/v1/events -H "Authorization: Bearer dev-key" \
	    -d "{\"type\":\"order.paid\",\"payload\":{\"order_id\":$$i}}" > /dev/null; \
	done
	@echo "Published 5 events. Watch them at http://localhost:8080/dashboard"
