#!/usr/bin/env bash
# Phi's fork: prove the fork's behaviour with one command, for people and agents.
#
# Usage: scripts/custom-verify.sh [check|smoke|all]   (default: all)
#   check  gofmt, go vet and tests for the fork's code, and a build of ./cmd/...
#   smoke  Start the real proxy against a local mock upstream with
#          CPA_REQUEST_LOG_DB set, send requests through it, and read them back
#          with reqlog: bodies rebuild byte for byte, keys are masked, a failed
#          request keeps the upstream error, and each Responses WebSocket turn
#          gets its own WS row, and each call leaves a calls row. Then start a second proxy with
#          CPA_KEY_POLICY_FILE set and check client-key policies: model lists,
#          quota reserves (also across a restart), route refusals, key lifecycle
#          and a missing policy file. Then a spend proxy (key policies,
#          passthrough-headers on, Codex and Claude mock accounts) checks
#          weekly spend limits: the price push, the key's limit headers in
#          place of the account's, Claude and Codex refusals at the limit over
#          HTTP and WebSocket, unpriced models, both usage endpoints, reset,
#          rotation, a restart and the schema 1 and 2 rules. Then start a
#          proxy with CPA_RESPONSES_WS_IDLE_TIMEOUT=2s and check that it closes
#          silent Responses WebSockets, and only those. Last, generate the synthetic
#          fixture into a read-only folder and check reqlog-api on it: docs,
#          the SQL guard, row caps, thread turns and stored parts, that it
#          wrote nothing, and that it refuses the old key file. No accounts or
#          network needed.
#
# Prints one PASS or FAIL line per check and ends with "RESULT: PASS" or
# "RESULT: FAIL" and the evidence folder; exit code 0 means every check passed.
# Evidence (logs, request bodies, responses, the SQLite file) stays in
# $CPA_VERIFY_OUT (default ${TMPDIR:-/tmp}/cpa-verify), one folder per run.
# Without a local Go toolchain and C compiler, or with CPA_VERIFY_CONTAINER=1,
# the script runs itself inside golang:1.26-bookworm with podman or docker.
# Used by: AGENTS.md (section "Verification"), the vault's dev-loop and
# review-loop skills.
set -euo pipefail

FLAKY='^TestServerResponsesWebsocketReauthorizesEachTurn$' # same list as custom-update.sh
CLIENT_KEY=verify-client-key
UPSTREAM_KEY=verify-upstream-key
MGMT_KEY=verify-management-key
KP_OWNER=verify-kp-owner         # key-policy proxy: no policy
KP_GUEST=verify-kp-guest         # kp-model-x only
KP_RESERVE=verify-kp-reserve     # both models, 20% weekly reserve
KP_ROT_OLD=verify-kp-rotate-old  # created, rotated and deleted through management
KP_ROT_NEW=verify-kp-rotate-new
KS_OWNER=verify-ks-owner         # spend proxy: no policy
KS_PLAIN=verify-ks-plain         # a policy without weekly_limit
KS_CAP=verify-ks-cap             # weekly_limit $0.10; each mock call costs $0.026
KS_CAP2=verify-ks-cap2           # weekly_limit $10, for the unpriced models
KS_CAP_NEW=verify-ks-cap-new     # KS_CAP rotated
API_TZ=Asia/Bangkok              # east of UTC: a local day differs from the UTC day
failures=0
pids=()

main() {
  local mode=${1:-all}
  case $mode in
    check | smoke | all) ;;
    -h | --help) sed -n '2,28p' "$0"; return 0 ;;
    *) die "Unknown mode $mode. Use check, smoke or all." ;;
  esac
  cd "$(dirname "${BASH_SOURCE[0]}")/.."

  local base=${CPA_VERIFY_OUT:-${TMPDIR:-/tmp}/cpa-verify}
  if [[ -z ${CPA_VERIFY_IN_CONTAINER:-} ]] && { [[ -n ${CPA_VERIFY_CONTAINER:-} ]] || ! native_go; }; then
    run_in_container "$base" "$mode"
    return
  fi

  OUT=$base/$(date -u +%Y%m%d-%H%M%S)-$(commit_label)
  mkdir -p "$OUT"
  SHOW=$OUT # the evidence path as the caller sees it, also when run in a container
  [[ -z ${CPA_VERIFY_HOST_OUT:-} ]] || SHOW=$CPA_VERIFY_HOST_OUT/${OUT##*/}
  echo "Evidence: $SHOW"
  if [[ $mode == check || $mode == all ]]; then check; fi
  if [[ $mode == smoke || $mode == all ]]; then smoke; fi

  if ((failures)); then
    echo "RESULT: FAIL ($failures failed, evidence: $SHOW)"
    return 1
  fi
  echo "RESULT: PASS (evidence: $SHOW)"
}

native_go() {
  command -v go >/dev/null && { command -v cc >/dev/null || command -v gcc >/dev/null || command -v clang >/dev/null; }
}

commit_label() {
  local c
  c=$(git -c safe.directory='*' rev-parse --short HEAD 2>/dev/null) || { echo nogit; return; }
  [[ -z $(git -c safe.directory='*' status --porcelain 2>/dev/null) ]] || c+=-dirty
  echo "$c"
}

run_in_container() {
  local base=$1 mode=$2 engine
  engine=$(command -v podman || command -v docker) || die "No Go toolchain with a C compiler, and neither podman nor docker is installed."
  mkdir -p "$base"
  echo "Running inside golang:1.26-bookworm with $engine."
  "$engine" run --rm -v "$PWD":/src:Z -w /src -v "$base":/out:Z \
    -e GOFLAGS=-buildvcs=false -e CPA_VERIFY_IN_CONTAINER=1 -e CPA_VERIFY_OUT=/out -e CPA_VERIFY_HOST_OUT="$base" \
    -v cpa-gomod:/go/pkg/mod -v cpa-gobuild:/root/.cache/go-build golang:1.26-bookworm \
    bash scripts/custom-verify.sh "$mode"
}

# step <name> <command...>: run a command, log its output, print PASS or FAIL.
step() {
  local name=$1
  shift
  if "$@" >>"$OUT/check.log" 2>&1; then
    echo "PASS check: $name"
  else
    echo "FAIL check: $name (see $SHOW/check.log)"
    failures=$((failures + 1))
  fi
}

check() {
  local fork=(internal/reqlogdb internal/logging/request_logger_sqlite.go cmd/reqlog scripts/verify
    internal/keypolicy sdk/cliproxy/auth/account_gate.go sdk/cliproxy/auth/account_gate_keyreserve_test.go
    sdk/api/handlers/key_policy.go sdk/api/handlers/key_policy_test.go internal/api/server_keypolicy.go
    internal/api/server_keypolicy_test.go internal/api/handlers/management/key_policy_keys.go
    sdk/api/handlers/openai/openai_responses_websocket_idle.go sdk/api/handlers/openai/openai_responses_websocket_idle_test.go
    internal/logging/request_logger_sqlite_ws.go internal/logging/request_logger_sqlite_ws_test.go
    internal/logging/request_logger_sqlite_calls.go internal/logging/request_logger_sqlite_calls_test.go
    internal/api/request_log_calls.go internal/api/request_log_calls_test.go sdk/cliproxy/usage/session_ids.go
    sdk/cliproxy/usage/session_ids_test.go internal/redisqueue/plugin.go internal/reqlogapi cmd/reqlog-api
    internal/keyspend sdk/cliproxy/usage/accounting_sink.go sdk/cliproxy/usage/accounting_sink_test.go
    sdk/api/handlers/key_spend.go sdk/api/handlers/openai/openai_responses_websocket_keyspend.go
    sdk/api/handlers/key_spend_test.go sdk/api/handlers/websocket_sessions.go sdk/api/handlers/websocket_sessions_test.go sdk/api/handlers/gemini/key_spend_test.go
    sdk/api/handlers/openai/openai_responses_websocket_keyspend_test.go sdk/cliproxy/auth/key_spend_models.go
    sdk/cliproxy/auth/key_spend_models_test.go internal/api/server_keyspend_test.go)
  gofmt_clean() {
    local bad
    bad=$(gofmt -l "${fork[@]}")
    [[ -z $bad ]] || { echo "Not gofmt-formatted: $bad"; return 1; }
  }
  export CGO_ENABLED=1
  step "gofmt on the fork's code" gofmt_clean
  step "go vet on the fork's packages" go vet ./internal/reqlogdb/ ./cmd/reqlog/ ./scripts/verify/... ./internal/keypolicy/ \
    ./internal/reqlogapi/... ./cmd/reqlog-api/ ./internal/keyspend/
  step "go test reqlogdb, logging, api" go test -skip "$FLAKY" ./internal/reqlogdb/ ./internal/logging/ ./internal/api/...
  step "go test keypolicy, keyspend, handlers, auth key reserve, spend on Gemini and duplex" go_test_keypolicy
  step "go test Responses WebSocket idle close" go test -run IdleClose ./sdk/api/handlers/openai/
  step "go test calls, session rule, Redis feed, reqlog-api, reqlog backfill" \
    go test ./internal/reqlogapi/... ./sdk/cliproxy/usage/ ./internal/redisqueue/ ./cmd/reqlog/
  step "go build ./cmd/..." go build -o /dev/null ./cmd/...
  step "go build ./cmd/server without CGO" env CGO_ENABLED=0 go build -o /dev/null ./cmd/server
}

go_test_keypolicy() {
  go test ./internal/keypolicy/ ./internal/keyspend/ ./sdk/api/handlers/ && go test -run 'KeyReserve|BillingModels' ./sdk/cliproxy/auth/ &&
    go test -run CappedKey ./sdk/api/handlers/gemini/ && go test -run 'DuplexTurn|DuplexSocket' ./sdk/api/handlers/openai/
}

# expect <description> <command...>: a smoke assertion.
expect() {
  local name=$1
  shift
  if "$@" >>"$OUT/smoke.log" 2>&1; then
    echo "PASS smoke: $name"
  else
    echo "FAIL smoke: $name (see $SHOW/smoke.log)"
    failures=$((failures + 1))
  fi
}

cleanup() {
  local pid
  for pid in "${pids[@]+"${pids[@]}"}"; do kill "$pid" 2>/dev/null || true; done
  for pid in "${pids[@]+"${pids[@]}"}"; do wait "$pid" 2>/dev/null || true; done
  [[ -z ${API_FIX:-} ]] || chmod -R u+w "$API_FIX" # the evidence folder stays removable
}

