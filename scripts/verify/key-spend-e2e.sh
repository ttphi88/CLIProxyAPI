#!/usr/bin/env bash
# Phi's fork: prove with the real Codex and Claude Code CLIs that a client key
# at its weekly spend limit gets each client's own usage-limit error.
#
# Usage: scripts/verify/key-spend-e2e.sh <path to codex> <path to claude>
#
# Builds the proxy and the mock upstream and starts the proxy with
# CPA_KEY_POLICY_FILE set. Through management it pushes a price book and
# creates a key with a $0.02 weekly limit; one mock call ($0.026) puts the key
# over it. Then each client runs once with that key:
#   - `codex exec --json` must exit non-zero with Codex's usage-limit message
#     naming when to try again, after exactly one POST /v1/responses (Codex
#     never retries usage_limit_reached). Each client is killed after 120 s,
#     which fails the run: a client that retries the refusal never finishes.
#   - `claude -p` must exit non-zero and print the 429 with the key's
#     weekly-limit message.
# The mock upstream must receive nothing from either client. Both clients
# reach nothing else: HOME, CODEX_HOME and CLAUDE_CONFIG_DIR are temporary,
# the key is a fake one only this proxy knows, and their HTTP(S) proxy points
# at a closed port for every host but 127.0.0.1. Prints PASS or FAIL as the
# last line (exit code 0 or 1); evidence stays in $CPA_VERIFY_OUT (default
# ${TMPDIR:-/tmp}/cpa-verify), outside the repo. Needs Go with a C compiler.
# Used by: the dev loop's done checks for weekly spend limits.
set -euo pipefail

