# AGENTS.md

Go 1.26+ proxy server providing OpenAI/Gemini/Claude/Codex compatible APIs with OAuth and round-robin load balancing.

## Repository
- GitHub: https://github.com/router-for-me/CLIProxyAPI

## Commands
```bash
gofmt -w . # Format (required after Go changes)
go build -o cli-proxy-api ./cmd/server # Build
go run ./cmd/server # Run dev server
go test ./... # Run all tests
go test -v -run TestName ./path/to/pkg # Run single test
go build -o test-output ./cmd/server && rm test-output # Verify compile (REQUIRED after changes)
```
- Common flags: `--config <path>`, `--tui`, `--standalone`, `--local-model`, `--no-browser`, `--oauth-callback-port <port>`

## Config
- Default config: `config.yaml` (template: `config.example.yaml`)
- `.env` is auto-loaded from the working directory
- Auth material defaults under `auths/`
- Storage backends: file-based default; optional Postgres/git/object store (`PGSTORE_*`, `GITSTORE_*`, `OBJECTSTORE_*`)

## Architecture
- `cmd/server/` — Server entrypoint
- `internal/api/` — Gin HTTP API (routes, middleware, modules)
- `internal/api/modules/amp/` — Amp integration (Amp-style routes + reverse proxy)
- `internal/thinking/` — Main thinking/reasoning pipeline. `ApplyThinking()` (apply.go) parses suffixes (`suffix.go`, suffix overrides body), normalizes config to canonical `ThinkingConfig` (`types.go`), normalizes and validates centrally (`validate.go`/`convert.go`), then applies provider-specific output via `ProviderApplier`. Do not break this "canonical representation → per-provider translation" architecture.
- `internal/runtime/executor/` — Per-provider runtime executors (incl. Codex WebSocket)
- `internal/translator/` — Provider protocol translators (and shared `common`)
- `internal/registry/` — Model registry + remote updater (`StartModelsUpdater`); `--local-model` disables remote updates
- `internal/store/` — Storage implementations and secret resolution
- `internal/managementasset/` — Config snapshots and management assets
- `internal/cache/` — Request signature caching
- `internal/watcher/` — Config hot-reload and watchers
- `internal/wsrelay/` — WebSocket relay sessions
- `internal/usage/` — Usage and token accounting
- `internal/home/` — CLIProxyAPIHome control plane integration (bootstrap, RESP communication, dispatch coordination)
- `internal/tui/` — Bubbletea terminal UI (`--tui`, `--standalone`)
- `sdk/cliproxy/` — Embeddable SDK entry (service/builder/watchers/pipeline)
- `test/` — Cross-module integration tests

## Shared Credential Logic
- Implement shared credential rules once in CLIProxyAPI and expose them through its public SDK. CLIProxyAPIHome must call the SDK directly and keep only project-specific logic, such as persistence and cluster scheduling.
- Verify that CLIProxyAPIHome inherits compatible rule changes for existing providers by updating only the CLIProxyAPI dependency in `go.mod`.

