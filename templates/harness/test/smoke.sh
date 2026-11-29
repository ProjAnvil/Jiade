#!/usr/bin/env bash
# End-to-end smoke: one task through console -> gateway -> brain -> policy ->
# warm-pool sandbox, then verify session replay, audit evidence, telemetry and
# the warm pool. The browser-facing endpoint is the console on 18081.
set -euo pipefail
cd "$(dirname "$0")/.."

CONSOLE="${CONSOLE:-http://localhost:18081}"
COMPOSE="docker compose -f compose.yaml"

response=$(curl -sS --max-time 60 -X POST "$CONSOLE/api/v1/tasks" \
  -H 'Content-Type: application/json' \
  -d '{"input":"run echo harness-ok"}')
echo "task: $response"

session_id=$(printf '%s' "$response" | python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])')
printf '%s' "$response" | python3 -c '
import json, sys
data = json.load(sys.stdin)
assert data["status"] == "completed", data
assert "harness dev task completed" in data["output"], data
assert data["steps"] >= 4, data
'

echo "== session replay =="
replay=$(curl -sS --max-time 20 "$CONSOLE/api/v1/sessions/$session_id")
printf '%s' "$replay" | python3 -c '
import json, sys
events = json.load(sys.stdin).get("events") or []
types = [e.get("type") for e in events]
for expected in ("task.received", "task.completed"):
    assert expected in types, types
print("session events:", types)
'

echo "== audit evidence (PostgreSQL) =="
audit_types=$($COMPOSE exec -T postgres psql -U harness -d harness -At -c 'SELECT type FROM audit_events;')
printf '%s' "$audit_types" | python3 -c '
import sys
types = [x.strip() for x in sys.stdin if x.strip()]
for expected in ("gateway.task", "policy.decision", "sandbox.exec", "sandbox.claim", "brain.task"):
    assert expected in types, types
print("audit types:", sorted(set(types)))
'

echo "== monitoring =="
# Heartbeats are emitted every 10 seconds. Wait until the collector has seen
# all workloads after a cold start, otherwise the topology view is partial.
for _ in $(seq 1 20); do
  count=$(curl -sS --max-time 10 "$CONSOLE/api/v1/overview" | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("services") or []))' 2>/dev/null || echo 0)
  if [ "$count" -ge 20 ]; then break; fi
  sleep 2
done
overview=$(curl -sS --max-time 20 "$CONSOLE/api/v1/overview")
printf '%s' "$overview" | python3 -c '
import json, sys
d = json.load(sys.stdin)
services = d.get("services") or []
metrics = d.get("metrics") or {}
pool = d.get("pool") or {}
spans = d.get("spans") or []
decisions = d.get("decisions") or []
assert len(services) >= 10, len(services)
assert metrics.get("tasks", 0) >= 1, metrics
assert metrics.get("model_calls", 0) >= 2, metrics
assert metrics.get("policy_decisions", 0) >= 1, metrics
assert metrics.get("sandbox_exec", 0) >= 1, metrics
assert pool.get("ready", 0) >= 1, pool
assert len(spans) >= 1
assert len(decisions) >= 1
print("services:", len(services), "| spans:", len(spans), "| decisions:", len(decisions))
print("metrics:", json.dumps(metrics, sort_keys=True))
'

echo "== durable PostgreSQL state =="
chain=$(curl -sS --max-time 20 "$CONSOLE/api/v1/audit-chain")
printf '%s' "$chain" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("backend") == "postgres", d
assert d.get("events", 0) >= 1, d
assert len(d.get("head_hash", "")) == 64, d
print("audit chain:", d["events"], "events, head", d["head_hash"][:12])
'

echo "== WORM objects =="
worm=$(curl -sS --max-time 20 "$CONSOLE/api/v1/worm")
printf '%s' "$worm" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert len(d.get("objects") or []) >= 1, d
assert len(d.get("head_hash") or "") == 64, d
print("WORM objects:", len(d["objects"]), "head", d["head_hash"][:12])
'

echo "== MCP usage evidence =="
mcp=$(curl -sS --max-time 30 -X POST "$CONSOLE/api/v1/mcp" \
  -H 'Content-Type: application/json' \
  -d '{"tool":"echo","arguments":{"text":"harness-mcp-ok"}}')
printf '%s' "$mcp" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("status") == "completed", d
assert "harness-mcp-ok" in d.get("output", ""), d
print("MCP output:", d["output"])
'
sleep 2
curl -sS --max-time 20 "$CONSOLE/api/v1/overview" | python3 -c '
import json, sys
d = json.load(sys.stdin)
names = [x.get("type") for x in (d.get("decisions") or [])]
spans = [x.get("name") for x in (d.get("spans") or [])]
assert "mcp.usage" in names or "mcp.proxy" in names or "mcp.usage" in spans or "mcp.proxy" in spans, (names, spans)
print("MCP evidence present")
'

