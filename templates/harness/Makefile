SHELL := /usr/bin/env bash
COMPOSE ?= docker compose
COMPOSE_FILE := -f compose.yaml
CONSOLE ?= http://localhost:18081

.PHONY: build test generate policy-check config-check verify up down seed topology-test smoke long-exec-test audit-tail clean

build:
	go build ./...

test:
	go test ./...

# Regenerate the egress allowlist, denied CIDRs, and the Kubernetes
# NetworkPolicy parity manifest from policy/network-policy.yaml.
generate:
	go run ./cmd/policygen -generate

# Prove compose.yaml still implements the declared policy and that generated
# files have not drifted. No Docker daemon required.
policy-check:
	go run ./cmd/policygen -check

config-check:
	$(COMPOSE) $(COMPOSE_FILE) config --quiet

verify:
	bash test/policy-check.sh

up:
	$(COMPOSE) $(COMPOSE_FILE) up -d --build --wait

down:
	$(COMPOSE) $(COMPOSE_FILE) down

# jiade seed entrypoint. Verifies policy drift and prints the topology summary.
seed:
	go run ./cmd/seed --scale=dev

# Long-running background commands. Requires `make up`.
long-exec-test:
	CONSOLE=$(CONSOLE) bash test/long-exec.sh

# Runtime reachability probes. Requires `make up` and a running Docker daemon.
topology-test:
	bash test/topology.sh

smoke:
	CONSOLE=$(CONSOLE) bash test/smoke.sh

audit-tail:
	$(COMPOSE) $(COMPOSE_FILE) exec -T postgres psql -U harness -d harness -c \
		'SELECT seq, type, left(hash,16) AS hash, ts FROM audit_events ORDER BY seq DESC LIMIT 30;'

clean:
	$(COMPOSE) $(COMPOSE_FILE) down --volumes --remove-orphans
