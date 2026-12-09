package reqlogapi

import (
	"bytes"
	_ "embed"
	"fmt"
	"strings"
	"text/template"
)

// embeddedDocs is the page served at /. Tests run every SQL block in it
// against the fixture database, and check that schemaDocs covers every column.
//
//go:embed docs.md
var embeddedDocs string

// TableDoc documents one table or view of the SQL schema.
type TableDoc struct {
	Name    string
	Meaning string
	Columns []ColumnDoc
}

// ColumnDoc documents one column: meaning and unit.
type ColumnDoc struct {
	Name    string
	Meaning string
}

const hiddenColumnMeaning = "Always NULL in SQL. Read it decoded with `GET /v1/requests/{id}/%s`."

// schemaDocs is the schema section of the docs, in the order shown: calls,
// threads, keys, requests.
var schemaDocs = []TableDoc{
	{Name: "calls", Meaning: "Table, written by CPA. One row per upstream model call. Older calls can be copied in once from the dashboard's usage events, with the same columns; `SELECT min(ts) FROM calls` shows where the data starts.", Columns: []ColumnDoc{
		{"id", "Row id; the turns endpoint calls it `call_id`."},
		{"ts", "When CPA started the call, UTC, always 24 characters: `2026-12-09T01:39:15.577Z`."},
		{"request_id", "The client request; equals `requests.request_id`. All calls of one Codex WebSocket connection share it."},
		{"session_id", "The thread: the client's session id as a UUID. NULL when the client sent none."},
		{"parent_session_id", "The thread that started this one, for a subagent's thread; else NULL."},
		{"key_hash", "sha256 hex of the client key. Join `keys` for its name."},
		{"model", "The model name the client sent. A name such as `team/claude-haiku-5-5` asks for the credentials with the prefix `team`; `substr(model, instr(model, '/') + 1)` drops the prefix."},
		{"provider", "The upstream provider type, such as `claude`, `codex` or `gemini`."},
		{"stream", "1 for a streamed call, else 0."},
		{"input_tokens", "All input tokens, the same way for every provider: uncached + cache read + cache write."},
		{"uncached_input_tokens", "Input tokens not read from or written to the cache."},
		{"cache_read_tokens", "Input tokens read from the prompt cache."},
		{"cache_write_tokens", "Input tokens written to the prompt cache."},
		{"output_tokens", "Output tokens, reasoning included."},
		{"reasoning_tokens", "Reasoning tokens, part of `output_tokens`."},
		{"total_tokens", "Total tokens as the upstream reported them."},
		{"latency_ms", "Milliseconds from the call's start to its end."},
		{"ttft_ms", "Milliseconds to the first token; NULL when unknown."},
		{"failed", "1 when the upstream call failed, else 0."},
		{"fail_status", "Upstream HTTP status of a failed call; NULL otherwise."},
	}},
	{Name: "threads", Meaning: "View over `calls`. One row per session; calls without a session are left out.", Columns: []ColumnDoc{
		{"session_id", "The thread."},
		{"parent_session_id", "The parent thread of a subagent's thread; else NULL."},
		{"key_hash", "sha256 hex of the client key."},
		{"first_ts", "`ts` of the first call."},
		{"last_ts", "`ts` of the last call."},
		{"calls", "Number of calls. 1 is usually a side call."},
		{"models", "The models used, comma-separated."},
		{"input_tokens", "Sum of `calls.input_tokens`."},
		{"output_tokens", "Sum of `calls.output_tokens`."},
		{"total_tokens", "Sum of `calls.total_tokens`."},
		{"model_ms", "Sum of `calls.latency_ms`: time spent waiting for the model."},
		{"failed_calls", "Number of failed calls."},
	}},
	{Name: "keys", Meaning: "View over the dashboard's key names. One row per named client key.", Columns: []ColumnDoc{
		{"key_hash", "sha256 hex of the client key; join with `USING (key_hash)`."},
		{"name", "The key's name, such as `team-a`."},
	}},
	{Name: "requests", Meaning: "Table, written by CPA. One row per client request, or per turn of a Responses WebSocket. A request CPA refused itself has no calls.", Columns: []ColumnDoc{
		{"id", "Row id, for `/v1/requests/{id}/{part}`; the turns endpoint calls it `row`."},
		{"ts", "When the request started, UTC RFC 3339 with trailing zeros of the fraction trimmed, such as `2026-12-09T01:39:15.5Z`. Compare with `strftime` as above; text order can be wrong within one second."},
		{"duration_ms", "Milliseconds until the response ended."},
		{"request_id", "Equals `calls.request_id`."},
		{"method", "`POST`, `GET`, or `WS` for one turn of a Responses WebSocket; the connection itself is a `GET` row."},
		{"url", "Path and query, secrets masked."},
		{"status", "HTTP status sent to the client; for a `WS` turn, 200 when it completed."},
		{"model", "The model in the request body."},
		{"key_hash", "sha256 hex of the client key."},
		{"headers", fmt.Sprintf(hiddenColumnMeaning, "headers")},
		{"body_head", fmt.Sprintf(hiddenColumnMeaning, "request")},
		{"body_parts", fmt.Sprintf(hiddenColumnMeaning, "request")},
		{"response", fmt.Sprintf(hiddenColumnMeaning, "response")},
		{"upstream", fmt.Sprintf(hiddenColumnMeaning, "upstream") + " Stored only for failed requests."},
	}},
}

// renderDocs fills a docs template with the base URL, the server's time zone
// and the schema section.
func renderDocs(tmpl, baseURL, timeZone string, tables []TableDoc) ([]byte, error) {
	t, err := template.New("docs").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return nil, fmt.Errorf("parse docs template: %w", err)
	}
	var schema strings.Builder
	for i, table := range tables {
		if i > 0 {
			schema.WriteString("\n")
		}
		fmt.Fprintf(&schema, "### `%s`\n\n%s\n\n| Column | Meaning |\n|---|---|\n", table.Name, table.Meaning)
		for _, c := range table.Columns {
			fmt.Fprintf(&schema, "| `%s` | %s |\n", c.Name, c.Meaning)
		}
	}
	var out bytes.Buffer
	err = t.Execute(&out, struct{ BaseURL, TimeZone, Schema string }{strings.TrimRight(baseURL, "/"), timeZone, strings.TrimSpace(schema.String())})
	if err != nil {
		return nil, fmt.Errorf("render docs: %w", err)
	}
	return out.Bytes(), nil
}