echo "== HITL approval via langgraph interrupt =="
hitl=$(curl -sS --max-time 60 -X POST "$CONSOLE/api/v1/tasks" \
  -H 'Content-Type: application/json' \
  -d '{"input":"publish artifact demo"}')
printf '%s' "$hitl" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("status") == "approval_required", d
assert d.get("approval_id", "").startswith("appr-"), d
print("approval requested:", d["approval_id"])
'
approval_id=$(printf '%s' "$hitl" | python3 -c 'import json,sys; print(json.load(sys.stdin)["approval_id"])')
thread_id=$(printf '%s' "$hitl" | python3 -c 'import json,sys; print(json.load(sys.stdin)["thread_id"])')

curl -sS --max-time 20 "$CONSOLE/api/v1/approvals" | python3 -c '
import json, sys
rows = json.load(sys.stdin).get("approvals") or []
assert any(x.get("status") == "pending" for x in rows), rows
print("pending approvals:", len(rows))
'

decided=$(curl -sS --max-time 60 -X POST "$CONSOLE/api/v1/approvals/$approval_id/decision" \
  -H 'Content-Type: application/json' -d '{"decision":"approve"}')
printf '%s' "$decided" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("status") == "completed", d
print("resume output:", d.get("output"))
'
artifacts=$($COMPOSE exec -T postgres psql -U harness -d harness -At -c \
  "SELECT count(*) FROM artifacts WHERE name='approved.txt';")
if [ "$artifacts" -ge 1 ]; then
  echo "PASS  approved publish reached the artifact store ($artifacts rows)"
else
  echo "FAIL  approved publish did not reach the artifact store"
  exit 1
fi
curl -sS --max-time 20 "$CONSOLE/api/v1/overview" | python3 -c '
import json, sys
d = json.load(sys.stdin)
types = [x.get("type") for x in (d.get("decisions") or [])]
assert "approval.decision" in types, types
print("approval decision evidence present")
'

echo "== durable checkpoint history =="
curl -sS --max-time 20 "$CONSOLE/api/v1/checkpoints/$thread_id" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("count", 0) >= 1, d
print("checkpoints:", d["count"])
'

echo "== tenant isolation =="
code=$(curl -sS -o /dev/null -w '%{http_code}' --max-time 20 \
  "$CONSOLE/api/v1/sessions/$session_id?tenant=intruder")
if [ "$code" = "403" ]; then
  echo "PASS  cross-tenant session read returned 403"
else
  echo "FAIL  cross-tenant read returned $code"
  exit 1
fi
curl -sS --max-time 20 "$CONSOLE/api/v1/tenants" | python3 -c '
import json, sys
rows = json.load(sys.stdin).get("tenants") or []
assert any(x.get("tenant") == "default" for x in rows), rows
print("tenant budget rows:", len(rows))
'

echo "== sandbox suspend and resume =="
curl -sS --max-time 20 -X POST "$CONSOLE/api/v1/sandboxes/sandbox-1/suspend" | python3 -c '
import json, sys; d = json.load(sys.stdin); assert d.get("suspended") is True, d
'
curl -sS --max-time 20 "$CONSOLE/api/v1/pool" | python3 -c '
import json, sys; d = json.load(sys.stdin); assert d.get("suspended") == 1, d
print("pool suspended:", d["suspended"])
'
curl -sS --max-time 20 -X POST "$CONSOLE/api/v1/sandboxes/sandbox-1/resume" | python3 -c '
import json, sys; d = json.load(sys.stdin); assert d.get("suspended") is False, d
'
curl -sS --max-time 20 "$CONSOLE/api/v1/pool" | python3 -c '
import json, sys; d = json.load(sys.stdin); assert d.get("suspended") == 0, d
print("pool resumed, ready:", d["ready"])
'

echo "== SVID revocation =="
curl -sS --max-time 20 -X POST "$CONSOLE/api/v1/revoke" \
  -H 'Content-Type: application/json' \
  -d '{"spiffe_id":"spiffe://harness.local/fixture/mock-upstream","reason":"smoke test"}' | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert len(d.get("revoked_serials") or []) >= 1, d
print("revoked serials:", len(d["revoked_serials"]))
'
sleep 2
curl -sS --max-time 20 "$CONSOLE/api/v1/crl" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert len(d.get("revoked_serials") or []) >= 1, d
print("CRL entries:", len(d["revoked_serials"]))
'

echo "== workload identity =="
printf '%s' "$overview" | python3 -c '
import json, sys
d = json.load(sys.stdin)
identity = d.get("identity") or {}
assert identity.get("spiffe_id", "").startswith("spiffe://harness.local/"), identity
assert identity.get("ttl_seconds") == 300, identity
print("identity:", identity)
'

echo "smoke OK (session $session_id)"
