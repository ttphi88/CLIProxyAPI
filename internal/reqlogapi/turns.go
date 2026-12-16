package reqlogapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

// Bounds of the turns request.
const (
	defaultTurnLimit = 20
	maxTurnLimit     = 100
	defaultItemChars = 2000
	maxItemChars     = 20000
)

// turns reads one page of a thread: its calls in time order from the calls
// table, each paired with its request row, then the rows' content read
// through the format registry.
func (s *Server) turns(ctx context.Context, req TurnsRequest) (TurnsPage, error) {
	calls, err := s.threadCalls(ctx, req.Session)
	if err != nil {
		return TurnsPage{}, err
	}
	total := len(calls)
	if total == 0 {
		return TurnsPage{}, &httpError{status: http.StatusNotFound, body: APIError{
			Error: fmt.Sprintf("no calls with session_id %q", req.Session),
			Hint:  "Find threads with POST /v1/query: SELECT session_id, calls FROM threads ORDER BY last_ts DESC LIMIT 20",
		}}
	}
	if req.From > total {
		return TurnsPage{}, &httpError{status: http.StatusBadRequest, body: APIError{
			Error: fmt.Sprintf("from=%d is past the last turn; the thread has %d", req.From, total),
			Hint:  "Turns are numbered from 1.",
		}}
	}
	start := req.From - 1
	end := min(start+req.Limit, total)
	window, err := s.loadCalls(ctx, calls[start:end])
	if err != nil {
		return TurnsPage{}, err
	}
	// New input is read against the last real turn before the call, so a turn
	// after a side request still shows what the person added. Before the page,
	// look back past up to maxLookBack side requests to it.
	var base []reqlogdb.StoredPart
	var prevRow RowID
	for i := start - 1; i >= max(start-1-maxLookBack, 0); i-- {
		before, errLoad := s.loadCalls(ctx, calls[i:i+1])
		if errLoad != nil {
			return TurnsPage{}, errLoad
		}
		if i == start-1 {
			prevRow = before[0].row
		}
		if !before[0].side {
			base = before[0].parts
			break
		}
	}

	page := TurnsPage{Session: req.Session, Total: total, Turns: []Turn{}}
	if end < total {
		page.Next = end + 1
	}
	for j, lc := range window {
		i := start + j
		tc := lc.threadCall
		turn := Turn{
			N: i + 1, CallID: tc.id, Row: tc.row, Time: tc.call.Time.UTC(), Model: tc.call.Model,
			LatencyMS: tc.call.Latency.Milliseconds(), TTFTMS: tc.call.TTFT.Milliseconds(),
			InputTokens: tc.call.Tokens.Input, OutputTokens: tc.call.Tokens.Output,
			GapKind: GapUnknown, NewInput: []Item{}, Output: []Item{}, Side: lc.side,
		}
		if tc.call.Failed {
			turn.Status = tc.call.FailStatus
		}
		if i > 0 {
			prev := calls[i-1].call
			turn.GapMS = max(tc.call.Time.Sub(prev.Time.Add(prev.Latency)).Milliseconds(), 0)
		}
		if lc.paired {
			turn.Status = lc.meta.Status
		}
		// A second call on the same row (a retry) adds no content of its own.
		if lc.hasFormat && tc.row != prevRow {
			if turn.NewInput, turn.Output, err = s.turnContent(ctx, lc.format, tc.row, base, lc.parts, req.ItemChars); err != nil {
				return TurnsPage{}, err
			}
			turn.GapKind = gapKind(turn.NewInput)
		}
		page.Turns = append(page.Turns, turn)
		if !lc.side {
			base = lc.parts
		}
		prevRow = tc.row
	}
	return page, nil
}

// loadedCall is a thread call with its request row's metadata, format and
// body parts, and whether it is a side request.
type loadedCall struct {
	threadCall
	meta      rowMeta
	paired    bool // a request row matched
	format    format
	hasFormat bool // paired, and the row's format is known
	parts     []reqlogdb.StoredPart
	side      bool
}

