# CPA traffic API

This API answers questions about the traffic of a CLIProxyAPI (CPA) server: model calls, tokens, threads, timing, and the stored requests and responses. It is read-only. Base URL: `{{.BaseURL}}`.

Read this whole page before your first query. Fetch it with `curl -sS {{.BaseURL}}/`. A tool that summarizes web pages drops the schema details below.

## Authentication

Send the CPA management key as a bearer token on every `/v1/` request:

```sh
-H "Authorization: Bearer $CPA_MANAGEMENT_KEY"
```

If `CPA_MANAGEMENT_KEY` isn't set, ask the user for the key. Never print the key or write it to a file.

## Keep large results out of your context

- Aggregate in SQL with `GROUP BY`. Don't fetch rows to count them yourself.
- For a chart or any result you will process, request CSV and save it to a file with `-o`, then read the file with a script.
- JSON results stop at 500 rows and end with `"truncated": true`. CSV stops at 200,000 rows.

## Example: chart a key's tokens per day and model

```sh
curl -sS -H "Authorization: Bearer $CPA_MANAGEMENT_KEY" \
  --data-binary @- "{{.BaseURL}}/v1/query?format=csv" -o tokens.csv <<'SQL'
SELECT date(c.ts, 'localtime') AS day, c.model, sum(c.total_tokens) AS tokens
FROM calls c JOIN keys k USING (key_hash)
WHERE k.name = 'team-a'
  AND c.ts >= strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-7 days')
GROUP BY day, c.model
ORDER BY day, c.model
SQL
```

Then plot `tokens.csv` with a script.

## Endpoints

| Method and path | Returns |
|---|---|
| `GET /` | This page |
| `POST /v1/query?format=json\|csv` | The result of one SQL `SELECT`. The body is the statement as plain text. |
| `GET /v1/threads/{session_id}/turns?from=1&limit=20&item_chars=2000` | One page of a thread's turns: new input, output, timing, and what the gap before each turn was spent on |
| `GET /v1/requests/{id}/{part}` | One stored part of a request row, decoded: `request`, `response`, `upstream` or `headers` |

Errors return JSON `{"error": "...", "hint": "..."}` with status 400, 401, 404 or 504. A query that runs longer than 20 seconds stops with 504.

## Schema

The SQL dialect is SQLite. Times are UTC text in RFC 3339, such as `2026-12-09T01:39:15.577Z`.

- Compare times with `strftime('%Y-%m-%dT%H:%M:%SZ', ...)`. Don't compare with `datetime(...)`: its output has a space instead of `T` and compares wrongly as text.
- Group by local day with `date(ts, 'localtime')`. Local time is the server's time zone, `{{.TimeZone}}`.
- `percentile(x, p)` is an aggregate for the p-th percentile, p from 0 to 100.

{{.Schema}}

## Threads, turns and side calls

A thread is one client session, such as one Claude Code conversation or one Codex task. Each model call in it is a turn. A subagent's thread has `parent_session_id` set.

A thread with one call is usually a side call that a client makes on its own, such as a title or a safety check. Use `WHERE calls > 1` on `threads` to count conversations only.

The turns endpoint is the only way to read content. Each turn has `gap_before_ms`, the time since the previous turn ended, and `gap_kind`: `tool` when the turn starts with tool results, `user` when it starts with a user message.

## Recipes

Threads of a key in the last 3 days, by size:

```sql
SELECT CASE WHEN calls = 1 THEN '1' WHEN calls <= 5 THEN '2-5' WHEN calls <= 25 THEN '6-25'
            WHEN calls <= 100 THEN '26-100' ELSE '100+' END AS size,
       count(*) AS threads
FROM threads t JOIN keys k USING (key_hash)
WHERE k.name = 'team-a' AND t.first_ts >= strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-3 days')
GROUP BY size
```

Latency per model today:

```sql
SELECT model, count(*) AS calls, percentile(latency_ms, 50) AS p50_ms, percentile(latency_ms, 95) AS p95_ms
FROM calls WHERE ts >= strftime('%Y-%m-%dT00:00:00Z', 'now')
GROUP BY model
```

Requests that CPA refused itself, which never reached a model:

```sql
SELECT r.id, r.ts, r.status, r.url FROM requests r
WHERE r.status >= 400 AND NOT EXISTS (SELECT 1 FROM calls c WHERE c.request_id = r.request_id)
ORDER BY r.id DESC LIMIT 20
```