free_port() {
  local p i
  for i in $(seq 1 50); do
    p=$((20000 + RANDOM % 10000))
    (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null || { echo "$p"; return 0; }
  done
  return 1
}

sha256_hex() {
  if command -v sha256sum >/dev/null; then printf '%s' "$1" | sha256sum | cut -d' ' -f1; else printf '%s' "$1" | shasum -a 256 | cut -d' ' -f1; fi
}

sha256_prefix() { sha256_hex "$1" | cut -c1-8; }

# post <name> <body file> [curl args...]: send a body to /v1/responses, save the
# response to <name>.out, print the HTTP status.
post() {
  local name=$1 body=$2
  shift 2
  curl -sS -o "$OUT/$name.out" -w '%{http_code}' -H 'Content-Type: application/json' \
    --data-binary @"$body" "$@" "http://127.0.0.1:$PORT/v1/responses"
}

smoke() {
  local bin=$OUT/bin run=$OUT/run
  mkdir -p "$bin" "$run/auths"
  trap cleanup EXIT
  export CGO_ENABLED=1
  if ! { go build -o "$bin/cpa" ./cmd/server && go build -o "$bin/reqlog" ./cmd/reqlog &&
    go build -o "$bin/mock" ./scripts/verify/mockupstream && go build -o "$bin/wsclient" ./scripts/verify/wsclient &&
    go build -o "$bin/reqrows" ./scripts/verify/reqrows && go build -o "$bin/reqlog-api" ./cmd/reqlog-api &&
    go build -o "$bin/fixturegen" ./internal/reqlogapi/fixture/fixturegen && go build -o "$bin/jget" ./scripts/verify/jget &&
    go build -o "$bin/sqlq" ./scripts/verify/sqlq; } >>"$OUT/smoke.log" 2>&1; then
    echo "FAIL smoke: build cpa, reqlog, reqlog-api, the mock upstream and the smoke tools (see $SHOW/smoke.log)"
    failures=$((failures + 1))
    return
  fi

  "$bin/mock" -port-file "$run/mock.port" >"$run/mock.log" 2>&1 &
  pids+=($!)
  local i
  for i in $(seq 1 50); do [[ -s $run/mock.port ]] && break; sleep 0.1; done
  [[ -s $run/mock.port ]] || die "The mock upstream did not start; see $SHOW/run/mock.log."
  PORT=$(free_port) || die "No free local port found for the proxy."

  cat >"$run/config.yaml" <<EOF
config-version: 8
server:
  host: "127.0.0.1"
  port: $PORT
access:
  api-keys:
    - "$CLIENT_KEY"
oauth:
  auth-dir: "$run/auths"
observability:
  logs:
    request-log: false
    logging-to-file: false
api-keys:
  codex:
    - name: verify-mock
      base-url: "http://127.0.0.1:$(cat "$run/mock.port")/v1"
      keys:
        - api-key: "$UPSTREAM_KEY"
EOF
  # The proxy writes downloaded assets (static/) to its working directory.
  # MANAGEMENT_PASSWORD only lets the key-policy check see that management answers.
  (cd "$run" && CPA_REQUEST_LOG_DB="$run/requests.sqlite" MANAGEMENT_PASSWORD="$MGMT_KEY" CPA_KEY_POLICY_FILE='' CPA_RESPONSES_WS_IDLE_TIMEOUT='' \
    exec "$bin/cpa" --config "$run/config.yaml" >"$run/cpa.log" 2>&1) &
  pids+=($!)

  # Doctor: ready means the authenticated model list answers, not just the port.
  local code=000
  for i in $(seq 1 60); do
    code=$(curl -s -o "$OUT/models.json" -w '%{http_code}' -H "Authorization: Bearer $CLIENT_KEY" "http://127.0.0.1:$PORT/v1/models" || true)
    [[ $code == 200 ]] && break
    kill -0 "${pids[1]}" 2>/dev/null || break
    sleep 1
  done
  if [[ $code != 200 ]]; then
    echo "FAIL smoke: proxy ready (GET /v1/models returned $code; see $SHOW/run/cpa.log)"
    failures=$((failures + 1))
    return
  fi
  echo "PASS smoke: proxy ready on port $PORT"
  local model
  model=$(grep -o '"id":"gpt-[0-9][^"]*"' "$OUT/models.json" | head -n 1 | cut -d'"' -f4)
  [[ -n $model ]] || die "The proxy lists no gpt model for the mock upstream; see $SHOW/models.json."

  printf '%s' '{"model":"'"$model"'","input":"no key"}' >"$OUT/body0.json"
  expect "a request without a client key gets 401" test "$(post r0 "$OUT/body0.json")" = 401

  printf '%s' '{"model":"'"$model"'","stream":true,"instructions":"You are the verify bot.","input":[{"role":"user","content":[{"type":"input_text","text":"first message"}]}]}' >"$OUT/body1.json"
  printf '%s' '{"model":"'"$model"'","stream":true,"instructions":"You are the verify bot.","input":[{"role":"user","content":[{"type":"input_text","text":"first message"}]},{"role":"assistant","content":[{"type":"output_text","text":"Hello from the verify mock upstream."}]},{"role":"user","content":[{"type":"input_text","text":"second message"}]}]}' >"$OUT/body2.json"
  printf '%s' '{"model":"'"$model"'","input":"verify-fail please"}' >"$OUT/body3.json"
  local auth=(-H "Authorization: Bearer $CLIENT_KEY")
  expect "streamed request 1 returns 200" test "$(post r1 "$OUT/body1.json" "${auth[@]}")" = 200
  expect "streamed request 2 (same conversation, one turn longer) returns 200" test "$(post r2 "$OUT/body2.json" "${auth[@]}")" = 200
  expect "the client receives the upstream's reply" grep -q 'response.completed' "$OUT/r1.out"
  expect "an upstream 400 reaches the client as 400" test "$(post r3 "$OUT/body3.json" "${auth[@]}")" = 400

  # Rows are written by a background goroutine; wait for all three.
  local rows=""
  for i in $(seq 1 50); do
    rows=$("$bin/reqlog" "$run/requests.sqlite" list 10 2>/dev/null | awk -F'\t' 'NR>1 && $5!=""' || true)
    [[ $(printf '%s\n' "$rows" | grep -c . || true) -ge 3 ]] && break
    sleep 0.2
  done
  printf '%s\n' "$rows" >"$OUT/rows.tsv"
  local id1 id2 id3
  id1=$(row_id "$rows" 200 1)
  id2=$(row_id "$rows" 200 2)
  id3=$(row_id "$rows" 400 1)
  expect "three requests are in the SQLite log (rows: ${id1:-?} ${id2:-?} ${id3:-?})" test -n "$id1" -a -n "$id2" -a -n "$id3"
  [[ -n $id1 && -n $id2 && -n $id3 ]] || return

  local rl=("$bin/reqlog" "$run/requests.sqlite")
  "${rl[@]}" show "$id1" >"$OUT/logged1.json"
  "${rl[@]}" show "$id2" >"$OUT/logged2.json"
  "${rl[@]}" show "$id1" response >"$OUT/logged1.response"
  "${rl[@]}" show "$id1" headers >"$OUT/logged1.headers"
  "${rl[@]}" show "$id3" upstream >"$OUT/logged3.upstream"
  expect "request 1 rebuilds byte for byte" cmp "$OUT/body1.json" "$OUT/logged1.json"
  expect "request 2 rebuilds byte for byte from shared parts" cmp "$OUT/body2.json" "$OUT/logged2.json"
  expect "the logged response equals what the client received" cmp "$OUT/r1.out" "$OUT/logged1.response"
  expect "the row's key hash is sha256 of the client key" test "$(awk -F'\t' -v id="$id1" '$1==id {print $6}' <<<"$rows")" = "$(sha256_prefix "$CLIENT_KEY")"
  expect "the failed request keeps the upstream error" grep -q 'mock upstream rejected the request' "$OUT/logged3.upstream"
  local stored=$OUT/stored-text.txt
  for i in "$id1" "$id2" "$id3"; do
    "${rl[@]}" show "$i" headers
    "${rl[@]}" show "$i" upstream
  done >"$stored" 2>&1
  expect "no stored header or upstream record contains a full key" not_grep "$CLIENT_KEY|$UPSTREAM_KEY" "$stored"

  expect "key policies off: /v0/management/key-policies answers 404 while management answers" management_off
  smoke_calls "$bin" "$run" "$model"
  smoke_wslog "$bin" "$run" "$model"
  smoke_idle "$bin" "$run" "$model"
  smoke_keypolicy "$bin" "$run/kp" "$(cat "$run/mock.port")"
  smoke_keyspend "$bin" "$run/ks" "$(cat "$run/mock.port")"
  smoke_api "$bin" "$run/api"
}

# Calls: one Messages and one Responses request through the proxy each leave
# one calls row with their requests row's request_id and the mock's usage
# (input 12, output 7, total 19).
smoke_calls() {
  local bin=$1 db=$2/requests.sqlite model=$3 last i got=""
  last=$("$bin/sqlq" "$db" "SELECT coalesce(max(id), 0) FROM requests")
  local auth=(-H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json')
  curl -sS -o "$OUT/calls-messages.out" "${auth[@]}" \
    --data-binary '{"model":"'"$model"'","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"calls smoke"}]}' \
    "http://127.0.0.1:$PORT/v1/messages" || true
  curl -sS -o "$OUT/calls-responses.out" "${auth[@]}" \
    --data-binary '{"model":"'"$model"'","stream":true,"input":[{"role":"user","content":[{"type":"input_text","text":"calls smoke"}]}]}' \
    "http://127.0.0.1:$PORT/v1/responses" || true
  local q="SELECT r.url, r.request_id, count(c.id), min(c.input_tokens), min(c.output_tokens), min(c.total_tokens)
    FROM requests r LEFT JOIN calls c ON c.request_id = r.request_id WHERE r.id > $last GROUP BY r.id ORDER BY r.id"
  for i in $(seq 1 50); do # rows and calls are written by a background goroutine
    got=$("$bin/sqlq" "$db" "$q" 2>>"$OUT/smoke.log" || true)
    [[ $(awk -F'\t' '$3 == 1' <<<"$got" | wc -l | tr -d ' ') -ge 2 ]] && break
    sleep 0.2
  done
  printf '%s\n' "$got" >"$OUT/calls-rows.tsv"
  expect "a Messages and a Responses request each leave one calls row with their request_id and the mock's tokens (12 in, 7 out, 19 total)" \
    calls_match "$OUT/calls-rows.tsv"
}

calls_match() {
  cat "$1"
  test "$(cut -f1,3- "$1" | paste -sd'|' -)" = "$(printf '/v1/messages\t1\t12\t7\t19|/v1/responses\t1\t12\t7\t19')" &&
    test "$(cut -f2 "$1" | grep -c .)" = 2
}

# reqlog-api on the synthetic fixture, in a folder made read-only.
smoke_api() {
  local bin=$1 dir=$2 i
  API_BIN=$bin API_DIR=$dir API_FIX=$dir/fixture
  mkdir -p "$dir"
  if ! TZ=$API_TZ "$bin/fixturegen" -out "$API_FIX" -tz "$API_TZ" >>"$OUT/smoke.log" 2>&1; then
    echo "FAIL smoke: fixturegen writes the reqlog-api fixture (see $SHOW/smoke.log)"
    failures=$((failures + 1))
    API_FIX=''
    return
  fi
  fixture_sums >"$dir/fixture.before"
  chmod -R a-w "$API_FIX"
  API_PORT=$(free_port) || die "No free local port found for reqlog-api."
  API=http://127.0.0.1:$API_PORT
  # The callers' keys file holds only the key's sha256.
  API_KEY=smoke-reqlog-api-key
  printf %s "$API_KEY" >"$dir/key.txt"
  printf 'smoke %s\n' "$(sha256_file "$dir/key.txt")" >"$dir/keys"
  rm "$dir/key.txt"
  (TZ=$API_TZ REQLOG_API_LISTEN=127.0.0.1:$API_PORT REQLOG_API_BASE_URL=$API REQLOG_API_KEYS_FILE=$dir/keys \
    REQLOG_API_REQUEST_LOG=$API_FIX/reqlog/requests.sqlite REQLOG_API_USAGE_DB=$API_FIX/cpamp/usage.sqlite \
    exec "$bin/reqlog-api" >"$dir/api.log" 2>&1) &
  API_PID=$!
  pids+=("$API_PID")
  API_SERVED=0
  for i in $(seq 1 50); do
    [[ $(curl -s -o "$dir/docs.md" -w '%{http_code}' "$API/" || true) == 200 ]] && { API_SERVED=1; break; }
    kill -0 "$API_PID" 2>/dev/null || break
    sleep 0.2
  done
  if ((API_SERVED)); then
    echo "PASS smoke: reqlog-api ready on port $API_PORT, serving the read-only fixture"
  else
    echo "FAIL smoke: reqlog-api ready on the read-only fixture (see $SHOW/run/api/api.log)"
    failures=$((failures + 1))
  fi
  expect "reqlog-api: GET / answers 200 without a key and names every table and column, the base URL and the time zone, with no {{" api_docs
  expect "reqlog-api: the docs' chart example as CSV returns exactly the fixture's expected CSV" api_chart
  expect "reqlog-api: blobs, sqlite_master, CPAMP tables also through a USING or NATURAL join, writes, PRAGMA, ATTACH and two statements get 400, and requests' content columns read NULL" \
    api_refusals
  expect "reqlog-api: a 600-row query returns 500 rows and truncated as JSON, all 600 as CSV" api_caps
  expect "reqlog-api: turns 2-4 of the fixture's WebSocket thread pair with its WS rows, with total, next, items cut at 40 characters and gap kinds tool and user" \
    api_turns
  expect "reqlog-api: GET /v1/requests/{id}/request returns the stored body byte for byte; an unknown part gives 400, an unknown id 404" api_parts
  expect "reqlog-api: /v1/ without a key or with an unknown key gets 401" api_key_required
  expect "reqlog-api: GET /v1/threads lists the fixture's long thread with its key name, and its messages hold only user and assistant text" \
    api_board
  expect "reqlog-api refuses to start while REQLOG_API_KEY_FILE is set" api_no_key_file
  local alive=0
  kill -0 "$API_PID" 2>/dev/null && alive=1
  kill "$API_PID" 2>/dev/null || true
  wait "$API_PID" 2>/dev/null || true
  fixture_sums >"$dir/fixture.after"
  expect "reqlog-api served the smoke from the read-only fixture until stopped, and left it as it was: same sha256 sums, no new file" \
    api_untouched "$alive"
  chmod -R u+w "$API_FIX"
}

# fixture_sums: path and sha256 of every file in the fixture folder.
fixture_sums() {
  (cd "$API_FIX" && find . -type f | LC_ALL=C sort | while read -r f; do printf '%s  %s\n' "$(sha256_file "$f")" "$f"; done)
}

sha256_file() {
  if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# api_q <name> <format> <statement>: POST a query, save the answer to api-<name>.out, print the status.
api_q() {
  curl -sS -o "$API_DIR/api-$1.out" -w '%{http_code}' -H "Authorization: Bearer $API_KEY" --data-binary "$3" "$API/v1/query?format=$2"
}

# api_get <name> <path>: GET, save the answer, print the status.
api_get() {
  curl -sS -o "$API_DIR/api-$1.out" -w '%{http_code}' -H "Authorization: Bearer $API_KEY" "$API$2"
}

api_docs() {
  local page=$API_DIR/docs.md table col
  ((API_SERVED)) || return 1
  grep -qF "\`$API\`" "$page" && grep -qF "\`$API_TZ\`" "$page" || { echo "base URL or time zone missing"; return 1; }
  if grep -qF '{{' "$page"; then echo "a template action is left"; return 1; fi
  for table in calls threads keys requests; do
    grep -qF "### \`$table\`" "$page" || { echo "no section for $table"; return 1; }
    test "$(api_q "cols-$table" json "SELECT * FROM $table LIMIT 0")" = 200 || return 1
    for col in $("$API_BIN/jget" "$API_DIR/api-cols-$table.out" columns | tr -d '[]"' | tr ',' ' '); do
      grep -qF "| \`$col\` |" "$page" || { echo "the page doesn't name $table.$col"; return 1; }
    done
  done
}

api_chart() {
  sed -n "/<<'SQL'\$/,/^SQL\$/p" "$API_DIR/docs.md" | sed '1d;$d' >"$API_DIR/chart.sql"
  test -s "$API_DIR/chart.sql" || { echo "no chart example in the docs"; return 1; }
  test "$(curl -sS -o "$API_DIR/chart.csv" -w '%{http_code}' -H "Authorization: Bearer $API_KEY" \
    --data-binary @"$API_DIR/chart.sql" "$API/v1/query?format=csv")" = 200 || return 1
  cat "$API_DIR/chart.csv"
  cmp "$API_FIX/expected/chart.csv" "$API_DIR/chart.csv"
}

api_refusals() {
  local s n=0 code
  while IFS= read -r s; do
    n=$((n + 1))
    code=$(api_q "refused-$n" json "$s")
    echo "refused $n: $code $(cat "$API_DIR/api-refused-$n.out") <- $s"
    test "$code" = 400 && grep -q '^{"error":"' "$API_DIR/api-refused-$n.out" || return 1
  done <<'SQL'
SELECT * FROM blobs
SELECT count(*) FROM blobs
SELECT name, sql FROM sqlite_master
SELECT * FROM cpamp.usage_events
SELECT * FROM cpamp.settings
SELECT * FROM api_key_aliases
SELECT key, value FROM (SELECT NULL AS key, NULL AS value WHERE 0) g FULL JOIN settings USING (key, value)
SELECT * FROM (SELECT NULL AS key, NULL AS value WHERE 0) g NATURAL FULL JOIN settings
DELETE FROM calls
INSERT INTO calls (ts) VALUES ('x')
CREATE TABLE x (a)
PRAGMA table_info(requests)
ATTACH DATABASE 'other.sqlite' AS other
SELECT 1; SELECT 2
SQL
  local content="count(headers) + count(body_head) + count(body_parts) + count(response) + count(upstream)"
  test "$(api_q nulls csv "SELECT $content FROM requests")" = 200 || return 1
  echo "content values through the API: $(tail -n 1 "$API_DIR/api-nulls.out"); in the file: $("$API_BIN/sqlq" "$API_FIX/reqlog/requests.sqlite" "SELECT $content FROM requests")"
  test "$(tail -n 1 "$API_DIR/api-nulls.out")" = 0 && test "$("$API_BIN/sqlq" "$API_FIX/reqlog/requests.sqlite" "SELECT $content FROM requests")" -gt 0
}

api_caps() {
  local q="WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 600) SELECT i FROM n"
  test "$(api_q caps-json json "$q")" = 200 && test "$(api_q caps-csv csv "$q")" = 200 || return 1
  echo "JSON rows $("$API_BIN/jget" "$API_DIR/api-caps-json.out" 'rows.#'), truncated $("$API_BIN/jget" "$API_DIR/api-caps-json.out" truncated); CSV lines $(wc -l <"$API_DIR/api-caps-csv.out")"
  test "$("$API_BIN/jget" "$API_DIR/api-caps-json.out" 'rows.#')" = 500 && test "$("$API_BIN/jget" "$API_DIR/api-caps-json.out" truncated)" = true &&
    test "$(wc -l <"$API_DIR/api-caps-csv.out" | tr -d ' ')" = 601 && test "$(tail -n 1 "$API_DIR/api-caps-csv.out")" = 600
}

api_turns() {
  local exp=$API_FIX/expected/expected.json session got=$API_DIR/api-turns.out pair
  session=$("$API_BIN/jget" "$exp" ws_session | tr -d '"')
  test "$(api_get turns "/v1/threads/$session/turns?from=2&limit=3&item_chars=40")" = 200 || { cat "$got"; return 1; }
  for pair in total_turns:turns.total_turns next_from:turns.next_from turns.#.n:turns.n turns.#.row:turns.row \
    turns.#.gap_kind:turns.gap_kind turns.#.new_input:turns.new_input; do
    local g w
    g=$("$API_BIN/jget" "$got" "${pair%%:*}")
    w=$("$API_BIN/jget" "$exp" "${pair#*:}")
    echo "${pair%%:*}: got $g, want $w"
    [[ -n $w && $g == "$w" ]] || return 1
  done
}

api_parts() {
  local id
  id=$("$API_BIN/jget" "$API_FIX/expected/expected.json" request_row)
  test "$(api_get part "/v1/requests/$id/request")" = 200 && cmp "$API_FIX/expected/request.body" "$API_DIR/api-part.out" &&
    test "$(api_get part-bad "/v1/requests/$id/bogus")" = 400 && test "$(api_get part-none /v1/requests/99999999/request)" = 404
}

# The databases don't exist, so a reqlog-api that ignored the variable would
# also exit, with an error that doesn't name it, instead of serving.
api_key_required() {
  local none wrong
  none=$(curl -sS -o "$API_DIR/api-nokey.out" -w '%{http_code}' "$API/v1/keys")
  wrong=$(curl -sS -o "$API_DIR/api-wrongkey.out" -w '%{http_code}' -H "Authorization: Bearer wrong" "$API/v1/keys")
  echo "no key: $none $(cat "$API_DIR/api-nokey.out"); unknown key: $wrong"
  test "$none" = 401 && test "$wrong" = 401
}

api_board() {
  local exp=$API_FIX/expected/expected.json long from to roles
  long=$("$API_BIN/jget" "$exp" long_session | tr -d '"')
  from=$(date -u -d '-15 days' +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v-15d +%Y-%m-%dT%H:%M:%SZ)
  to=$(date -u -d '+1 hour' +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v+1H +%Y-%m-%dT%H:%M:%SZ)
  test "$(api_get threads "/v1/threads?from=$from&to=$to&limit=100")" = 200 || { cat "$API_DIR/api-threads.out"; return 1; }
  grep -q "\"session_id\":\"$long\",\"key_hash\":\"[0-9a-f]*\",\"key_name\":\"team-a\"" "$API_DIR/api-threads.out" ||
    { echo "the long thread $long with key name team-a is not listed"; return 1; }
  test "$(api_get messages "/v1/threads/$long/messages?limit=200")" = 200 || { cat "$API_DIR/api-messages.out"; return 1; }
  roles=$(grep -o '"role":"[a-z]*"' "$API_DIR/api-messages.out" | sort | uniq -c)
  echo "messages of $long by role: $roles"
  grep -q '"role":"user"' "$API_DIR/api-messages.out" && grep -q '"role":"assistant"' "$API_DIR/api-messages.out" &&
    ! grep -o '"role":"[a-z]*"' "$API_DIR/api-messages.out" | grep -qv -e user -e assistant
}

api_no_key_file() {
  local out
  if out=$(REQLOG_API_KEY_FILE=/dev/null REQLOG_API_LISTEN=127.0.0.1:0 REQLOG_API_REQUEST_LOG=$API_DIR/missing.sqlite \
    REQLOG_API_USAGE_DB=$API_DIR/missing.sqlite "$API_BIN/reqlog-api" 2>&1); then
    echo "reqlog-api started and exited 0: $out"
    return 1
  fi
  echo "$out"
  grep -q REQLOG_API_KEY_FILE <<<"$out"
}

api_untouched() {
  ((API_SERVED)) && test "$1" = 1 || { echo "reqlog-api did not serve until the end (ready $API_SERVED, alive $1)"; return 1; }
  diff "$API_DIR/fixture.before" "$API_DIR/fixture.after"
}

# WebSocket turn rows: the proxy above runs with request-log: false and
# CPA_REQUEST_LOG_DB set, as the Manifera CPA does. Each connection must leave
# its GET row and one WS row per turn.
smoke_wslog() {
  local bin=$1 dir=$2/wslog model=$3 rid fid stored=$OUT/wslog-stored.txt
  mkdir -p "$dir/ok" "$dir/fail"
  local ws=("$bin/wsclient" -url "ws://127.0.0.1:$PORT/v1/responses" -key "$CLIENT_KEY" -model "$model" -turns 3 -every 0s -expect none)
  WSL_BIN=$bin WSL_DB=$2/requests.sqlite

  local last
  last=$("$bin/reqrows" "$WSL_DB" | tail -n 1 | cut -f1) || true
  expect "a WebSocket client runs 3 turns and closes" "${ws[@]}" -input "wslog turn" -frames "$dir/ok"
  rid=$(wslog_wait_conn "${last:-0}")
  wslog_conn_rows "$rid" >"$dir/ok/rows.tsv" || true
  expect "3 turns leave one GET row and 3 WS rows with the same request_id (${rid:-none})" wslog_shape "$dir/ok/rows.tsv"
  expect "each WS row's body equals the frame sent for its turn, and its response has exactly that turn's response.completed" \
    wslog_turns "$dir/ok"

  last=$("$bin/reqrows" "$WSL_DB" | tail -n 1 | cut -f1) || true
  expect "a WebSocket client runs 2 turns and a third whose upstream answers 400 (the proxy then ends the socket)" \
    "${ws[@]}" -input "wslog turn" -fail-turn 3 -frames "$dir/fail"
  fid=$(wslog_wait_conn "${last:-0}")
  wslog_conn_rows "$fid" >"$dir/fail/rows.tsv" || true
  expect "the turn whose upstream answered 400 gets a WS row with status 400 or higher, the 2 turns before it 200 (${fid:-none})" \
    wslog_statuses "$dir/fail/rows.tsv"

  local id
  for id in $(cut -f1 "$dir/ok/rows.tsv" "$dir/fail/rows.tsv"); do
    "$bin/reqlog" "$WSL_DB" show "$id" headers
    "$bin/reqlog" "$WSL_DB" show "$id" request
    "$bin/reqlog" "$WSL_DB" show "$id" response
  done >"$stored" 2>&1
  expect "no stored header, turn body or turn response of the 2 connections contains a full key" \
    wslog_no_keys "$stored" "$dir/ok/rows.tsv" "$dir/fail/rows.tsv"
}

# wslog_wait_conn <id>: the request_id of the first GET /v1/responses row after
# that id; its WS rows are written in the same transaction.
wslog_wait_conn() {
  local i rid
  for i in $(seq 1 50); do
    rid=$("$WSL_BIN/reqrows" "$WSL_DB" | awk -F'\t' -v after="$1" '$1>after+0 && $3=="GET" && $5=="/v1/responses" {print $2; exit}')
    [[ -n $rid ]] && { echo "$rid"; return; }
    sleep 0.2
  done
}

# wslog_conn_rows <request_id>: the rows of that connection, none without an id.
wslog_conn_rows() {
  [[ -z $1 ]] || "$WSL_BIN/reqrows" "$WSL_DB" | awk -F'\t' -v r="$1" '$2==r'
}

wslog_shape() {
  test "$(awk -F'\t' '$3=="GET"' "$1" | wc -l | tr -d ' ')" = 1 && test "$(awk -F'\t' '$3=="WS"' "$1" | wc -l | tr -d ' ')" = 3
}

# wslog_turns <dir>: turn n's WS row (oldest first) stores turn-n.json and one response.completed.
wslog_turns() {
  local n=0 id
  for id in $(awk -F'\t' '$3=="WS" {print $1}' "$1/rows.tsv"); do
    n=$((n + 1))
    "$WSL_BIN/reqlog" "$WSL_DB" show "$id" >"$1/logged-$n.json"
    "$WSL_BIN/reqlog" "$WSL_DB" show "$id" response >"$1/logged-$n.response"
    cmp "$1/turn-$n.json" "$1/logged-$n.json" || return 1
    test "$(grep -c '"type":"response.completed"' "$1/logged-$n.response")" = 1 || { echo "turn $n: response.completed count is not 1"; return 1; }
  done
  test "$n" = 3
}

wslog_statuses() {
  local statuses
  statuses=$(awk -F'\t' '$3=="WS" {print $4}' "$1" | paste -sd' ' -)
  echo "WS row statuses: $statuses"
  awk -v s="$statuses" 'BEGIN { n = split(s, a, " "); exit !(n == 3 && a[1] == 200 && a[2] == 200 && a[3] >= 400) }'
}

# wslog_no_keys <stored text> <rows...>: no key in what was stored, and the
# check read all 8 rows.
wslog_no_keys() {
  local stored=$1
  shift
  test "$(cat "$@" | wc -l | tr -d ' ')" = 8 && not_grep "$CLIENT_KEY|$UPSTREAM_KEY" "$stored"
}

# Idle Responses WebSockets: the proxy above runs without
# CPA_RESPONSES_WS_IDLE_TIMEOUT; a third proxy runs with it set to 2s.
smoke_idle() {
  local bin=$1 dir=$2/idle model=$3 idle_port i
  mkdir -p "$dir/auths"
  ws() { "$bin/wsclient" -key "$CLIENT_KEY" -model "$model" "$@"; }
  expect "without CPA_RESPONSES_WS_IDLE_TIMEOUT, a WebSocket that finished a turn stays open through 6 s of silence" \
    ws -url "ws://127.0.0.1:$PORT/v1/responses" -expect open -silent 6s

  idle_port=$(free_port) || die "No free local port found for the idle-close proxy."
  sed -e "s/^  port: $PORT\$/  port: $idle_port/" -e "s|^  auth-dir: .*|  auth-dir: \"$dir/auths\"|" "$2/config.yaml" >"$dir/config.yaml"
  (cd "$dir" && CPA_RESPONSES_WS_IDLE_TIMEOUT=2s CPA_KEY_POLICY_FILE='' CPA_REQUEST_LOG_DB='' \
    exec "$bin/cpa" --config "$dir/config.yaml" >"$dir/cpa.log" 2>&1) &
  pids+=($!)
  for i in $(seq 1 60); do
    [[ $(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$idle_port/healthz" || true) == 200 ]] && break
    sleep 1
  done
  local url=ws://127.0.0.1:$idle_port/v1/responses
  expect "with 2s, CPA logs the idle-close setting once, in its own log format, and cpa -h does not read it" \
    idle_setting_logged "$bin" "$dir"
  expect "with CPA_RESPONSES_WS_IDLE_TIMEOUT=2s, a WebSocket silent after one turn gets close 1000 \"idle timeout\" 2-5 s after it" \
    ws -url "$url" -expect close -min 2s -max 5s
  expect "with 2s, a client sending a turn every 1 s for 6 s keeps its socket open and every turn completes" \
    ws -url "$url" -turns 7 -every 1s -expect open -silent 0s
  expect "with 2s, a turn whose upstream answers after 4 s completes without a close, and the close follows 2-5 s after it" \
    ws -url "$url" -input verify-slow -min-turn 4s -expect close -min 2s -max 5s
}

management_off() {
  local m=(-s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $MGMT_KEY")
  test "$(curl "${m[@]}" "http://127.0.0.1:$PORT/v0/management/key-policies")" = 404 &&
    test "$(curl "${m[@]}" "http://127.0.0.1:$PORT/v0/management/api-keys")" = 200
}

# Client-key policies: a second proxy with CPA_KEY_POLICY_FILE set and two mock
# accounts, /a serving kp-model-x and /b serving kp-model-y.
smoke_keypolicy() {
  KP_BIN=$1 KP_DIR=$2 MOCK=$3
  mkdir -p "$KP_DIR/auths"
  KP_PORT=$(free_port) || die "No free local port found for the key-policy proxy."
  cat >"$KP_DIR/config.yaml" <<EOF
config-version: 8
server:
  host: "127.0.0.1"
  port: $KP_PORT
access:
  api-keys:
    - "$KP_OWNER"
oauth:
  auth-dir: "$KP_DIR/auths"
observability:
  logs:
    request-log: false
    logging-to-file: false
api-keys:
  codex:
    - name: verify-kp-a
      base-url: "http://127.0.0.1:$MOCK/a/v1"
      keys:
        - api-key: "$UPSTREAM_KEY-a"
      models:
        - name: kp-upstream-x
          alias: kp-model-x
    - name: verify-kp-b
      base-url: "http://127.0.0.1:$MOCK/b/v1"
      keys:
        - api-key: "$UPSTREAM_KEY-b"
      models:
        - name: kp-upstream-y
          alias: kp-model-y
EOF
  printf '%s\n' '{"schema":1,"keys":{}}' >"$KP_DIR/key-policies.json"
  if ! { kp_start && test "$(kp_get ready "$KP_OWNER" /v1/models)" = 200; }; then
    echo "FAIL smoke: key-policy proxy ready (see $SHOW/run/kp/cpa.log)"
    failures=$((failures + 1))
    return
  fi
  echo "PASS smoke: key-policy proxy ready on port $KP_PORT"

  local guest='{"models":{"mode":"allowlist","allow":["kp-model-x"]}}'
  local reserve='{"models":{"mode":"allowlist","allow":["kp-model-x","kp-model-y"]},"reserves":[{"window":"weekly","min_left_percent":20}]}'
  expect "management creates the guest and reserve keys with their policies" kp_create_keys "$guest" "$reserve"

  # 1. A disallowed model is refused before any account is touched.
  local before after
  before=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  expect "a key allowed only kp-model-x gets 403 model_not_found for kp-model-y" \
    kp_expect y1 "$KP_GUEST" kp-model-y 403 model_not_found
  after=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  expect "the mock upstream received no request for it (count $before before, $after after)" test "$before" = "$after"
  expect "a body naming the model twice gets 400 duplicate_model_field on /v1/responses and /backend-api/codex/responses, and reaches no account" \
    kp_duplicate_model

  # 2. Model lists show only allowed models.
  kp_get models-guest "$KP_GUEST" /v1/models >/dev/null
  expect "that key's /v1/models lists only kp-model-x" \
    test "$(grep -o '"id":"[^"]*"' "$OUT/kp-models-guest.out" | sort -u | tr -d '\n')" = '"id":"kp-model-x"'
  expect "GET /v1/models/kp-model-y answers 404 for that key" test "$(kp_get detail-y "$KP_GUEST" /v1/models/kp-model-y)" = 404
  # Codex merges its list by slug into the models it ships with, so a blocked
  # model stays in the Codex format, hidden, to replace Codex's own copy.
  expect "that key's Codex-format list (?client_version=) lists kp-model-x and hides kp-model-y" kp_codex_list

  # 3. The weekly reserve: account a reports 85% of the week used.
  local now reset_a reset_b
  now=$(date +%s)
  reset_a=$((now + 3 * 86400))
  reset_b=$((now + 86400))
  curl -s -X POST "http://127.0.0.1:$MOCK/_mock/quota?account=a&used=85&reset_at=$reset_a" >/dev/null
  expect "a key without a policy gets 200 on account a, and CPA records its 85% weekly use" \
    kp_expect x1 "$KP_OWNER" kp-model-x 200 ""
  expect "the 20%-reserve key gets Codex's 429 spend_limit_reached with Retry-After and X-Codex-Secondary-Reset-At at account a's weekly reset" \
    kp_reserve_refused x2 kp-model-x "$reset_a"
  expect "a key without a policy still gets 200 on that account" kp_expect x3 "$KP_OWNER" kp-model-x 200 ""

  # 4. Retry-After comes only from accounts that serve the requested model.
  curl -s -X POST "http://127.0.0.1:$MOCK/_mock/quota?account=b&used=90&reset_at=$reset_b" >/dev/null
  expect "account b (kp-model-y) reports 90% used, resetting sooner" kp_expect y2 "$KP_OWNER" kp-model-y 200 ""
  expect "kp-model-x's Retry-After still comes from account a only" kp_reserve_refused x4 kp-model-x "$reset_a"
  expect "kp-model-y's Retry-After comes from account b" kp_reserve_refused y3 kp-model-y "$reset_b"

  # 4b. A restart keeps the last readings. The proxy stops on SIGTERM, which
  # saves them to quota-readings.json next to the policy file, and starts
  # again; account a then serves no request, so only the saved reading can
  # keep the reserve key off it.
  KP_A_ID='' KP_A_OBSERVED=''
  expect "before the restart, the reserve key's accounts view shows account a's weekly reading at 15% left" kp_find_account_a
  before=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  kp_stop
  if ! kp_start; then
    echo "FAIL smoke: key-policy proxy restarts after SIGTERM (see $SHOW/run/kp/cpa.log)"
    failures=$((failures + 1))
    return
  fi
  expect "after the restart, the 20%-reserve key gets Codex's 429 spend_limit_reached with Retry-After and X-Codex-Secondary-Reset-At at account a's weekly reset" \
    kp_reserve_refused x5 kp-model-x "$reset_a"
  expect "after the restart, the accounts view shows account a's weekly reading known at 15% left with its pre-restart observed_at" \
    kp_restored_reading
  expect "quota-readings.json exists next to the policy file with mode 0600" \
    test -n "$(find "$KP_DIR/quota-readings.json" -maxdepth 0 -type f -perm 600 2>/dev/null)"
  after=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  expect "the mock upstream received no request after the restart (count $before before, $after after)" test "$before" = "$after"

  # 5. Non-model routes are refused.
  expect "a key with a policy gets 403 route_not_allowed on /v1/images/generations" kp_route_refused

  # 6. Key lifecycle through CPA.
  expect "management creates a key with its policy, rotation moves the policy and locks out the old key, delete removes both" \
    kp_lifecycle "$guest"

  # 7. A missing policy file fails closed until management repairs it.
  kp_stop
  cp "$KP_DIR/key-policies.json" "$OUT/key-policies.saved.json"
  rm -f "$KP_DIR/key-policies.json"
  if ! kp_start; then
    echo "FAIL smoke: key-policy proxy restarts without its policy file (see $SHOW/run/kp/cpa.log)"
    failures=$((failures + 1))
    return
  fi
  expect "with the policy file missing, an authenticated request gets 503 key_policy_unavailable" kp_broken
  expect "the management API still answers and reports the store broken" \
    kp_mgmt_grep GET /key-policies '"status":"broken"'
  expect "PUT /v0/management/key-policies repairs it" kp_repair

  # 8. With every client key deleted, CPA authenticates nobody; with key
  # policies on, a request without a key is refused instead of let through.
  expect "after management deletes every client key, a request without a key gets 401 no_client_keys" kp_no_keys_left
}

# Weekly spend limits: a proxy with CPA_KEY_POLICY_FILE and passthrough-headers
# on. Mock account ksa (Codex) serves kp-model-x, -y and -z, priced as their
# upstream names kp-upstream-x (yes), -y (no) and -z (no, though the alias
# kp-model-z is); Claude accounts ksc1 to ksc4 serve kp-claude, one account
# per upstream 429, because each cools down after it. Every mock
# call reports 12 input and 7 output tokens: $0.026 at $1000/M in, $2000/M out.
smoke_keyspend() {
  KS_BIN=$1 KS_DIR=$2 MOCK=$3
  mkdir -p "$KS_DIR/auths"
  KS_PORT=$(free_port) || die "No free local port found for the spend proxy."
  cat >"$KS_DIR/config.yaml" <<EOF
config-version: 8
server:
  host: "127.0.0.1"
  port: $KS_PORT
access:
  api-keys:
    - "$KS_OWNER"
oauth:
  auth-dir: "$KS_DIR/auths"
observability:
  logs:
    request-log: false
    logging-to-file: false
requests:
  passthrough-headers: true
api-keys:
  codex:
    - name: verify-ks-a
      base-url: "http://127.0.0.1:$MOCK/ksa/v1"
      keys:
        - api-key: "$UPSTREAM_KEY-ksa"
      models:
        - name: kp-upstream-x
          alias: kp-model-x
        - name: kp-upstream-y
          alias: kp-model-y
        - name: kp-upstream-z
          alias: kp-model-z
  claude:
    - name: verify-ks-c1
      prefix: ksc1
      base-url: "http://127.0.0.1:$MOCK/ksc1"
      keys:
        - api-key: "$UPSTREAM_KEY-ksc1"
      models:
        - name: kp-claude
          alias: kp-claude
    - name: verify-ks-c2
      prefix: ksc2
      base-url: "http://127.0.0.1:$MOCK/ksc2"
      keys:
        - api-key: "$UPSTREAM_KEY-ksc2"
      models:
        - name: kp-claude
          alias: kp-claude
    - name: verify-ks-c3
      prefix: ksc3
      base-url: "http://127.0.0.1:$MOCK/ksc3"
      keys:
        - api-key: "$UPSTREAM_KEY-ksc3"
      models:
        - name: kp-claude
          alias: kp-claude
    - name: verify-ks-c4
      prefix: ksc4
      base-url: "http://127.0.0.1:$MOCK/ksc4"
      keys:
        - api-key: "$UPSTREAM_KEY-ksc4"
      models:
        - name: kp-claude
          alias: kp-claude
EOF
  printf '%s\n' '{"schema":1,"keys":{}}' >"$KS_DIR/key-policies.json"
  if ! { ks_start && test "$(ks_call ready "$KS_OWNER" GET /v1/models)" = 200; }; then
    echo "FAIL smoke: spend proxy ready (see $SHOW/run/ks/cpa.log)"
    failures=$((failures + 1))
    return
  fi
  echo "PASS smoke: spend proxy ready on port $KS_PORT"
  local cap cap_new
  cap=$(sha256_hex "$KS_CAP")
  cap_new=$(sha256_hex "$KS_CAP_NEW")

  expect "spend: a schema 1 policy file loads, and a key without weekly_limit is written back as schema 1" ks_schema1
  expect "spend: PUT /v0/management/key-policies/prices installs a book, GET returns its version, and a repeated PUT is a no-op" ks_prices
  expect "spend: keys with weekly_limit are created and the file is written as schema 2" ks_create_capped
  expect "spend: GET /v0/management/key-policies/usage lists the capped key with its limit and no window" \
    ks_usage_is "$cap" weekly_limit_usd 0.1 weekly ''
  expect "spend: count_tokens answers 200 and opens no window" ks_count_free "$cap"

  curl -s -X POST "http://127.0.0.1:$MOCK/_mock/quota?account=ksa&used=85&reset_at=$(($(date +%s) + 3 * 86400))" >/dev/null
  expect "spend: a capped key's /v1/responses call carries x-codex-secondary-* with the key's 0% and no x-codex-primary-*, though the account sends them" \
    ks_codex_headers r1 0
  expect "spend: a capped key's Claude call carries anthropic-ratelimit-unified-7d-* with the key's 0.26 and its window's reset" ks_claude_headers
  expect "spend: over the Responses WebSocket a capped key gets the key's codex.rate_limits event (52%, secondary) and not the account's" ks_ws_event
  expect "spend: passthrough on, a key without a limit sees the account's x-codex-primary-* headers" ks_owner_account_headers
  expect "spend: passthrough on, on an upstream 429 to /v1/messages a key without a limit sees the account's anthropic-ratelimit-unified-5h-*, and a capped key only its own values" \
    ks_upstream_refusal
  expect "spend: passthrough on, on an upstream 429 to /v1/responses a key without a limit sees the account's anthropic-ratelimit-unified-*, and a capped key only its own x-codex-secondary-*" \
    ks_upstream_refusal_responses
  expect "spend: a capped key's next /v1/responses call carries x-codex-secondary-used-percent 78 and reaches the limit" ks_codex_headers r2 78

  local before after
  before=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  expect "spend: at the limit, a Claude call gets 429 rate_limit_error with Retry-After at the window's reset" ks_claude_refused
  expect "spend: at the limit, /v1/responses gets 429 usage_limit_reached with resets_at and limit_window_minutes 10080" ks_codex_refused
  expect "spend: at the limit, count_tokens is refused" ks_count_refused
  expect "spend: at the limit, a Responses WebSocket turn gets the usage_limit_reached error event with the key's headers" ks_ws_refused
  after=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  expect "spend: the mock upstream received no request for the refused calls (count $before before, $after after)" test "$before" = "$after"
  expect "spend: GET /api/oauth/usage answers five_hour null and the key's seven_day" ks_claude_usage
  expect "spend: GET /backend-api/wham/usage answers plan_type team, primary_window null and the key's secondary_window" ks_codex_usage

  expect "spend: a capped key gets 403 model_not_priced before any upstream request for an unpriced model, and for an alias whose upstream model is unpriced" \
    ks_unpriced

  KS_WINDOW='' KS_RESETS='' KS_SPENT=''
  ks_window_of "$cap" >/dev/null
  expect "spend: rotating the capped key moves its open window: the new key reports the same spend and reset time" ks_rotation "$cap" "$cap_new"
  # A call right before the stop: only the final save in Stop keeps it.
  local cap2 spent2
  cap2=$(sha256_hex "$KS_CAP2")
  ks_responses pre-stop "$KS_CAP2" kp-model-x >/dev/null
  ks_usage_is "$cap2" >/dev/null
  spent2=$(ks_j usage "keys.$cap2.weekly")
  ks_stop
  if ! ks_start; then
    echo "FAIL smoke: spend proxy restarts after SIGTERM (see $SHOW/run/ks/cpa.log)"
    failures=$((failures + 1))
    return
  fi
  expect "spend: after a graceful stop and restart, the key's window, spend and reset time are unchanged, including a call made just before the stop" \
    ks_restarted "$cap_new" "$cap2" "$spent2"
  expect "spend: a reset with the current expected_window_id answers 204, its retry after a new call opened a new window answers 204 and keeps that window's spend, and a stale ID answers 409" \
    ks_reset "$cap_new"

  ks_stop
  sed 's/"schema": 2/"schema": 1/' "$KS_DIR/key-policies.json" >"$KS_DIR/key-policies.tmp" && mv "$KS_DIR/key-policies.tmp" "$KS_DIR/key-policies.json"
  if ! ks_start; then
    echo "FAIL smoke: spend proxy starts with a schema 1 file that sets weekly_limit (see $SHOW/run/ks/cpa.log)"
    failures=$((failures + 1))
    return
  fi
  expect "spend: a schema 1 policy file that sets weekly_limit is refused (store broken, keys get 503)" ks_schema1_refused
}

ks_start() {
  (cd "$KS_DIR" && CPA_KEY_POLICY_FILE="$KS_DIR/key-policies.json" MANAGEMENT_PASSWORD="$MGMT_KEY" \
    exec "$KS_BIN/cpa" --config "$KS_DIR/config.yaml" >>"$KS_DIR/cpa.log" 2>&1) &
  KS_PID=$!
  pids+=("$KS_PID")
  local i
  for i in $(seq 1 60); do
    [[ $(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$KS_PORT/healthz" || true) == 200 ]] && return 0
    kill -0 "$KS_PID" 2>/dev/null || return 1
    sleep 1
  done
  return 1
}

ks_stop() {
  kill "$KS_PID" 2>/dev/null || true
  wait "$KS_PID" 2>/dev/null || true
}

# ks_call <name> <key> <method> <path> [body]: call the spend proxy with a
# client key, save ks-<name>.out and .headers, print the status.
ks_call() {
  local args=(-sS -o "$OUT/ks-$1.out" -D "$OUT/ks-$1.headers" -w '%{http_code}' -X "$3" -H "Authorization: Bearer $2")
  [[ -z ${5:-} ]] || args+=(-H 'Content-Type: application/json' --data-binary "$5")
  curl "${args[@]}" "http://127.0.0.1:$KS_PORT$4"
}

# ks_mgmt <name> <method> <path> [body]: call /v0/management, save ks-<name>.out, print the status.
ks_mgmt() {
  local args=(-sS -o "$OUT/ks-$1.out" -w '%{http_code}' -X "$2" -H "Authorization: Bearer $MGMT_KEY")
  [[ -z ${4:-} ]] || args+=(-H 'Content-Type: application/json' --data-binary "$4")
  curl "${args[@]}" "http://127.0.0.1:$KS_PORT/v0/management$3"
}

# ks_header <name> <header>: the response header's value, case-insensitive.
ks_header() { awk -v h="$(tr '[:upper:]' '[:lower:]' <<<"$2")" -F': ' 'tolower($1) == h {sub(/\r$/, "", $2); print $2}' "$OUT/ks-$1.headers"; }

ks_j() { "$KS_BIN/jget" "$OUT/ks-$1.out" "$2"; }

ks_responses() { ks_call "$1" "$2" POST /v1/responses '{"model":"'"$3"'","input":"'"${4:-spend smoke}"'"}'; }

ks_messages() {
  ks_call "$1" "$2" POST /v1/messages '{"model":"'"$3"'","max_tokens":32,"messages":[{"role":"user","content":"'"${4:-spend smoke}"'"}]}'
}

ks_policy() {
  local hash=$1 expected=$2 policy=$3 code
  code=$(ks_mgmt policy PUT "/key-policies/$hash" '{"expected_revision":'"$expected"',"policy":'"$policy"'}')
  echo "PUT policy $hash: $code $(cat "$OUT/ks-policy.out")"
  [[ $code == 200 ]]
}

ks_create_key() {
  local code
  code=$(ks_mgmt create POST /key-policies/keys '{"key":"'"$1"'","policy":'"$2"'}')
  echo "create $1: $code $(cat "$OUT/ks-create.out")"
  [[ $code == 200 ]]
}

ks_schema1() {
  local code
  code=$(ks_mgmt doc GET /key-policies)
  echo "GET /key-policies: $code $(cat "$OUT/ks-doc.out")"
  [[ $code == 200 && $(ks_j doc status) == '"ok"' ]] || return 1
  ks_create_key "$KS_PLAIN" '{"models":{"mode":"all"}}' || return 1
  grep -q "\"$(sha256_hex "$KS_PLAIN")\"" "$KS_DIR/key-policies.json" && grep -q '"schema": 1,' "$KS_DIR/key-policies.json"
}

KS_BOOK='{"version":"ks-v1","models":{"kp-upstream-x":{"usd_per_1m":{"input":1000,"output":2000,"cache_read":0,"cache_write":0}},"kp-model-z":{"usd_per_1m":{"input":1000,"output":2000,"cache_read":0,"cache_write":0}},"kp-claude":{"usd_per_1m":{"input":1000,"output":2000,"cache_read":0,"cache_write":0}},"gpt-image-2":{"usd_per_1m":{"input":5,"output":40,"cache_read":0,"cache_write":0}}}}'

ks_prices() {
  local code first
  code=$(ks_mgmt prices GET /key-policies/prices)
  echo "GET before: $code $(cat "$OUT/ks-prices.out")"
  [[ $code == 200 && $(ks_j prices version) == '""' ]] || return 1
  code=$(ks_mgmt prices PUT /key-policies/prices "$KS_BOOK")
  echo "PUT: $code $(cat "$OUT/ks-prices.out")"
  [[ $code == 200 && $(ks_j prices version) == '"ks-v1"' && $(ks_j prices models) == 4 ]] || return 1
  first=$(ks_j prices received_at)
  code=$(ks_mgmt prices GET /key-policies/prices)
  echo "GET: $code $(cat "$OUT/ks-prices.out")"
  [[ $code == 200 && $(ks_j prices version) == '"ks-v1"' && $(ks_j prices received_at) == "$first" ]] || return 1
  sleep 1
  code=$(ks_mgmt prices PUT /key-policies/prices "$KS_BOOK")
  echo "PUT again: $code $(cat "$OUT/ks-prices.out")"
  [[ $code == 200 && $(ks_j prices received_at) == "$first" ]]
}

ks_create_capped() {
  ks_create_key "$KS_CAP" '{"models":{"mode":"all"},"weekly_limit":{"usd":0.1}}' &&
    ks_create_key "$KS_CAP2" '{"models":{"mode":"all"},"weekly_limit":{"usd":10}}' &&
    grep -q '"schema": 2,' "$KS_DIR/key-policies.json"
}

# ks_usage_is <hash> <field> <want> [<field> <want>]...: fields of the key's
# entry in GET /key-policies/usage; an empty want means null.
ks_usage_is() {
  local hash=$1 code got want
  shift
  code=$(ks_mgmt usage GET /key-policies/usage)
  echo "GET usage: $code $(cat "$OUT/ks-usage.out")"
  [[ $code == 200 ]] || return 1
  while (($#)); do
    got=$(ks_j usage "keys.$hash.$1")
    want=${2:-null}
    echo "keys.$hash.$1 = $got, want $want"
    [[ $got == "$want" ]] || return 1
    shift 2
  done
}

# ks_window_of <hash>: set KS_WINDOW, KS_RESETS and KS_SPENT from the key's window.
ks_window_of() {
  ks_usage_is "$1" || return 1
  KS_WINDOW=$(ks_j usage "keys.$1.weekly.window_id")
  KS_RESETS=$(ks_j usage "keys.$1.weekly.resets_at")
  KS_SPENT=$(ks_j usage "keys.$1.weekly.spent_usd")
  echo "window $KS_WINDOW resets $KS_RESETS spent $KS_SPENT"
  [[ -n $KS_WINDOW && $KS_WINDOW != null ]]
}

ks_count_free() {
  local code
  code=$(ks_call count "$KS_CAP" POST /v1/messages/count_tokens '{"model":"kp-model-x","messages":[{"role":"user","content":"count me"}]}')
  echo "count_tokens: $code $(cat "$OUT/ks-count.out")"
  [[ $code == 200 ]] && ks_usage_is "$1" weekly ''
}

# ks_wham <name> <key>: GET /backend-api/wham/usage; the key's window reset (unix) is ks-<name>.out's secondary_window.reset_at.
ks_reset_at() {
  [[ $(ks_call wham "$KS_CAP" GET /backend-api/wham/usage) == 200 ]] || return 1
  ks_j wham rate_limit.secondary_window.reset_at
}

# ks_codex_headers <name> <used percent>: a capped key's 200 on /v1/responses
# with the key's secondary window and no primary slot.
ks_codex_headers() {
  local code reset
  code=$(ks_responses "$1" "$KS_CAP" kp-model-x)
  reset=$(ks_reset_at)
  echo "status $code; headers:"; grep -i 'x-codex' "$OUT/ks-$1.headers"
  [[ $code == 200 && $(ks_header "$1" X-Codex-Secondary-Used-Percent) == "$2" &&
    $(ks_header "$1" X-Codex-Secondary-Window-Minutes) == 10080 && $(ks_header "$1" X-Codex-Secondary-Reset-At) == "$reset" ]] || return 1
  if grep -qi '^x-codex-primary' "$OUT/ks-$1.headers"; then echo "the primary slot is set"; return 1; fi
}

ks_claude_headers() {
  local code reset
  code=$(ks_messages m1 "$KS_CAP" kp-model-x)
  reset=$(ks_reset_at)
  echo "status $code; headers:"; grep -i 'ratelimit\|x-codex' "$OUT/ks-m1.headers"
  [[ $code == 200 && $(ks_header m1 Anthropic-Ratelimit-Unified-7d-Utilization) == 0.26 &&
    $(ks_header m1 Anthropic-Ratelimit-Unified-7d-Status) == allowed &&
    $(ks_header m1 Anthropic-Ratelimit-Unified-Status) == allowed &&
    $(ks_header m1 Anthropic-Ratelimit-Unified-Representative-Claim) == seven_day &&
    $(ks_header m1 Anthropic-Ratelimit-Unified-7d-Reset) == "$reset" ]] || return 1
  if grep -qi '^x-codex-primary' "$OUT/ks-m1.headers"; then echo "the account's Codex headers reached a capped key"; return 1; fi
}

# ks_ws_event: the turn's codex.rate_limits events are exactly the key's one.
ks_ws_event() {
  local dir=$OUT/ks-ws-ok events reset
  mkdir -p "$dir"
  "$KS_BIN/wsclient" -url "ws://127.0.0.1:$KS_PORT/v1/responses" -key "$KS_CAP" -model kp-model-x -turns 1 -expect none -frames "$dir" || return 1
  events=$(grep '"type":"codex.rate_limits"' "$dir/received.jsonl" || true)
  reset=$(ks_reset_at)
  echo "codex.rate_limits events: $events (window reset $reset)"
  [[ $(grep -c . <<<"$events") == 1 ]] &&
    grep -q '"primary":null,"secondary":{"used_percent":52,"window_minutes":10080,' <<<"$events" &&
    grep -q "\"reset_at\":$reset}" <<<"$events" && grep -q '"plan_type":"team"' <<<"$events"
}

ks_owner_account_headers() {
  local code
  code=$(ks_responses owner "$KS_OWNER" kp-model-x)
  echo "status $code; headers:"; grep -i 'x-codex' "$OUT/ks-owner.headers"
  [[ $code == 200 && $(ks_header owner X-Codex-Primary-Used-Percent) == 85 ]] && ! grep -qi '^x-codex-secondary' "$OUT/ks-owner.headers"
}

# ks_upstream_refusal: Claude accounts answer verify-limit with 429 and their
# own 5h and 7d headers; the owner key goes to ksc2, the capped key to ksc1.
ks_upstream_refusal() {
  local code reset
  code=$(ks_messages lim-owner "$KS_OWNER" ksc2/kp-claude verify-limit)
  echo "owner: $code"; grep -i ratelimit "$OUT/ks-lim-owner.headers"
  [[ $code == 429 && $(ks_header lim-owner Anthropic-Ratelimit-Unified-5h-Utilization) == 1.0 &&
    $(ks_header lim-owner Anthropic-Ratelimit-Unified-7d-Utilization) == 0.97 ]] || return 1
  code=$(ks_messages lim-cap "$KS_CAP" ksc1/kp-claude verify-limit)
  reset=$(ks_reset_at)
  echo "capped: $code"; grep -i ratelimit "$OUT/ks-lim-cap.headers"
  [[ $code == 429 ]] && grep -q 'mock account limit' "$OUT/ks-lim-cap.out" &&
    [[ $(ks_header lim-cap Anthropic-Ratelimit-Unified-7d-Utilization) == 0.78 &&
      $(ks_header lim-cap Anthropic-Ratelimit-Unified-Representative-Claim) == seven_day &&
      $(ks_header lim-cap Anthropic-Ratelimit-Unified-7d-Reset) == "$reset" ]] || return 1
  if grep -qi '^anthropic-ratelimit-unified-5h' "$OUT/ks-lim-cap.headers"; then echo "the account's 5h headers reached a capped key"; return 1; fi
}

# ks_upstream_refusal_responses: the same through the OpenAI Responses error
# writer; the owner key goes to ksc4, the capped key to ksc3.
ks_upstream_refusal_responses() {
  local code reset
  code=$(ks_responses lim-owner-r "$KS_OWNER" ksc4/kp-claude verify-limit)
  echo "owner: $code"; grep -i 'ratelimit\|x-codex' "$OUT/ks-lim-owner-r.headers"
  [[ $code == 429 && $(ks_header lim-owner-r Anthropic-Ratelimit-Unified-5h-Utilization) == 1.0 ]] || return 1
  code=$(ks_responses lim-cap-r "$KS_CAP" ksc3/kp-claude verify-limit)
  reset=$(ks_reset_at)
  echo "capped: $code"; grep -i 'ratelimit\|x-codex' "$OUT/ks-lim-cap-r.headers"
  [[ $code == 429 ]] && grep -q 'mock account limit' "$OUT/ks-lim-cap-r.out" &&
    [[ $(ks_header lim-cap-r X-Codex-Secondary-Used-Percent) == 78 && $(ks_header lim-cap-r X-Codex-Secondary-Reset-At) == "$reset" ]] || return 1
  if grep -qi '^anthropic-ratelimit' "$OUT/ks-lim-cap-r.headers"; then echo "the account's headers reached a capped key"; return 1; fi
}

# ks_retry_after_ok <name> <unix reset>: Retry-After points at the reset (within 30 s).
ks_retry_after_ok() {
  local ra want
  ra=$(ks_header "$1" Retry-After)
  want=$(($2 - $(date +%s)))
  echo "Retry-After $ra, want about $want"
  [[ -n $ra ]] && ((ra >= want - 30 && ra <= want + 30))
}

ks_claude_refused() {
  local code reset
  code=$(ks_messages m2 "$KS_CAP" kp-model-x)
  reset=$(ks_reset_at)
  echo "status $code body $(cat "$OUT/ks-m2.out")"; grep -i 'ratelimit\|retry' "$OUT/ks-m2.headers"
  [[ $code == 429 && $(ks_j m2 type) == '"error"' && $(ks_j m2 error.type) == '"rate_limit_error"' &&
    $(ks_header m2 Anthropic-Ratelimit-Unified-7d-Status) == rejected ]] && ks_retry_after_ok m2 "$reset"
}

ks_codex_refused() {
  local code reset
  code=$(ks_responses r3 "$KS_CAP" kp-model-x)
  reset=$(ks_reset_at)
  echo "status $code body $(cat "$OUT/ks-r3.out")"
  [[ $code == 429 && $(ks_j r3 error.type) == '"usage_limit_reached"' && $(ks_j r3 error.resets_at) == "$reset" &&
    $(ks_j r3 error.limit_window_minutes) == 10080 && $(ks_header r3 X-Codex-Secondary-Used-Percent) == 104 ]] && ks_retry_after_ok r3 "$reset"
}

ks_count_refused() {
  local code
  code=$(ks_call count2 "$KS_CAP" POST /v1/messages/count_tokens '{"model":"kp-model-x","messages":[{"role":"user","content":"count me"}]}')
  echo "count_tokens: $code $(cat "$OUT/ks-count2.out")"
  [[ $code == 429 && $(ks_j count2 error.type) == '"rate_limit_error"' ]]
}

ks_ws_refused() {
  local dir=$OUT/ks-ws-refused event reset
  mkdir -p "$dir"
  "$KS_BIN/wsclient" -url "ws://127.0.0.1:$KS_PORT/v1/responses" -key "$KS_CAP" -model kp-model-x -turns 1 -error-turn 1 -expect none -frames "$dir" || return 1
  event=$(grep '"type":"error"' "$dir/received.jsonl" | head -n 1)
  reset=$(ks_reset_at)
  echo "error event: $event"
  printf '%s' "$event" >"$OUT/ks-ws-error.out"
  [[ $(ks_j ws-error status) == 429 && $(ks_j ws-error error.type) == '"usage_limit_reached"' &&
    $(ks_j ws-error error.resets_at) == "$reset" && $(ks_j ws-error error.limit_window_minutes) == 10080 &&
    $(ks_j ws-error headers.X-Codex-Secondary-Used-Percent) == '"104"' ]]
}

ks_claude_usage() {
  local code
  code=$(ks_call oauth "$KS_CAP" GET /api/oauth/usage)
  echo "status $code body $(cat "$OUT/ks-oauth.out")"
  ks_usage_is "$(sha256_hex "$KS_CAP")" >/dev/null || return 1
  [[ $code == 200 && $(ks_j oauth five_hour) == null && $(ks_j oauth seven_day.utilization) == 104 ]] &&
    [[ $(ks_j oauth seven_day.resets_at | cut -c2-20) == $(ks_j usage "keys.$(sha256_hex "$KS_CAP").weekly.resets_at" | cut -c2-20) ]]
}

ks_codex_usage() {
  local code
  code=$(ks_call wham2 "$KS_CAP" GET /backend-api/wham/usage)
  echo "status $code body $(cat "$OUT/ks-wham2.out")"
  [[ $code == 200 && $(ks_j wham2 plan_type) == '"team"' && $(ks_j wham2 rate_limit.primary_window) == null &&
    $(ks_j wham2 rate_limit.secondary_window.used_percent) == 104 && $(ks_j wham2 rate_limit.secondary_window.limit_window_seconds) == 604800 &&
    $(ks_j wham2 rate_limit.limit_reached) == true ]] &&
    (($(ks_j wham2 rate_limit.secondary_window.reset_at) > $(date +%s) + 6 * 86400))
}

# ks_unpriced: the same key gets 200 on the priced kp-model-x, then 403 on
# kp-model-y and kp-model-z (whose alias name alone is priced) with no request
# reaching the mock upstream.
ks_unpriced() {
  local code model before after
  code=$(ks_responses ok2 "$KS_CAP2" kp-model-x)
  echo "kp-model-x (priced): $code"
  [[ $code == 200 ]] || return 1
  before=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  for model in kp-model-y kp-model-z; do
    code=$(ks_responses "np-$model" "$KS_CAP2" "$model")
    echo "$model: $code $(cat "$OUT/ks-np-$model.out")"
    [[ $code == 403 && $(ks_j "np-$model" error.code) == '"model_not_priced"' ]] || return 1
    grep -q "kp-upstream-${model#kp-model-}" "$OUT/ks-np-$model.out" || return 1
  done
  after=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  echo "mock request count $before before, $after after"
  test "$before" = "$after"
}

ks_rotation() {
  local code
  code=$(ks_mgmt rotate POST "/key-policies/keys/$1/rotate" '{"new_key":"'"$KS_CAP_NEW"'"}')
  echo "rotate: $code $(cat "$OUT/ks-rotate.out")"
  [[ $code == 200 ]] || return 1
  ks_same_window "$2" || return 1
  if [[ $(ks_j usage "keys.$1") != "" ]]; then echo "the old key still has a window"; return 1; fi
}

# ks_restarted <rotated hash> <cap2 hash> <cap2 window before the stop>
ks_restarted() {
  ks_same_window "$1" || return 1
  echo "KS_CAP2's window: $(ks_j usage "keys.$2.weekly"), want $3 (spent 0.052)"
  [[ $(ks_j usage "keys.$2.weekly") == "$3" && $(ks_j usage "keys.$2.weekly.spent_usd") == 0.052 ]]
}

# ks_same_window <hash>: the key's window is KS_WINDOW with KS_RESETS and KS_SPENT.
ks_same_window() {
  ks_usage_is "$1" weekly.window_id "$KS_WINDOW" weekly.resets_at "$KS_RESETS" weekly.spent_usd "$KS_SPENT"
}

ks_reset() {
  local hash=$1 first code
  ks_window_of "$hash" || return 1
  first=$KS_WINDOW
  code=$(ks_mgmt reset POST "/key-policies/$hash/usage/reset" '{"expected_window_id":'"$first"'}')
  echo "reset: $code $(cat "$OUT/ks-reset.out")"
  [[ $code == 204 ]] && ks_usage_is "$hash" weekly '' || return 1
  code=$(ks_responses r4 "$KS_CAP_NEW" kp-model-x)
  echo "a call after the reset: $code"
  [[ $code == 200 ]] && ks_window_of "$hash" && [[ $KS_WINDOW != "$first" && $KS_SPENT == 0.026 ]] || return 1
  code=$(ks_mgmt reset POST "/key-policies/$hash/usage/reset" '{"expected_window_id":'"$first"'}')
  echo "retried reset: $code $(cat "$OUT/ks-reset.out")"
  [[ $code == 204 ]] && ks_same_window "$hash" || return 1
  code=$(ks_mgmt reset POST "/key-policies/$hash/usage/reset" '{"expected_window_id":"stale-window-id"}')
  echo "stale reset: $code $(cat "$OUT/ks-reset.out")"
  [[ $code == 409 && $(ks_j reset error) == '"spend_window_changed"' ]] && ks_same_window "$hash"
}

ks_schema1_refused() {
  local code
  code=$(ks_mgmt doc GET /key-policies)
  echo "GET /key-policies: $code $(cat "$OUT/ks-doc.out")"
  [[ $code == 200 && $(ks_j doc status) == '"broken"' ]] && grep -q 'weekly_limit needs schema 2' "$OUT/ks-doc.out" || return 1
  code=$(ks_responses broken "$KS_CAP_NEW" kp-model-x)
  echo "a key's request: $code $(cat "$OUT/ks-broken.out")"
  [[ $code == 503 ]]
}

# idle_setting_logged <bin> <dir>: the idle proxy's log has exactly one
# "idle close after 2s" line, in CPA's format ([date time] [...] [info ] ...),
# and cpa -h with an invalid value prints nothing about the variable.
idle_setting_logged() {
  local lines help
  lines=$(grep 'responses websocket: idle close after 2s' "$2/cpa.log" || true)
  help=$(CPA_RESPONSES_WS_IDLE_TIMEOUT=abc "$1/cpa" -h 2>&1 || true)
  echo "idle setting lines: $lines"
  echo "cpa -h lines naming the variable: $(grep -c CPA_RESPONSES_WS_IDLE_TIMEOUT <<<"$help" || true)"
  [[ $(grep -c . <<<"$lines") == 1 ]] &&
    grep -Eq '^\[[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9:]{8}\] \[[^]]*\] \[info *\] \[' <<<"$lines" &&
    ! grep -q CPA_RESPONSES_WS_IDLE_TIMEOUT <<<"$help"
}

# kp_start starts the key-policy proxy and waits until it answers /healthz.
kp_start() {
  (cd "$KP_DIR" && CPA_KEY_POLICY_FILE="$KP_DIR/key-policies.json" MANAGEMENT_PASSWORD="$MGMT_KEY" \
    exec "$KP_BIN/cpa" --config "$KP_DIR/config.yaml" >>"$KP_DIR/cpa.log" 2>&1) &
  KP_PID=$!
  pids+=("$KP_PID")
  local i
  for i in $(seq 1 60); do
    [[ $(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$KP_PORT/healthz" || true) == 200 ]] && return 0
    kill -0 "$KP_PID" 2>/dev/null || return 1
    sleep 1
  done
  return 1
}

kp_stop() {
  kill "$KP_PID" 2>/dev/null || true
  wait "$KP_PID" 2>/dev/null || true
}

# kp_get <name> <key> <path>: GET with a client key, save body and headers, print the status.
kp_get() {
  curl -sS -o "$OUT/kp-$1.out" -D "$OUT/kp-$1.headers" -w '%{http_code}' -H "Authorization: Bearer $2" "http://127.0.0.1:$KP_PORT$3"
}

# kp_post <name> <key> <path> <body>: POST with a client key, print the status.
kp_post() {
  curl -sS -o "$OUT/kp-$1.out" -D "$OUT/kp-$1.headers" -w '%{http_code}' -H "Authorization: Bearer $2" \
    -H 'Content-Type: application/json' --data-binary "$4" "http://127.0.0.1:$KP_PORT$3"
}

# kp_expect <name> <key> <model> <status> <error code or "">: POST /v1/responses and check the answer.
kp_expect() {
  local got
  got=$(kp_post "$1" "$2" /v1/responses '{"model":"'"$3"'","input":"key policy smoke"}')
  echo "kp_expect $1: status $got, body $(head -c 400 "$OUT/kp-$1.out")"
  test "$got" = "$4" || return 1
  [[ -z $5 ]] || grep -q "\"code\":\"$5\"" "$OUT/kp-$1.out"
}

# codex_entry <file> <slug>: print the top-level entry of the Codex-format
# "models" array whose slug is <slug>. Entries hold nested objects, so this
# counts braces outside strings instead of matching with grep.
codex_entry() {
  awk -v want="\"slug\":\"$2\"" '
    { s = s $0 }
    END {
      start = index(s, "\"models\":[")
      if (!start) exit 1
      depth = 0; instr = 0; esc = 0; entry = ""
      for (i = start + length("\"models\":["); i <= length(s); i++) {
        c = substr(s, i, 1)
        if (depth > 0) entry = entry c
        if (instr) { if (esc) esc = 0; else if (c == "\\") esc = 1; else if (c == "\"") instr = 0; continue }
        if (c == "\"") { instr = 1; continue }
        if (c == "{") { if (depth == 0) entry = c; depth++ }
        else if (c == "}") { depth--; if (depth == 0 && index(entry, want)) { print entry; exit 0 } }
        else if (c == "]" && depth == 0) break
      }
      exit 1
    }' "$1"
}

# kp_codex_list: the guest key's Codex-format model list lists kp-model-x and
# hides kp-model-y.
kp_codex_list() {
  local code x y
  code=$(kp_get models-codex "$KP_GUEST" '/v1/models?client_version=0.174.0')
  x=$(codex_entry "$OUT/kp-models-codex.out" kp-model-x) || true
  y=$(codex_entry "$OUT/kp-models-codex.out" kp-model-y) || true
  echo "kp_codex_list: status $code; kp-model-x ${x:0:200}; kp-model-y ${y:0:200}"
  test "$code" = 200 && [[ $x == *'"visibility":"list"'* && $y == *'"visibility":"hide"'* ]]
}

# kp_reserve_refused <name> <model> <unix reset>: on /v1/responses, Codex's
# 429 usage_limit_reached with code spend_limit_reached (the shape Codex shows
# and never retries), Retry-After pointing at the reset (within 30 s), the
# account's weekly reset in X-Codex-Secondary-Reset-At and "Try again at" in
# the message.
kp_reserve_refused() {
  kp_expect "$1" "$KP_RESERVE" "$2" 429 spend_limit_reached || return 1
  local ra want weekly
  ra=$(grep -i '^retry-after:' "$OUT/kp-$1.headers" | tr -dc '0-9')
  weekly=$(grep -i '^x-codex-secondary-reset-at:' "$OUT/kp-$1.headers" | tr -dc '0-9')
  want=$(($3 - $(date +%s)))
  echo "kp_reserve_refused $1: Retry-After $ra, want about $want; X-Codex-Secondary-Reset-At $weekly, want $3"
  [[ -n $ra ]] && ((ra >= want - 30 && ra <= want + 30)) && [[ $weekly == "$3" ]] &&
    grep -q '"type":"usage_limit_reached"' "$OUT/kp-$1.out" && grep -q 'Try again at' "$OUT/kp-$1.out"
}

# kp_accounts <name>: GET the reserve key's accounts view and write it to
# kp-accounts-<name>.txt with one account per line.
kp_accounts() {
  local code
  code=$(kp_mgmt GET "/key-policies/$(sha256_hex "$KP_RESERVE")/accounts")
  echo "kp_accounts $1: $code $(cat "$OUT/kp-mgmt.out")"
  [[ $code == 200 ]] || return 1
  awk '{gsub(/\{"auth_id"/, "\n&"); print}' "$OUT/kp-mgmt.out" >"$OUT/kp-accounts-$1.txt"
}

# kp_find_account_a sets KP_A_ID and KP_A_OBSERVED from the account whose
# weekly reading is 15% left (account a; account b has 10% left).
kp_find_account_a() {
  local line
  kp_accounts before || return 1
  line=$(grep '"weekly":{"known":true,"left_percent":15,' "$OUT/kp-accounts-before.txt") || return 1
  KP_A_ID=$(sed 's/^{"auth_id":"\([^"]*\)".*/\1/' <<<"$line")
  KP_A_OBSERVED=$(grep -o '"weekly":{[^}]*}' <<<"$line" | grep -o '"observed_at":"[^"]*"')
  echo "account a: $KP_A_ID, weekly $KP_A_OBSERVED"
  [[ -n $KP_A_ID && -n $KP_A_OBSERVED ]]
}

# kp_restored_reading: account a's weekly reading is known at 15% left and
# carries the observed_at it had before the restart.
kp_restored_reading() {
  local line weekly
  [[ -n $KP_A_ID && -n $KP_A_OBSERVED ]] || return 1
  kp_accounts after || return 1
  line=$(grep -F "{\"auth_id\":\"$KP_A_ID\"," "$OUT/kp-accounts-after.txt") || return 1
  weekly=$(grep -o '"weekly":{[^}]*}' <<<"$line")
  echo "account a after the restart: $weekly (want $KP_A_OBSERVED)"
  grep -q '"known":true,"left_percent":15,' <<<"$weekly" && grep -qF "$KP_A_OBSERVED" <<<"$weekly"
}

kp_route_refused() {
  local got
  got=$(kp_post images "$KP_GUEST" /v1/images/generations '{"model":"kp-model-x","prompt":"x"}')
  echo "kp_route_refused: status $got, body $(cat "$OUT/kp-images.out")"
  test "$got" = 403 && grep -q '"code":"route_not_allowed"' "$OUT/kp-images.out"
}

# kp_duplicate_model: the model check reads the first "model" key, an upstream
# parser may read the last; such a body is refused before any account.
kp_duplicate_model() {
  local before after got path
  before=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  for path in /v1/responses /backend-api/codex/responses; do
    got=$(kp_post dup "$KP_GUEST" "$path" '{"model":"kp-model-x","input":"x","stream":false,"model":"kp-model-y"}')
    echo "kp_duplicate_model $path: status $got, body $(head -c 300 "$OUT/kp-dup.out")"
    test "$got" = 400 && grep -q '"code":"duplicate_model_field"' "$OUT/kp-dup.out" || return 1
  done
  after=$(curl -s "http://127.0.0.1:$MOCK/_mock/requests")
  echo "kp_duplicate_model: mock request count $before before, $after after"
  test "$before" = "$after"
}

kp_no_keys_left() {
  local key code got
  for key in "$KP_GUEST" "$KP_RESERVE" "$KP_OWNER"; do
    code=$(kp_mgmt DELETE "/key-policies/keys/$(sha256_hex "$key")")
    echo "delete: $code $(cat "$OUT/kp-mgmt.out")"
    [[ $code == 200 ]] || return 1
  done
  got=$(curl -sS -o "$OUT/kp-nokeys.out" -w '%{http_code}' "http://127.0.0.1:$KP_PORT/v1/models")
  echo "kp_no_keys_left: status $got, body $(cat "$OUT/kp-nokeys.out")"
  test "$got" = 401 && grep -q '"code":"no_client_keys"' "$OUT/kp-nokeys.out"
}

kp_broken() {
  local got
  got=$(kp_get broken "$KP_OWNER" /v1/models)
  echo "kp_broken: status $got, body $(cat "$OUT/kp-broken.out")"
  test "$got" = 503 && grep -q '"code":"key_policy_unavailable"' "$OUT/kp-broken.out"
}

# kp_mgmt <method> <path> [body]: call /v0/management, save the body to kp-mgmt.out, print the status.
kp_mgmt() {
  local args=(-sS -o "$OUT/kp-mgmt.out" -w '%{http_code}' -X "$1" -H "Authorization: Bearer $MGMT_KEY")
  [[ -z ${3:-} ]] || args+=(-H 'Content-Type: application/json' --data-binary "$3")
  curl "${args[@]}" "http://127.0.0.1:$KP_PORT/v0/management$2"
}

kp_mgmt_grep() {
  local code
  code=$(kp_mgmt "$1" "$2")
  echo "kp_mgmt $1 $2: $code $(cat "$OUT/kp-mgmt.out")"
  test "$code" = 200 && grep -q "$3" "$OUT/kp-mgmt.out"
}

kp_create_keys() {
  local key policy code
  for key in "$KP_GUEST" "$KP_RESERVE"; do
    policy=$1
    [[ $key == "$KP_RESERVE" ]] && policy=$2
    code=$(kp_mgmt POST /key-policies/keys '{"key":"'"$key"'","policy":'"$policy"'}')
    echo "create $key: $code $(cat "$OUT/kp-mgmt.out")"
    [[ $code == 200 ]] || return 1
    test "$(kp_get "ready-$key" "$key" /v1/models)" = 200 || return 1
  done
}

kp_lifecycle() {
  local old new code
  old=$(sha256_hex "$KP_ROT_OLD")
  new=$(sha256_hex "$KP_ROT_NEW")
  code=$(kp_mgmt POST /key-policies/keys '{"key":"'"$KP_ROT_OLD"'","policy":'"$1"'}')
  echo "create: $code $(cat "$OUT/kp-mgmt.out")"
  [[ $code == 200 ]] || return 1
  kp_expect rot1 "$KP_ROT_OLD" kp-model-y 403 model_not_found || return 1
  code=$(kp_mgmt POST "/key-policies/keys/$old/rotate" '{"new_key":"'"$KP_ROT_NEW"'"}')
  echo "rotate: $code $(cat "$OUT/kp-mgmt.out")"
  [[ $code == 200 ]] || return 1
  kp_mgmt_grep GET /key-policies "\"$new\"" || return 1
  if grep -q "\"$old\"" "$OUT/kp-mgmt.out"; then echo "the old key's policy is still stored"; return 1; fi
  kp_expect rot2 "$KP_ROT_NEW" kp-model-y 403 model_not_found || return 1 # the policy moved
  kp_expect rot3 "$KP_ROT_OLD" kp-model-x 401 "" || return 1
  code=$(kp_mgmt DELETE "/key-policies/keys/$new")
  echo "delete: $code $(cat "$OUT/kp-mgmt.out")"
  [[ $code == 200 ]] || return 1
  kp_expect rot4 "$KP_ROT_NEW" kp-model-x 401 "" || return 1
  kp_mgmt_grep GET /key-policies '"status":"ok"' || return 1
  if grep -q "\"$new\"" "$OUT/kp-mgmt.out"; then echo "the deleted key's policy is still stored"; return 1; fi
  kp_mgmt_grep GET /api-keys "$KP_OWNER" || return 1
  ! grep -q "$KP_ROT_NEW" "$OUT/kp-mgmt.out"
}

kp_repair() {
  local code
  code=$(kp_mgmt PUT /key-policies "$(cat "$OUT/key-policies.saved.json")")
  echo "repair: $code $(cat "$OUT/kp-mgmt.out")"
  [[ $code == 200 ]] || return 1
  test "$(kp_get repaired "$KP_OWNER" /v1/models)" = 200 &&
    kp_expect repaired-guest "$KP_GUEST" kp-model-y 403 model_not_found
}

# row_id <rows> <status> <n>: the id of the n-th oldest row with that status.
row_id() {
  awk -F'\t' -v s="$2" '$3==s {print $1}' <<<"$1" | sort -n | sed -n "$3p"
}

not_grep() { ! grep -Eq "$1" "$2"; }

die() {
  printf 'custom-verify: %s\n' "$@" >&2
  exit 1
}

main "$@"
