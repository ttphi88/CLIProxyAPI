// Package reqlogapi serves a read-only HTTP API over the CPA request log for
// agents: SQL over documented tables and views, a thread's turns with their
// content, and stored request parts. The page at / documents all of it.
package reqlogapi

import "time"

// SessionID is a thread: the session id CPA stores on each call.
type SessionID string

// RowID is a row of the requests table.
type RowID int64

// Part is a stored part of a request row.
type Part string

const (
	PartRequest  Part = "request"
	PartResponse Part = "response"
	PartUpstream Part = "upstream"
	PartHeaders  Part = "headers"
)

// QueryFormat is the response format of /v1/query.
type QueryFormat string

const (
	FormatJSON QueryFormat = "json" // capped at maxJSONRows
	FormatCSV  QueryFormat = "csv"  // capped at maxCSVRows, meant for a file
)

// GapKind says what the time before a turn was spent on, judged from the
// turn's new input.
type GapKind string

const (
	GapTool    GapKind = "tool"    // new input starts with tool results
	GapUser    GapKind = "user"    // new input starts with a user message
	GapUnknown GapKind = "unknown" // no stored content, or a format not read
)

// ItemKind is the kind of one content item of a turn.
type ItemKind string

const (
	ItemUserText      ItemKind = "user_text"
	ItemAssistantText ItemKind = "assistant_text"
	ItemToolCall      ItemKind = "tool_call"
	ItemToolResult    ItemKind = "tool_result"
	ItemReasoning     ItemKind = "reasoning"
	ItemOther         ItemKind = "other"
	ItemContext       ItemKind = "context" // text the client adds to the person's message, and system or developer messages
)

// Item is one content item, cut to the request's item_chars.
type Item struct {
	Kind      ItemKind `json:"kind"`
	Name      string   `json:"name,omitempty"` // tool name for calls and results
	Text      string   `json:"text"`
	Truncated bool     `json:"truncated,omitempty"`
}

// TurnsRequest is the parsed query string of /v1/threads/{session_id}/turns.
type TurnsRequest struct {
	Session   SessionID
	From      int // first turn number, 1-based
	Limit     int // turns per page, default 20, max 100
	ItemChars int // characters per item, default 2000, max 20000
}

// Turn is one call of a thread joined to its request row.
type Turn struct {
	N            int       `json:"n"`             // 1-based turn number in the thread
	CallID       int64     `json:"call_id"`       // calls.id
	Row          RowID     `json:"row,omitempty"` // requests.id; 0 when no row matched
	Time         time.Time `json:"time"`
	Model        string    `json:"model"`
	Status       int       `json:"status"`
	LatencyMS    int64     `json:"latency_ms"`
	TTFTMS       int64     `json:"ttft_ms"`
	GapMS        int64     `json:"gap_before_ms"`
	GapKind      GapKind   `json:"gap_kind"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	NewInput     []Item    `json:"new_input"` // only the input items the last real turn before it didn't send
	Output       []Item    `json:"output"`
	Side         bool      `json:"side,omitempty"` // a side request: Claude Code's title, prompt suggestion or WebFetch summary
}

// TurnsPage is the response of /v1/threads/{session_id}/turns.
type TurnsPage struct {
	Session SessionID `json:"session_id"`
	Turns   []Turn    `json:"turns"`
	Total   int       `json:"total_turns"`
	Next    int       `json:"next_from,omitempty"` // From for the next page; 0 on the last page
}

// QueryResult is the JSON response of /v1/query.
type QueryResult struct {
	Columns   []string    `json:"columns"`
	Rows      [][]*string `json:"rows"` // every value as text, null as null
	Truncated bool        `json:"truncated"`
}

// KeyHash is a client key's sha256 in lowercase hex, as calls.key_hash holds it.
type KeyHash string

// ThreadsRequest is the parsed query string of GET /v1/threads.
type ThreadsRequest struct {
	From, To time.Time // required: the thread's first call is in [From, To)
	Keys     []KeyHash // empty means every key
	Limit    int       // default 25, max 100
	Offset   int
}

// ThreadRow is one thread of GET /v1/threads. Threads of one call, such as
// title and quota side calls, and title threads (titlePrompts) are left out.
type ThreadRow struct {
	Session     SessionID `json:"session_id"`
	Key         KeyHash   `json:"key_hash"`
	KeyName     *string   `json:"key_name"` // the dashboard's name; null when none
	FirstTS     time.Time `json:"first_ts"`
	LastTS      time.Time `json:"last_ts"`
	Calls       int       `json:"calls"`
	Models      []string  `json:"models"`
	TotalTokens int64     `json:"total_tokens"`
	FirstPrompt *string   `json:"first_prompt"` // cut to previewChars
	LastReply   *string   `json:"last_reply"`   // cut to previewChars
	Workdir     *string   `json:"workdir"`      // from the client's environment context
}

// ThreadsPage is the response of GET /v1/threads.
type ThreadsPage struct {
	Threads []ThreadRow `json:"threads"`
	Total   int         `json:"total"`
}

// KeyRow is one key of GET /v1/keys.
type KeyRow struct {
	Key    KeyHash    `json:"key_hash"`
	Name   *string    `json:"name"`    // the dashboard's name; null when none
	LastTS *time.Time `json:"last_ts"` // null when the key has no call since the request's since
}

// MessagesRequest is the parsed query string of
// GET /v1/threads/{session_id}/messages.
type MessagesRequest struct {
	Session SessionID
	From    int // first turn to read, 1-based
	Limit   int // turns to read, default 100, max 200
}

// Role is who wrote a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is a person's prompt or the assistant's text reply, whole.
type Message struct {
	Turn  int       `json:"turn"`
	Role  Role      `json:"role"`
	Time  time.Time `json:"time"`
	Model string    `json:"model,omitempty"`
	Text  string    `json:"text"`
}

// MessagesPage is the response of GET /v1/threads/{session_id}/messages. A
// page of tool turns can hold no message; then read on from next_from.
type MessagesPage struct {
	Session    SessionID `json:"session_id"`
	Key        KeyHash   `json:"key_hash"` // the key of the thread's first call
	Messages   []Message `json:"messages"`
	TotalTurns int       `json:"total_turns"`
	Next       int       `json:"next_from,omitempty"` // 0 on the last page
}

// APIError is every error response body.
type APIError struct {
	Error string `json:"error"` // what failed, with SQLite's message for bad SQL
	Hint  string `json:"hint"`  // how to fix it, such as the ts comparison rule
}
