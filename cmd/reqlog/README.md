# SQLite request log

Set `CPA_REQUEST_LOG_DB` to a file path and the proxy writes every request and response to that SQLite database instead of one text file per request in `logs/`. The `request-log` setting does not affect it; unset the variable to switch it off.

```bash
CPA_REQUEST_LOG_DB=/data/requests.sqlite ./cli-proxy-api --config config.yaml
```

## What is stored

One row in `requests` per proxied request (management endpoints are never logged):

- Time, duration, method, URL (sensitive query values masked), status, model.
- `key_hash`: sha256 hex of the client key, the same hash the dashboard uses for key aliases.
- Request headers as JSON, with authorization and key headers masked.
- The client's request body, deduplicated (below).
- The response exactly as sent to the client: the raw event stream for streamed requests.
- `upstream`: the request sent upstream, its response and errors, only when the request failed (status 400 or higher, or an upstream error). On success it repeats the client request.

Every blob is zstd-compressed.

## WebSocket turns

A Responses WebSocket (`GET /v1/responses` or `/backend-api/codex/responses` with `Upgrade: websocket`, as Codex uses) carries many turns on one connection. When the connection closes, the logger stores:

- The connection's `GET` row: its time, duration, status and headers as for any request, an empty body, and as response the events that came before the first turn (usually none).
- One row per turn with method `WS`, the connection's `request_id`, URL, `key_hash` and headers, and:
  - `ts`: when the proxy started the turn, taking the client's frame (`response.create` or `response.append`) from its queue; `duration_ms`: until the event that ended the turn (the one that sets its status), or its last response event when nothing ended it.
  - `model` and body: the frame as the client sent it (trimmed of surrounding whitespace), deduplicated like any body, so the `input` items repeated across turns are stored once.
  - response: the turn's events as the proxy logged them, each with its `Timestamp:` and `Event: websocket.<kind>` lines: what the proxy sent back, and a `websocket.disconnect` when the connection ended during or after the turn.
  - status from the turn's first ending event: 200 for `response.completed`, `response.done` or `response.incomplete`; 502 for `response.failed`; for `error`, its `status` (or `status_code`), else 500; 0 when the turn has no ending event, as when the client disconnected mid-turn.
  - no `upstream`: upstream errors stay on the `GET` row.

Some frames get no row: one the proxy rejects as stale after an upstream loss, and one of only whitespace. Their error event sits in the previous turn's response, after that turn's ending event, so it changes neither that turn's status nor its duration.

In Codex response-steering (duplex) mode (`upstream.codex.response-steering: true`), the proxy hands the client's later frames straight to the upstream connection, and only the first frame is logged as a request. Such a socket gets one `WS` row: the first frame as its body, the events of every later turn in its response, the status and duration of the first turn to end, and the first frame's model. Steering sockets are never idle-closed, so their timeline stays in memory until the client disconnects.

The `GET` row and its turn rows are written in one transaction. A timeline whose format the logger doesn't recognise is stored whole as the `GET` row's response, with a warning in CPA's log. `method = 'WS'` is a convention of this database, not an HTTP method. A connection's turns, in order: `SELECT id, ts, status, model FROM requests WHERE request_id = ? AND method = 'WS' ORDER BY id`.

This works whatever `request-log` says: the middleware marks every request the SQLite logger records, and the WebSocket handler keeps its timeline for marked requests (hooks marked `// fork: ws turn log`). The timeline stays in memory until the connection closes; `CPA_RESPONSES_WS_IDLE_TIMEOUT` ends idle connections.

## Calls

Every usage record CPA publishes, one per upstream model call, also becomes a row of the `calls` table: time (`ts`, fixed-width UTC such as `2026-12-09T01:39:15.577Z`, so text order is time order), `request_id`, session and parent session, `key_hash`, model, provider, stream flag, tokens, latency, time to first token, and failure with the upstream status. A usage plugin registered by name when `CPA_REQUEST_LOG_DB` is set builds the rows (`internal/api/request_log_calls.go`, hook marked `// fork: request log calls`), and the request log's one writer goroutine stores them from a queue of their own.