// loadCalls pairs calls with their request rows and reads each row's parts.
func (s *Server) loadCalls(ctx context.Context, calls []threadCall) ([]loadedCall, error) {
	metas, err := s.rowMetas(ctx, calls)
	if err != nil {
		return nil, err
	}
	calls = pairRows(calls, metas)
	byID := make(map[RowID]rowMeta, len(metas))
	for _, m := range metas {
		byID[m.ID] = m
	}
	out := make([]loadedCall, len(calls))
	for i, tc := range calls {
		lc := loadedCall{threadCall: tc}
		lc.meta, lc.paired = byID[tc.row]
		if lc.paired {
			if lc.parts, err = s.store.Parts(ctx, int64(tc.row)); err != nil {
				return nil, err
			}
			lc.format, lc.hasFormat = formatFor(lc.meta.Method, lc.meta.URL)
		}
		if lc.hasFormat && lc.format.name == anthropicMessages.name {
			if lc.side, err = s.claudeCodeSide(ctx, tc.row, lc.parts); err != nil {
				return nil, err
			}
		}
		out[i] = lc
	}
	return out, nil
}

// emptyTools is the stored hash of a "tools": [] part.
var emptyTools = func() (h reqlogdb.PartHash) {
	sum := sha256.Sum256([]byte("[]"))
	copy(h[:], sum[:])
	return h
}()

// suggestionMarker starts the user text of Claude Code's prompt suggestion
// requests.
const suggestionMarker = "[SUGGESTION MODE:"

// maxLookBack bounds how many side requests before a page are skipped to find
// the last real turn; past it the page's first turn has no base.
const maxLookBack = 10

// claudeCodeSide reports whether a Messages request row is a side request
// that Claude Code sends under the thread's session id: a title or WebFetch
// summary, which sends no tools or tools [], or a prompt suggestion, whose
// last message's last user text starts with suggestionMarker. Claude Code's
// real turns always send tools; other clients may not, so a candidate counts
// only when its headers show Claude Code. The tools part is judged by its
// hash; only the last message and, for a candidate, the headers are read.
func (s *Server) claudeCodeSide(ctx context.Context, row RowID, parts []reqlogdb.StoredPart) (bool, error) {
	if tools := partsOf(parts, "tools"); len(tools) > 0 && tools[0].Hash != emptyTools {
		messages := partsOf(parts, "messages")
		if len(messages) == 0 {
			return false, nil
		}
		data, err := s.store.PartData(ctx, messages[len(messages)-1].Hash)
		if err != nil {
			return false, err
		}
		var last string
		for _, it := range anthropicMessage(ojson.ParseBytes(data)) {
			if it.Kind == ItemUserText {
				last = it.Text
			}
		}
		if !strings.HasPrefix(strings.TrimSpace(last), suggestionMarker) {
			return false, nil
		}
	}
	headers, err := s.store.Content(ctx, int64(row), string(PartHeaders))
	if err != nil {
		return false, fmt.Errorf("request row %d: %w", row, err)
	}
	// CPA stores the headers as one JSON object with canonical names.
	h := ojson.ParseBytes(headers)
	return strings.HasPrefix(h.Get("User-Agent").String(), "claude-cli/") || h.Get("X-Claude-Code-Session-Id").Exists(), nil
}

// turnContent reads a turn's new input and output, each item cut to
// itemChars characters.
func (s *Server) turnContent(ctx context.Context, f format, row RowID, prev, cur []reqlogdb.StoredPart, itemChars int) (newInput, output []Item, err error) {
	newInput, output = []Item{}, []Item{}
	for _, p := range f.newInput(prev, cur) {
		data, errData := s.store.PartData(ctx, p.Hash)
		if errData != nil {
			return nil, nil, errData
		}
		items, errItems := f.input(p.Key, data)
		if errItems != nil {
			return nil, nil, errItems
		}
		newInput = append(newInput, items...)
	}
	response, err := s.store.Content(ctx, int64(row), string(PartResponse))
	if err != nil {
		return nil, nil, fmt.Errorf("request row %d: %w", row, err)
	}
	out, err := f.output(response)
	if err != nil {
		return nil, nil, err
	}
	output = append(output, out...)
	return cutItems(markContext(newInput), itemChars), cutItems(output, itemChars), nil
}

func cutItems(items []Item, n int) []Item {
	for i := range items {
		if utf8.RuneCountInString(items[i].Text) > n {
			items[i].Text = string([]rune(items[i].Text)[:n])
			items[i].Truncated = true
		}
	}
	return items
}

// threadCall is one calls row of a thread, with its matched request row.
type threadCall struct {
	call reqlogdb.Call
	id   int64
	row  RowID
}