## Code Conventions
- Keep changes small and simple (KISS)
- Comments in English only
- If editing code that already contains non-English comments, translate them to English (don’t add new non-English comments)
- For user-visible strings, keep the existing language used in that file/area
- New Markdown docs should be in English unless the file is explicitly language-specific (e.g. `README_CN.md`)
- As a rule, do not make standalone changes to `internal/translator/`. You may modify it only as part of broader changes elsewhere.
- If a task requires changing only `internal/translator/`, run `gh repo view --json viewerPermission -q .viewerPermission` to confirm you have `WRITE`, `MAINTAIN`, or `ADMIN`. If you do, you may proceed; otherwise, file a GitHub issue including the goal, rationale, and the intended implementation code, then stop further work.
- `internal/runtime/executor/` should contain executors and their unit tests only. Place any helper/supporting files under `internal/runtime/executor/helps/`.
- Do not use `github.com/tidwall/gjson`, `github.com/tidwall/sjson`, Go's standard `encoding/json`, Go's standard `encoding/base64`, or Go's standard `regexp`. Always use `github.com/MoeForge/moego/json`, `github.com/MoeForge/moego/ojson`, `github.com/MoeForge/moego/base64`, and `github.com/MoeForge/moego/regexp` for all JSON, Base64, and regular expression operations. All JSON write operations (`Set`, `SetRaw`, `Delete`, etc.) MUST be performed on `*ojson.Doc` (`ojson.NewDoc` / `ojson.NewDocString`), passing `*ojson.Doc` across mutation stages and serializing only once at the final exit (`doc.Bytes()` / `doc.String()`), rather than mutating raw `[]byte` or `string` payloads directly.
- Payload configuration MUST be the final semantic barrier before sending requests in every executor, including streaming, WebSocket, continuation, retry/fallback, image, and token-count paths where applicable. Complete all built-in payload translation, normalization, injection, and cleanup first, then evaluate and apply user payload rules exactly once to the final business payload. No subsequent logic may overwrite configured values or restore filtered fields. Only necessary transport framing, serialization, signature calculation, and read-only validation may follow without changing business payload semantics. Add regression tests when introducing or changing request-building paths to enforce this ordering.
- Follow `gofmt`; keep imports goimports-style; wrap errors with context where helpful
- Do not use `log.Fatal`/`log.Fatalf` (terminates the process); prefer returning errors and logging via logrus
- Shadowed variables: use method suffix (`errStart := server.Start()`)
- Wrap defer errors: `defer func() { if err := f.Close(); err != nil { log.Errorf(...) } }()`
- Use logrus structured logging; avoid leaking secrets/tokens in logs
- Avoid panics in HTTP handlers; prefer logged errors and meaningful HTTP status codes
- Timeouts are allowed only during credential acquisition; after an upstream connection is established, do not set timeouts for any subsequent network behavior. Intentional exceptions that must remain allowed are the Codex websocket liveness deadlines in `internal/runtime/executor/codex_websockets_executor.go`, the wsrelay session deadlines in `internal/wsrelay/session.go`, the management APICall timeout in `internal/api/handlers/management/api_tools.go`, the `cmd/fetch_antigravity_models` utility timeouts, and the per-attempt remote model catalog fetch timeout in `internal/registry/catalog_sources.go`
- Avoid wall-clock `time.Sleep` in TTL, expiration, ordering, or cache-eviction unit tests due to platform timer granularity (e.g. Windows default timer resolution of ~15.6ms) and CI jitter under load; prefer controllable clocks (`nowFunc` / mock clock), explicit timestamp manipulation, or deterministic synchronization primitives.
- Note: if modifying features that involve CLIProxyAPIHome, check if corresponding updates are needed in the CLIProxyAPIHome repository.
- Endpoints under the `/v0/management` base URL are deprecated and no longer maintained. For any feature changes, do not modify endpoints under `/v0/management` unless necessary to fix compilation errors.

## Phi's fork (`custom` branch)

