.PHONY: help up down logs smoke test test-race vet fmt loadtest racecheck

help:            ## List targets
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

up:              ## Start the full stack (Redis, app1, app2, Prometheus, Grafana)
	docker compose up -d --build

down:            ## Stop the stack (keeps data volumes)
	docker compose down

logs:            ## Follow both app instances' logs
	docker compose logs -f app1 app2

smoke:           ## Check one limit is shared across both instances
	./scripts/smoke.sh

test:            ## Run all tests (start Redis first to include the Redis-backed ones)
	go test ./...

test-race:       ## Run all tests with the race detector
	go test -race -count=1 ./...

vet:             ## go vet
	go vet ./...

fmt:             ## gofmt all Go files
	gofmt -w .

racecheck:       ## Concurrency check against Redis, both algorithms
	go run ./cmd/racecheck -algo token_bucket -trials 5
	go run ./cmd/racecheck -algo sliding_window -trials 5

loadtest:        ## Run the k6 load tests and record results (flushes Redis)
	./loadtest/run.sh