// threadCallsSQL reads a thread's calls through calls_session.
const threadCallsSQL = `SELECT id, ts, request_id, model, latency_ms, ttft_ms, input_tokens, output_tokens,
	failed, fail_status FROM calls INDEXED BY calls_session WHERE session_id = ? ORDER BY ts, id`

// rowMetasSQL reads n request rows by request_id through requests_request_id.
func rowMetasSQL(n int) string {
	return `SELECT id, request_id, method, url, status, ts FROM requests INDEXED BY requests_request_id
		WHERE request_id IN (?` + strings.Repeat(",?", n-1) + `)`
}

func (s *Server) threadCalls(ctx context.Context, session SessionID) ([]threadCall, error) {
	rows, err := s.store.DB().QueryContext(ctx, threadCallsSQL, string(session))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var calls []threadCall
	for rows.Next() {
		var (
			tc                       threadCall
			ts                       string
			requestID, model         sql.NullString
			latency, ttft, failStat  sql.NullInt64
			input, output, failedInt sql.NullInt64
		)
		if err = rows.Scan(&tc.id, &ts, &requestID, &model, &latency, &ttft, &input, &output, &failedInt, &failStat); err != nil {
			return nil, err
		}
		if tc.call.Time, err = time.Parse(time.RFC3339Nano, ts); err != nil {
			return nil, fmt.Errorf("call %d: ts %q: %w", tc.id, ts, err)
		}
		tc.call.RequestID, tc.call.Model, tc.call.SessionID = requestID.String, model.String, string(session)
		tc.call.Latency = time.Duration(latency.Int64) * time.Millisecond
		tc.call.TTFT = time.Duration(ttft.Int64) * time.Millisecond
		tc.call.Tokens.Input, tc.call.Tokens.Output = input.Int64, output.Int64
		tc.call.Failed, tc.call.FailStatus = failedInt.Int64 != 0, int(failStat.Int64)
		calls = append(calls, tc)
	}
	return calls, rows.Err()
}

// rowMetas loads the request rows that share a request_id with the calls.
func (s *Server) rowMetas(ctx context.Context, calls []threadCall) ([]rowMeta, error) {
	seen := map[string]bool{}
	var args []any
	for _, c := range calls {
		if id := c.call.RequestID; id != "" && !seen[id] {
			seen[id] = true
			args = append(args, id)
		}
	}
	if len(args) == 0 {
		return nil, nil
	}
	rows, err := s.store.DB().QueryContext(ctx, rowMetasSQL(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var metas []rowMeta
	for rows.Next() {
		var m rowMeta
		var requestID, method, url sql.NullString
		var status sql.NullInt64
		if err = rows.Scan(&m.ID, &requestID, &method, &url, &status, &m.TS); err != nil {
			return nil, err
		}
		m.RequestID, m.Method, m.URL, m.Status = requestID.String, method.String, url.String, int(status.Int64)
		metas = append(metas, m)
	}
	return metas, rows.Err()
}

// pairRows matches each call to its request row: the row with the same
// request_id and the latest ts at or before the call's. For an HTTP request
// that is its one row; for a WebSocket connection it is the call's WS turn,
// not the connection's GET row. Times are compared as parsed time.Time,
// because requests.ts trims trailing zeros and its text order can be wrong
// within one second. They are compared in milliseconds, the precision of
// calls.ts (and of backfilled calls): requests.ts keeps more digits, so a row
// in the same millisecond as its call can look later than the stored call.
func pairRows(calls []threadCall, rows []rowMeta) []threadCall {
	for i := range calls {
		var best RowID
		var bestTime time.Time
		callMS := calls[i].call.Time.Truncate(time.Millisecond)
		for _, r := range rows {
			if r.RequestID == "" || r.RequestID != calls[i].call.RequestID {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, r.TS)
			if err != nil || t.Truncate(time.Millisecond).After(callMS) {
				continue
			}
			if best == 0 || t.After(bestTime) || (t.Equal(bestTime) && r.ID > best) {
				best, bestTime = r.ID, t
			}
		}
		calls[i].row = best
	}
	return calls
}

// rowMeta is the metadata of a requests row that pairing and formats need.
type rowMeta struct {
	ID        RowID
	RequestID string
	Method    string
	URL       string
	Status    int
	TS        string
}