- Sessions follow `coreusage.SessionIDs`, the rule the Redis usage feed to CPAMP uses, so CPAMP's events and the calls name the same thread.
- Tokens follow `coreusage.EnsureTokenBreakdownForProvider`, the same for every provider: `input_tokens` = `uncached_input_tokens` + `cache_read_tokens` + `cache_write_tokens`, and `output_tokens` includes `reasoning_tokens`.
- `request_id` equals the `requests` row's. The calls of a Responses WebSocket share the connection's `request_id`; a call belongs to the `WS` turn row with the latest `ts` at or before its own (compare parsed times: `requests.ts` trims trailing zeros, so its text order can be wrong within a second; and compare in milliseconds, the precision of `calls.ts`, because a row in the same millisecond as its call can carry more digits and look later).
- When the calls queue (256 calls) is full, a call is dropped with a warning, like a request row, so counts can differ slightly from CPAMP's. Calls never take a request row's place.

`reqlog <db> backfill-calls <usage.sqlite>` copies CPAMP's usage events older than the first `calls` row into `calls`, in one transaction, and prints how many it inserted. A second run inserts nothing. Backfilled rows take CPAMP's normalized input columns and its `output_tokens` and `total_tokens` as CPAMP stored them.

The read-only API for agents, `reqlog-api` (`internal/reqlogapi`, `cmd/reqlog-api`), serves SQL over `calls`, `requests` and two views, the turns of a thread with their content, and stored parts, plus three endpoints for pm.manifera.com's Company AI Usage page: threads with previews, keys, and a thread's prompts and replies only. Its page at `/` documents it. It reads `REQLOG_API_KEYS_FILE`, `REQLOG_API_REQUEST_LOG`, `REQLOG_API_USAGE_DB` (CPAMP's database, for key names), `REQLOG_API_LISTEN` (default `127.0.0.1:8319`; a container sets `:8319`), `REQLOG_API_BASE_URL` and optionally `REQLOG_API_DOCS` (a docs template). It opens both databases read-only; a WAL database it opens needs its writer running (or its `-wal` and `-shm` files present), because a reader in a read-only folder can't create them. SQL reads only the request log: the `keys` view gets CPAMP's key names from a function that reads them over a separate connection.

Every `/v1/` request needs `Authorization: Bearer <key>` of a caller listed in `REQLOG_API_KEYS_FILE`; `GET /` stays open. The file has one `<name> <sha256 hex of the key>` per line, with blank lines and `#` comments skipped, so it holds no key itself. Make an entry with `printf '%s' "$KEY" | sha256sum`. A missing, empty or malformed file stops the API at start, and each request logs the caller's name. Still publish it only on `127.0.0.1`, in front of access control such as a Tailscale Service grant. It refuses to start while the old `REQLOG_API_KEY_FILE` (CPA's management key) is set.

The Board endpoints run fixed statements pinned to indexes with `INDEXED BY`, so SQLite fails a statement rather than scan `calls` or `requests` if an index is gone; `TestBoardPlansUseIndexes` checks every plan. Client context, such as Claude Code's `<system-reminder>` blocks or Codex's `<environment_context>`, has item kind `context` and is left out of messages; `internal/reqlogapi/context.go` lists how each block starts.

## Deduplication

Clients resend the whole conversation on every turn. The logger cuts a JSON body into a head plus parts: `system`, `tools`, `instructions` and `systemInstruction` whole, and each element of `messages`, `input` and `contents`. Each part is stored once in `blobs`, keyed by its sha256 (first 16 bytes). A request row keeps the head and the list of part hashes. On 3,490 real Claude Code requests (1.38 GB of bodies) the database was 50 MB.

## Reading it

Bodies are compressed and split, so use the `reqlog` command:

```bash
go build -o reqlog ./cmd/reqlog
./reqlog requests.sqlite list 20
./reqlog requests.sqlite show 42            # request body, rebuilt byte for byte
./reqlog requests.sqlite show 42 response   # or: upstream, headers
```

Metadata columns are plain SQL: `sqlite3 requests.sqlite "SELECT model, count(*) FROM requests GROUP BY 1"`.

## Limits

- Writes run on one background goroutine with a queue of 32 requests, and a separate queue of 256 calls; a WebSocket connection and its turns take one place. When the queue is full, records are dropped with a warning; requests are never slowed down.
- Records still in the queue when the process stops are lost, and so are the turns of WebSocket connections still open.
- There is no automatic retention. Delete old rows with SQL; blobs no longer referenced stay until a cleanup removes them.