This checkout is Phi's fork `github.com/ttphi88/CLIProxyAPI` (remote `origin`); upstream `router-for-me/CLIProxyAPI` is the remote `upstream`. `main` tracks `upstream/main` and gets no fork commits. Phi's commits live on `custom` (prefix `local:`): the SQLite request log (`internal/reqlogdb/`, `internal/logging/request_logger_sqlite.go`, `cmd/reqlog/`; how it works: `cmd/reqlog/README.md`), client-key policies (`internal/keypolicy/`, on when `CPA_KEY_POLICY_FILE` is set; how it works and its upstream hooks, each marked `// fork: client-key policy`: `internal/keypolicy/README.md`; it saves the accounts' last quota readings to `quota-readings.json` next to the policy file, whose open risks the README lists) and `scripts/custom-update.sh`.

- Rebase `custom`, never merge. Keep it linear on top of an upstream release tag; never merge `upstream/main`, `main` or a tag into it.
- Update for a new upstream release with `scripts/custom-update.sh` (optionally a tag argument). It rebases `custom` onto the newest `v*` tag with git rerere, runs the tests in a `golang:1.26` container, builds the image `localhost/cli-proxy-api:custom-<tag>-<commit>`, saves it to `/srv/cpa-images/` when that folder is writable (zbook), and pushes with `--force-with-lease`. `--no-rebase` builds the checkout as is; `--no-push` skips the push.
- On a rebase conflict rerere hasn't seen, the script stops and lists the files: fix them, `git add` them, `git rebase --continue`, then run the script again.
- Because `custom` is rewritten on each update, update another checkout with `git fetch origin && git reset --hard origin/custom`, after checking that `git status` and `git log origin/custom..custom` show nothing that would be lost.
- Idle Responses WebSockets: `CPA_RESPONSES_WS_IDLE_TIMEOUT` (a Go duration such as `10m`; unset, empty or `0` is off) closes a client's `GET /v1/responses` socket with code 1000 `idle timeout` once no turn has run and the client has sent no request (`response.create` or `response.append`; `response.interrupt` doesn't count) for that long. A socket in Codex response-steering (duplex) mode is never idle-closed; CPA warns once when one opens. Code in `sdk/api/handlers/openai/openai_responses_websocket_idle.go`, hooks marked `// fork: idle close`.
- WebSocket turn log: with `CPA_REQUEST_LOG_DB` set, each turn on a Responses WebSocket gets its own row with method `WS` beside the connection's `GET` row, written at connection close, whatever `request-log` says. A socket in Codex response-steering (duplex) mode gets a single `WS` row holding every turn, and its timeline stays in memory until the client disconnects. Code in `internal/logging/request_logger_sqlite_ws.go`, hooks marked `// fork: ws turn log`; how it works: `cmd/reqlog/README.md`.
- Calls and the traffic API: with `CPA_REQUEST_LOG_DB` set, every usage record also becomes a row of the request log's `calls` table (hook marked `// fork: request log calls`); `reqlog-api` (`internal/reqlogapi`, `cmd/reqlog-api`, in the image) serves read-only SQL, thread turns, stored parts and three endpoints for pm.manifera.com's Company AI Usage page, each `/v1/` request with a caller's key from `REQLOG_API_KEYS_FILE` (hashes only; publish it only on `127.0.0.1` behind access control too, such as a Tailscale grant), and `reqlog <db> backfill-calls <usage.sqlite>` copies older CPAMP events once. How it works: `cmd/reqlog/README.md` ("Calls"); the API's docs are `internal/reqlogapi/docs.md`, and its synthetic fixture is written by `go run ./internal/reqlogapi/fixture/fixturegen -out <dir>`.
- Keep upstream files close to upstream: put fork code in new files, and keep edits to upstream files to a few lines so rebases stay easy.
- Tests without the script: `go test ./internal/reqlogdb/ ./internal/logging/ ./internal/api/...` and `go build ./cmd/...`. The SQLite driver needs CGO (`CGO_ENABLED=1`, a C compiler). The image also contains `/usr/local/bin/reqlog`.
- Deployment (Phi's zbook) loads the saved image as user `phi` and runs the stack in Phi's `cliproxy` repo; agents in this repo don't deploy. Never commit configs, auth files, request-log databases or `.bench/`.

### Verification

`scripts/custom-verify.sh` proves the fork's behaviour with one command. Run it before you report a change done; review agents run it too.

- `scripts/custom-verify.sh check`: gofmt, go vet and the tests for the fork's code, and `go build ./cmd/...`.
- `scripts/custom-verify.sh smoke`: builds the proxy, starts it against `scripts/verify/mockupstream` with `CPA_REQUEST_LOG_DB` set, sends requests through it and reads them back with `reqlog`. It checks that unauthenticated requests get 401, bodies rebuild byte for byte, the logged response equals what the client got, keys are masked, and a failed request keeps the upstream error. A second proxy with `CPA_KEY_POLICY_FILE` set and two mock accounts checks client-key policies: model refusals and lists, weekly reserves with `Retry-After`, the same reserve after a SIGTERM restart from the saved quota readings (`quota-readings.json`, mode 0600) with no request to the account, route refusals, key create, rotate and delete through management, and a missing policy file. A third proxy with `passthrough-headers` on, a mock Codex account and two mock Claude accounts checks weekly spend limits: the price push, the key's Claude and Codex limit headers in place of the account's on success and on an upstream 429, the 429s at the limit over HTTP and the Responses WebSocket with no upstream request, `count_tokens`, unpriced models and aliases, both usage endpoints, reset with its receipt, rotation, a restart, and the schema 1 and 2 rules. No accounts needed.
- `scripts/verify/key-spend-e2e.sh <codex> <claude>` runs the real Codex and Claude Code CLIs, isolated (temporary homes, a fake key, a proxy on a closed port for every host but 127.0.0.1), against a local proxy and the mock with a key at its weekly limit: Codex must stop with its usage-limit message and the reset time after one request, and `claude -p` must print a rate-limit error. Then a key refused by its weekly reserve runs both: Codex after one request and `claude -p` in OAuth mode must print the reserve refusal's message with the account's weekly and five-hour windows.
- `scripts/custom-verify.sh` runs both. Each check prints a PASS or FAIL line; the last line is `RESULT: PASS` or `RESULT: FAIL` with the evidence folder (default `${TMPDIR:-/tmp}/cpa-verify/<time>-<commit>`, outside the repo). Exit code 0 means every check passed.
- Without Go and a C compiler, the script runs itself in `golang:1.26-bookworm` with podman or docker; `CPA_VERIFY_CONTAINER=1` forces that.
- Never weaken an assertion to make a run pass. When upstream behaviour changes what the smoke sees, fix the script in a `local:` commit and say why.
