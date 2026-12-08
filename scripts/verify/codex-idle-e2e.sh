#!/usr/bin/env bash
# Phi's fork: prove with a real Codex that an idle close of its Responses
# WebSocket costs it nothing but a reconnect.
#
# Usage: scripts/verify/codex-idle-e2e.sh <path to codex>
#
# Builds the proxy and the mock upstream, starts them with
# CPA_RESPONSES_WS_IDLE_TIMEOUT=2s, and runs one `codex exec --json` turn
# through them with a temporary CODEX_HOME whose provider has
# supports_websockets = true. The mock's first answer asks Codex to run
# "sleep 5", during which CPA closes the idle socket; its second answer ends
# the turn. Codex reaches nothing else: HOME and CODEX_HOME are temporary and
# its HTTP proxy points at a closed port for every host but 127.0.0.1.
#
# PASS needs: Codex exits 0 and prints the mock's final text, its --json
# output has no error or turn.failed event, and CPA's log shows the idle close
# of a connected socket followed by a new "client connected" for the second
# model request. Prints PASS or FAIL as the last line (exit code 0 or 1);
# evidence stays in $CPA_VERIFY_OUT (default ${TMPDIR:-/tmp}/cpa-verify),
# outside the repo. Needs Go with a C compiler. Used by: the dev loop's done
# checks for the idle close.
set -euo pipefail

CLIENT_KEY=verify-client-key
UPSTREAM_KEY=verify-upstream-key
FINAL_TEXT="verify codex idle done" # the mock's codexDone
# Codex's catalog gives gpt-5.5 its direct tools, so the request carries
# exec_command; its newer models wrap every tool in code mode.
MODEL=gpt-5.5
pids=()