CLIENT_KEY=verify-e2e-capped-key
OWNER_KEY=verify-e2e-owner-key # no policy; an empty key list would leave access unconfigured
UPSTREAM_KEY=verify-upstream-key
MGMT_KEY=verify-management-key
MODEL=gpt-5.5
CLIENT_LIMIT=120 # seconds each client may run; both finish in seconds unless they retry
PROXY_ENV=(HTTP_PROXY=http://127.0.0.1:9 HTTPS_PROXY=http://127.0.0.1:9 ALL_PROXY=http://127.0.0.1:9 NO_PROXY=127.0.0.1,localhost
  http_proxy=http://127.0.0.1:9 https_proxy=http://127.0.0.1:9 all_proxy=http://127.0.0.1:9 no_proxy=127.0.0.1,localhost)
pids=()

main() {
  local codex=${1:-} claude=${2:-}
  [[ -n $codex && -x $codex && -n $claude && -x $claude ]] || die "Usage: $0 <path to codex> <path to claude>"
  cd "$(dirname "${BASH_SOURCE[0]}")/../.."
  local label
  label=$(git rev-parse --short HEAD 2>/dev/null || echo nogit)
  [[ -z $(git status --porcelain 2>/dev/null) ]] || label+=-dirty
  OUT=${CPA_VERIFY_OUT:-${TMPDIR:-/tmp}/cpa-verify}/$(date -u +%Y%m%d-%H%M%S)-key-spend-$label
  mkdir -p "$OUT/bin" "$OUT/auths" "$OUT/codex-home" "$OUT/claude-config" "$OUT/home" "$OUT/work"
  echo "Evidence: $OUT"
  echo "Codex: $("$codex" --version)"
  echo "Claude Code: $("$claude" --version)"
  trap cleanup EXIT

  CGO_ENABLED=1 go build -o "$OUT/bin/cpa" ./cmd/server >"$OUT/build.log" 2>&1 &&
    go build -o "$OUT/bin/mock" ./scripts/verify/mockupstream >>"$OUT/build.log" 2>&1 ||
    fail "build (see $OUT/build.log)"

  "$OUT/bin/mock" -port-file "$OUT/mock.port" >"$OUT/mock.log" 2>&1 &
  pids+=($!)
  local i
  for i in $(seq 1 50); do [[ -s $OUT/mock.port ]] && break; sleep 0.1; done
  [[ -s $OUT/mock.port ]] || fail "the mock upstream did not start (see $OUT/mock.log)"
  MOCK=http://127.0.0.1:$(cat "$OUT/mock.port")

  PORT=$(free_port) || fail "no free local port"
  cat >"$OUT/config.yaml" <<EOF
config-version: 8
server:
  host: "127.0.0.1"
  port: $PORT
access:
  api-keys:
    - "$OWNER_KEY"
oauth:
  auth-dir: "$OUT/auths"
observability:
  logs:
    request-log: false
    logging-to-file: false
api-keys:
  codex:
    - name: verify-mock
      base-url: "$MOCK/v1"
      keys:
        - api-key: "$UPSTREAM_KEY"
      models:
        - name: $MODEL
          alias: $MODEL
EOF
  printf '%s\n' '{"schema":1,"keys":{}}' >"$OUT/key-policies.json"
  (cd "$OUT" && CPA_KEY_POLICY_FILE="$OUT/key-policies.json" MANAGEMENT_PASSWORD="$MGMT_KEY" CPA_REQUEST_LOG_DB='' \
    CPA_RESPONSES_WS_IDLE_TIMEOUT='' exec "$OUT/bin/cpa" --config "$OUT/config.yaml" >"$OUT/cpa.log" 2>&1) &
  pids+=($!)
  local code=000
  for i in $(seq 1 60); do
    code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/healthz" || true)
    [[ $code == 200 ]] && break
    sleep 1
  done
  [[ $code == 200 ]] || fail "the proxy did not start (see $OUT/cpa.log)"

  local book='{"version":"e2e-v1","models":{"'$MODEL'":{"usd_per_1m":{"input":1000,"output":2000,"cache_read":0,"cache_write":0}},"gpt-image-2":{"usd_per_1m":{"input":5,"output":40,"cache_read":0,"cache_write":0}}}}'
  code=$(mgmt prices PUT /key-policies/prices "$book")
  [[ $code == 200 ]] || fail "price push answered $code (see $OUT/prices.out)"
  code=$(mgmt create POST /key-policies/keys '{"key":"'"$CLIENT_KEY"'","policy":{"models":{"mode":"all"},"weekly_limit":{"usd":0.02}}}')
  [[ $code == 200 ]] || fail "creating the capped key answered $code (see $OUT/create.out)"
  code=$(curl -sS -o "$OUT/spend.out" -w '%{http_code}' -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
    --data-binary '{"model":"'$MODEL'","input":"spend the limit"}' "http://127.0.0.1:$PORT/v1/responses")
  [[ $code == 200 ]] || fail "the spending call answered $code (see $OUT/spend.out)"
  code=$(curl -sS -o "$OUT/wham.json" -w '%{http_code}' -H "Authorization: Bearer $CLIENT_KEY" "http://127.0.0.1:$PORT/backend-api/wham/usage")
  echo "the key's usage: $(cat "$OUT/wham.json")"
  grep -q '"limit_reached":true' "$OUT/wham.json" || fail "the key is not at its limit (see $OUT/wham.json)"
  local mock_before
  mock_before=$(curl -s "$MOCK/_mock/requests")

  local failed=()
  run_codex "$codex" || failed+=("$REASON")
  run_claude "$claude" || failed+=("$REASON")
  local mock_after
  mock_after=$(curl -s "$MOCK/_mock/requests")
  if [[ $mock_before == "$mock_after" ]]; then
    echo "the mock upstream received no request from either client ($mock_before before, $mock_after after)"
  else
    failed+=("the mock upstream received requests from the clients ($mock_before before, $mock_after after)")
  fi

  if ((${#failed[@]})); then
    printf 'FAIL: %s\n' "${failed[@]}"
    echo "FAIL (evidence: $OUT)"
    exit 1
  fi
  echo "PASS (evidence: $OUT)"
}

# run_codex <codex>: one `codex exec` turn with the capped key over HTTP.
run_codex() {
  cat >"$OUT/codex-home/config.toml" <<EOF
model = "$MODEL"
model_provider = "cpa-verify"
approval_policy = "never"

[model_providers.cpa-verify]
name = "CPA verify"
base_url = "http://127.0.0.1:$PORT/v1"
wire_api = "responses"
env_key = "CPA_VERIFY_CODEX_KEY"
EOF
  local before after status=0
  before=$(responses_posts)
  (cd "$OUT/work" && limited env HOME="$OUT/home" CODEX_HOME="$OUT/codex-home" CPA_VERIFY_CODEX_KEY="$CLIENT_KEY" "${PROXY_ENV[@]}" \
    "$1" exec --json --ephemeral --skip-git-repo-check -s read-only "Say hello." >"$OUT/codex.jsonl" 2>"$OUT/codex.stderr" </dev/null) || status=$?
  after=$(responses_posts)
  echo "codex exit code: $status; POST /v1/responses during the run: $((after - before))"
  echo "codex said: $(grep -ih 'usage limit' "$OUT/codex.jsonl" "$OUT/codex.stderr" | head -n 2)"
  REASON="Codex exited $status (see $OUT/codex.jsonl and codex.stderr)"
  ((status != 0)) || return 1
  REASON="Codex did not show its usage-limit message with the reset time (see $OUT/codex.jsonl)"
  grep -qi "hit your usage limit" "$OUT/codex.jsonl" && grep -qi 'try again at' "$OUT/codex.jsonl" || return 1
  REASON="Codex sent $((after - before)) POST /v1/responses, want 1 (it retried; see $OUT/cpa.log)"
  ((after - before == 1))
}

# run_claude <claude>: one `claude -p` prompt with the capped key.
run_claude() {
  local status=0
  (cd "$OUT/work" && limited env HOME="$OUT/home" CLAUDE_CONFIG_DIR="$OUT/claude-config" ANTHROPIC_BASE_URL="http://127.0.0.1:$PORT" \
    ANTHROPIC_API_KEY="$CLIENT_KEY" DISABLE_AUTOUPDATER=1 DISABLE_TELEMETRY=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 "${PROXY_ENV[@]}" \
    "$1" -p --model "$MODEL" "Say hello." >"$OUT/claude.out" 2>"$OUT/claude.stderr" </dev/null) || status=$?
  echo "claude exit code: $status; it printed: $(head -c 400 "$OUT/claude.out") $(head -c 400 "$OUT/claude.stderr")"
  REASON="Claude Code did not print the 429 rate-limit error with the key's limit (exit $status; see $OUT/claude.out and claude.stderr)"
  ((status != 0)) && cat "$OUT/claude.out" "$OUT/claude.stderr" | grep -qF '(429)' &&
    cat "$OUT/claude.out" "$OUT/claude.stderr" | grep -qF 'reached its weekly usage limit'
}

# limited <command...>: run the command, killed after CLIENT_LIMIT seconds,
# so a client that keeps retrying ends as a failure instead of a hang.
limited() {
  "$@" &
  local pid=$! status=0
  (sleep "$CLIENT_LIMIT" && kill "$pid" 2>/dev/null && echo "killed after ${CLIENT_LIMIT}s: $*" >>"$OUT/limited.log") &
  local dog=$!
  wait "$pid" || status=$?
  kill "$dog" 2>/dev/null || true
  wait "$dog" 2>/dev/null || true
  return "$status"
}

# responses_posts: how many POST /v1/responses CPA has logged.
responses_posts() { grep -c 'POST *"/v1/responses"' "$OUT/cpa.log" || true; }

# mgmt <name> <method> <path> <body>: call /v0/management, save <name>.out, print the status.
mgmt() {
  curl -sS -o "$OUT/$1.out" -w '%{http_code}' -X "$2" -H "Authorization: Bearer $MGMT_KEY" -H 'Content-Type: application/json' \
    --data-binary "$4" "http://127.0.0.1:$PORT/v0/management$3"
}

free_port() {
  local p i
  for i in $(seq 1 50); do
    p=$((20000 + RANDOM % 10000))
    (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null || { echo "$p"; return 0; }
  done
  return 1
}

cleanup() {
  local pid
  for pid in "${pids[@]+"${pids[@]}"}"; do kill "$pid" 2>/dev/null || true; done
  for pid in "${pids[@]+"${pids[@]}"}"; do wait "$pid" 2>/dev/null || true; done
}

fail() {
  echo "FAIL: $*"
  echo "FAIL (evidence: ${OUT:-none})"
  exit 1
}

die() {
  printf 'key-spend-e2e: %s\n' "$@" >&2
  exit 1
}

main "$@"
