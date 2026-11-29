#!/usr/bin/env bash
# Static policy verification. No Docker daemon required.
set -euo pipefail
cd "$(dirname "$0")/.."

go run ./cmd/policygen -check
docker compose -f compose.yaml config --quiet

echo "policy-check OK"
