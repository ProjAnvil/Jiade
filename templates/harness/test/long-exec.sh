#!/usr/bin/env bash
# Long-running sandbox commands: async submit, log cursor, workspace
# persistence and kill. Requires a running stack.
set -euo pipefail
CONSOLE=${CONSOLE:-http://localhost:18081}
SESSION="long-exec-$$"

start_job() {
  local payload="$1"
  curl -sS --max-time 20 -X POST "$CONSOLE/api/v1/exec" \
    -H 'Content-Type: application/json' -d "$payload"
}

poll_job() {
  local job="$1" unit="$2" cursor="${3:-0}"
  curl -sS --max-time 20 "$CONSOLE/api/v1/exec/$job?unit_id=$unit&cursor=$cursor"
}

wait_done() {
  local job="$1" unit="$2" limit="${3:-60}" i=0 out=''
  while [ "$i" -lt "$limit" ]; do
    out=$(poll_job "$job" "$unit")
    status=$(printf '%s' "$out" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("status",""))')
    if [ "$status" != "running" ]; then
      printf '%s' "$out"
      return 0
    fi
    i=$((i + 1))
    sleep 1
  done
  echo "job $job did not finish in ${limit}s" >&2
  return 1
}

echo "== sleep 20s as a background job =="
created=$(start_job "{\"argv\":[\"sleep\",\"20\"],\"session_id\":\"$SESSION\"}")
printf '%s' "$created" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("status") == "running", d
assert d.get("job_id", "").startswith("job-"), d
print("job:", d["job_id"], "unit:", d["unit_id"], "status:", d["status"])
'
job=$(printf '%s' "$created" | python3 -c 'import json,sys; print(json.load(sys.stdin)["job_id"])')
unit=$(printf '%s' "$created" | python3 -c 'import json,sys; print(json.load(sys.stdin)["unit_id"])')

poll_start=$(python3 -c 'import time; print(time.time())')
mid=$(poll_job "$job" "$unit")
poll_end=$(python3 -c 'import time; print(time.time())')
printf '%s' "$mid" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("status") == "running", d
print("poll during run:", d["status"])
'
python3 -c "elapsed=float('$poll_end')-float('$poll_start'); assert elapsed < 5, elapsed; print('poll latency', round(elapsed,2), 's; no blocking HTTP call')"

result=$(wait_done "$job" "$unit" 45)
printf '%s' "$result" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("status") == "completed", d
assert d.get("exit_code") == 0, d
assert d.get("duration_ms", 0) >= 19000, d
print("completed in", d["duration_ms"], "ms; next_cursor", d["next_cursor"])
'

echo "== workspace persists across calls in one session =="
w=$(start_job "{\"argv\":[\"echo\",\"harness-state\"],\"session_id\":\"$SESSION\",\"write_stdout_to\":\"note.txt\"}")
wj=$(printf '%s' "$w" | python3 -c 'import json,sys; print(json.load(sys.stdin)["job_id"])')
wu=$(printf '%s' "$w" | python3 -c 'import json,sys; print(json.load(sys.stdin)["unit_id"])')
wait_done "$wj" "$wu" 20 >/dev/null
r=$(start_job "{\"argv\":[\"cat\",\"note.txt\"],\"session_id\":\"$SESSION\"}")
rj=$(printf '%s' "$r" | python3 -c 'import json,sys; print(json.load(sys.stdin)["job_id"])')
ru=$(printf '%s' "$r" | python3 -c 'import json,sys; print(json.load(sys.stdin)["unit_id"])')
out=$(wait_done "$rj" "$ru" 20)
printf '%s' "$out" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert "harness-state" in d.get("stdout", ""), d
print("read back:", d["stdout"].strip())
'

echo "== log cursor is stable =="
first=$(poll_job "$rj" "$ru" 0)
second=$(poll_job "$rj" "$ru" 0)
printf '%s' "$first" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("cursor") == 0, d
assert d.get("next_cursor", 0) > 0, d
print("cursor", d["cursor"], "->", d["next_cursor"])
'
[ "$first" = "$second" ] && echo "PASS  repeated cursor=0 returns the same chunk"

echo "== kill a running job =="
k=$(start_job "{\"argv\":[\"sleep\",\"60\"],\"session_id\":\"$SESSION-kill\"}")
kj=$(printf '%s' "$k" | python3 -c 'import json,sys; print(json.load(sys.stdin)["job_id"])')
ku=$(printf '%s' "$k" | python3 -c 'import json,sys; print(json.load(sys.stdin)["unit_id"])')
curl -sS --max-time 20 -X POST "$CONSOLE/api/v1/exec/$kj/kill?unit_id=$ku" >/dev/null
killed=$(wait_done "$kj" "$ku" 15)
printf '%s' "$killed" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d.get("status") in ("killed", "failed", "completed"), d
print("kill result:", d["status"])
'

echo "long-exec OK (session $SESSION)"
