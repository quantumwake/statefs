# statefs-node-cluster: build, test, and the test Postgres.
COMPOSE := docker compose

.PHONY: help test test-unit up down logs ps clean vet

help: ## Show targets
	@grep -E '^[a-zA-Z_-]+:.*##' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*##"};{printf "  %-16s %s\n",$$1,$$2}'

vet: ## go vet
	go vet ./...

test-unit: ## Unit + in-process integration tests (no docker; Postgres tests skip without it)
	go test ./... -count=1

test: test-unit ## Alias for test-unit

up: ## Start the test Postgres (127.0.0.1:5566)
	$(COMPOSE) up -d --wait postgres

down: ## Stop the test Postgres and delete its data
	$(COMPOSE) down -v

logs: ## Tail the test Postgres log
	$(COMPOSE) logs -f

ps: ## Show the test Postgres
	$(COMPOSE) ps

clean: down ## Alias for down
