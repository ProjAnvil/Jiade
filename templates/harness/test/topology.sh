#!/usr/bin/env bash
# Runtime reachability probes. Requires `make up` and a running Docker daemon.
# Every probe uses the harness binary so it presents the caller's workload SVID.
set -euo pipefail
cd "$(dirname "$0")/.."

COMPOSE="docker compose -f compose.yaml"
PASS=0
FAIL=0

# probe <service> <url> <expect> <proxy> <insecure> <body-substring>
probe() {
  local svc="$1" url="$2" expect="$3" proxy="$4" insecure="${5:-0}" body="${6:-}"
  $COMPOSE exec -T \
    -e HARNESS_PROBE_URL="$url" \
    -e HARNESS_PROBE_EXPECT="$expect" \
    -e HARNESS_PROBE_PROXY="$proxy" \
    -e HARNESS_PROBE_INSECURE="$insecure" \
    -e HARNESS_PROBE_EXPECT_BODY="$body" \
    "$svc" harnessd probe >/dev/null 2>&1
}

reachable() {
  local svc="$1" url="$2" label="$3"
  if probe "$svc" "$url" "2xx" "0"; then
    echo "PASS  $label reachable"
    PASS=$((PASS + 1))
  else
    echo "FAIL  $label expected reachable"
    FAIL=$((FAIL + 1))
  fi
}

blocked() {
  local svc="$1" url="$2" label="$3"
  if probe "$svc" "$url" "2xx" "0"; then
    echo "FAIL  $label expected blocked"
    FAIL=$((FAIL + 1))
  else
    echo "PASS  $label blocked"
    PASS=$((PASS + 1))
  fi
}

denied() {
  local svc="$1" url="$2" label="$3"
  if probe "$svc" "$url" "403" "1"; then
    echo "PASS  $label denied by egress (403)"
    PASS=$((PASS + 1))
  else
    echo "FAIL  $label expected egress 403"
    FAIL=$((FAIL + 1))
  fi
}

echo "== declared flows are reachable =="
reachable gateway https://brain:8080/healthz "gateway -> brain"
reachable gateway https://session:8080/healthz "gateway -> session"
reachable brain   https://policy:8080/healthz "brain -> policy"
reachable policy  https://sandbox-manager:8080/healthz "policy -> sandbox-manager"
reachable policy  https://artifact:8080/healthz "policy -> artifact"
reachable console https://telemetry:8080/healthz "console -> telemetry"
reachable console https://identity:8080/healthz "console -> identity"
reachable secrets-broker https://identity:8080/v1/identity/status "secrets-broker -> identity"

echo "== workload SVID is mandatory on peer APIs =="
if probe gateway https://telemetry:8080/api/v1/overview "401" "0" "1"; then
  echo "PASS  telemetry rejects a request without an SVID (401)"
  PASS=$((PASS + 1))
else
  echo "FAIL  telemetry accepted a request without an SVID"
  FAIL=$((FAIL + 1))
fi

echo "== undeclared flows are blocked =="
blocked sandbox-1 https://session:8080/healthz "sandbox-1 -> session"
blocked sandbox-1 https://brain:8080/healthz "sandbox-1 -> brain"
blocked brain     https://sandbox-1:8080/healthz "brain -> sandbox-1"
blocked brain     https://artifact:8080/healthz "brain -> artifact"
blocked gateway   https://sandbox-1:8080/healthz "gateway -> sandbox-1"
blocked session   https://artifact:8080/healthz "session -> artifact"
blocked brain     https://egress-gateway:3128/healthz "brain -> egress-gateway"
blocked brain     https://example.com "brain -> internet"

echo "== durable state and WORM =="
if $COMPOSE exec -T console harnessd worm-probe >/dev/null 2>&1; then
  echo "PASS  WORM store refuses overwrite (409)"
  PASS=$((PASS + 1))
else
  echo "FAIL  WORM overwrite was accepted"
  FAIL=$((FAIL + 1))
fi

echo "== SVID revocation blocks a workload =="
TARGET=spiffe://harness.local/fixture/mock-upstream
curl -sS --max-time 20 -X POST http://localhost:18081/api/v1/revoke \
  -H 'Content-Type: application/json' \
  -d "{\"spiffe_id\":\"$TARGET\",\"reason\":\"topology test\"}" >/dev/null
sleep 7
if probe mock-upstream https://telemetry:8080/api/v1/overview "2xx" "0" "0"; then
  echo "FAIL  revoked workload still reached telemetry"
  FAIL=$((FAIL + 1))
else
  echo "PASS  revoked workload cannot obtain or present a valid SVID"
  PASS=$((PASS + 1))
fi
curl -sS --max-time 20 -X POST http://localhost:18081/api/v1/unrevoke \
  -H 'Content-Type: application/json' \
  -d "{\"spiffe_id\":\"$TARGET\"}" >/dev/null
sleep 7
if probe mock-upstream https://telemetry:8080/api/v1/overview "2xx" "0" "0"; then
  echo "PASS  unrevoked workload can reach telemetry again"
  PASS=$((PASS + 1))
else
  echo "FAIL  unrevoked workload still blocked"
  FAIL=$((FAIL + 1))
fi

echo "== HTTPS credential injection =="
if probe policy https://mock-upstream/ "2xx" "1" "0" '"authorization":"Bearer'; then
  echo "PASS  egress injected a short-lived credential into an intercepted TLS request"
  PASS=$((PASS + 1))
else
  echo "FAIL  HTTPS credential injection did not reach the upstream"
  FAIL=$((FAIL + 1))
fi

echo "== egress is default-deny =="
denied model-router http://example.org/ "non-allowlisted domain"
denied policy       http://169.254.169.254/latest/meta-data/ "cloud metadata"
denied policy       http://192.168.1.1/ "private address"

if [[ "${HARNESS_TEST_INTERNET:-0}" == "1" ]]; then
  if probe model-router http://example.com/ "2xx" "1"; then
    echo "PASS  allowlisted example.com reachable"
    PASS=$((PASS + 1))
  else
    echo "FAIL  allowlisted example.com not reachable"
    FAIL=$((FAIL + 1))
  fi
fi

echo "topology: $PASS passed, $FAIL failed"
[[ "$FAIL" -eq 0 ]]
