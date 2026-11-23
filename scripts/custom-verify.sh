#!/usr/bin/env bash
# Phi's fork: prove the fork's behaviour with one command, for people and agents.
#
# Usage: scripts/custom-verify.sh [check|smoke|all]   (default: all)
#   check  gofmt, go vet and tests for the fork's code, and a build of ./cmd/...
#   smoke  Start the real proxy against a local mock upstream with
#          CPA_REQUEST_LOG_DB set, send requests through it, and read them back
#          with reqlog: bodies rebuild byte for byte, keys are masked, a failed
#          request keeps the upstream error. No accounts or network needed.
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
failures=0
pids=()

main() {
  local mode=${1:-all}
  case $mode in
    check | smoke | all) ;;
    -h | --help) sed -n '2,19p' "$0"; return 0 ;;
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
  local fork=(internal/reqlogdb internal/logging/request_logger_sqlite.go cmd/reqlog scripts/verify)
  gofmt_clean() {
    local bad
    bad=$(gofmt -l "${fork[@]}")
    [[ -z $bad ]] || { echo "Not gofmt-formatted: $bad"; return 1; }
  }
  export CGO_ENABLED=1
  step "gofmt on the fork's code" gofmt_clean
  step "go vet on the fork's packages" go vet ./internal/reqlogdb/ ./cmd/reqlog/ ./scripts/verify/...
  step "go test reqlogdb, logging, api" go test -skip "$FLAKY" ./internal/reqlogdb/ ./internal/logging/ ./internal/api/...
  step "go build ./cmd/..." go build -o /dev/null ./cmd/...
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
}

free_port() {
  local p i
  for i in $(seq 1 50); do
    p=$((20000 + RANDOM % 10000))
    (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null || { echo "$p"; return 0; }
  done
  return 1
}

sha256_prefix() {
  if command -v sha256sum >/dev/null; then printf '%s' "$1" | sha256sum | cut -c1-8; else printf '%s' "$1" | shasum -a 256 | cut -c1-8; fi
}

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
    go build -o "$bin/mock" ./scripts/verify/mockupstream; } >>"$OUT/smoke.log" 2>&1; then
    echo "FAIL smoke: build cpa, reqlog and the mock upstream (see $SHOW/smoke.log)"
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
  (cd "$run" && CPA_REQUEST_LOG_DB="$run/requests.sqlite" exec "$bin/cpa" --config "$run/config.yaml" >"$run/cpa.log" 2>&1) &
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