main() {
  local codex=${1:-}
  [[ -n $codex && -x $codex ]] || die "Usage: $0 <path to codex>"
  cd "$(dirname "${BASH_SOURCE[0]}")/../.."
  local label
  label=$(git rev-parse --short HEAD 2>/dev/null || echo nogit)
  [[ -z $(git status --porcelain 2>/dev/null) ]] || label+=-dirty
  OUT=${CPA_VERIFY_OUT:-${TMPDIR:-/tmp}/cpa-verify}/$(date -u +%Y%m%d-%H%M%S)-codex-idle-$label
  mkdir -p "$OUT/bin" "$OUT/auths" "$OUT/codex-home" "$OUT/home" "$OUT/work"
  echo "Evidence: $OUT"
  echo "Codex: $("$codex" --version)"
  trap cleanup EXIT

  CGO_ENABLED=1 go build -o "$OUT/bin/cpa" ./cmd/server >"$OUT/build.log" 2>&1 &&
    go build -o "$OUT/bin/mock" ./scripts/verify/mockupstream >>"$OUT/build.log" 2>&1 ||
    fail "build (see $OUT/build.log)"

  "$OUT/bin/mock" -port-file "$OUT/mock.port" >"$OUT/mock.log" 2>&1 &
  pids+=($!)
  local i
  for i in $(seq 1 50); do [[ -s $OUT/mock.port ]] && break; sleep 0.1; done
  [[ -s $OUT/mock.port ]] || fail "the mock upstream did not start (see $OUT/mock.log)"

  local port
  port=$(free_port) || fail "no free local port"
  cat >"$OUT/config.yaml" <<EOF
config-version: 8
server:
  host: "127.0.0.1"
  port: $port
access:
  api-keys:
    - "$CLIENT_KEY"
oauth:
  auth-dir: "$OUT/auths"
observability:
  logs:
    request-log: false
    logging-to-file: false
api-keys:
  codex:
    - name: verify-mock
      base-url: "http://127.0.0.1:$(cat "$OUT/mock.port")/v1"
      keys:
        - api-key: "$UPSTREAM_KEY"
      models:
        - name: $MODEL
          alias: $MODEL
EOF
  (cd "$OUT" && CPA_RESPONSES_WS_IDLE_TIMEOUT=2s CPA_KEY_POLICY_FILE='' CPA_REQUEST_LOG_DB='' \
    exec "$OUT/bin/cpa" --config "$OUT/config.yaml" >"$OUT/cpa.log" 2>&1) &
  pids+=($!)
  local code=000
  for i in $(seq 1 60); do
    code=$(curl -s -o "$OUT/models.json" -w '%{http_code}' -H "Authorization: Bearer $CLIENT_KEY" "http://127.0.0.1:$port/v1/models" || true)
    [[ $code == 200 ]] && break
    sleep 1
  done
  [[ $code == 200 ]] || fail "the proxy did not answer /v1/models (got $code; see $OUT/cpa.log)"
  grep -q "\"id\":\"$MODEL\"" "$OUT/models.json" || fail "the proxy does not list $MODEL (see $OUT/models.json)"

  cat >"$OUT/codex-home/config.toml" <<EOF
model = "$MODEL"
model_provider = "cpa-verify"
approval_policy = "never"

[model_providers.cpa-verify]
name = "CPA verify"
base_url = "http://127.0.0.1:$port/v1"
wire_api = "responses"
env_key = "CPA_VERIFY_CODEX_KEY"
supports_websockets = true
EOF

  local status=0
  (cd "$OUT/work" && env HOME="$OUT/home" CODEX_HOME="$OUT/codex-home" CPA_VERIFY_CODEX_KEY="$CLIENT_KEY" \
    HTTP_PROXY=http://127.0.0.1:9 HTTPS_PROXY=http://127.0.0.1:9 ALL_PROXY=http://127.0.0.1:9 NO_PROXY=127.0.0.1,localhost \
    http_proxy=http://127.0.0.1:9 https_proxy=http://127.0.0.1:9 all_proxy=http://127.0.0.1:9 no_proxy=127.0.0.1,localhost \
    "$codex" exec --json --ephemeral --skip-git-repo-check -s read-only -o "$OUT/last-message.txt" \
    "verify-codex-shell: run the sleep command, then report." >"$OUT/codex.jsonl" 2>"$OUT/codex.stderr" </dev/null) || status=$?
  sleep 1 # let CPA log the second socket's lines

  local failed=()
  echo "codex exit code: $status"
  ((status == 0)) || failed+=("Codex exited $status (see $OUT/codex.stderr)")
  if grep -qF "$FINAL_TEXT" "$OUT/codex.jsonl" && grep -qF "$FINAL_TEXT" "$OUT/last-message.txt"; then
    echo "Codex printed the mock's final text: $FINAL_TEXT"
  else
    failed+=("Codex did not print \"$FINAL_TEXT\" (see $OUT/codex.jsonl)")
  fi
  if grep -Eq '"type":"(error|turn\.failed)"' "$OUT/codex.jsonl"; then
    failed+=("Codex's --json output has an error event: $(grep -E '"type":"(error|turn\.failed)"' "$OUT/codex.jsonl" | head -n 3)")
  else
    echo "Codex's --json output has no error or turn.failed event"
  fi
  if grep -q '"name":"exec_command"\|"command_execution"' "$OUT/codex.jsonl"; then
    echo "Codex ran the shell command"
  else
    failed+=("Codex did not run the shell command (see $OUT/codex.jsonl)")
  fi
  local order
  if order=$(idle_close_order "$OUT/cpa.log"); then
    echo "$order"
  else
    failed+=("CPA's log lacks connected -> idle close -> connected again: $order (see $OUT/cpa.log)")
  fi
  grep -E 'client connected|idle close|session closing' "$OUT/cpa.log" >"$OUT/cpa-socket-lines.log" || true

  if ((${#failed[@]})); then
    printf 'FAIL: %s\n' "${failed[@]}"
    echo "FAIL (evidence: $OUT)"
    exit 1
  fi
  echo "PASS (evidence: $OUT)"
}

# idle_close_order <cpa.log>: a socket that connected is closed for idleness,
# and another socket connects after that close.
idle_close_order() {
  awk '
    /responses websocket: client connected id=/ {
      match($0, /id=[^ ]+/); id = substr($0, RSTART + 3, RLENGTH - 3)
      if (closed != "") { print "idle close of " closed ", then client connected id=" id; found = 1; exit }
      connected[id] = 1
    }
    /responses websocket: idle close id=/ {
      match($0, /id=[^ ]+/); id = substr($0, RSTART + 3, RLENGTH - 3)
      if (closed == "" && (id in connected)) closed = id
    }
    END {
      if (!found) { print (closed == "" ? "no idle close of a connected socket" : "idle close of " closed " but no client connected after it"); exit 1 }
    }' "$1"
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
  printf 'codex-idle-e2e: %s\n' "$@" >&2
  exit 1
}

main "$@"
