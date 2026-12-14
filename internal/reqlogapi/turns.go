package reqlogapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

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
	lo := max(start-1, 0) // the turn before the page, for new input
	window := calls[lo:end]
	metas, err := s.rowMetas(ctx, window)
	if err != nil {
		return TurnsPage{}, err
	}
	window = pairRows(window, metas)
	byID := make(map[RowID]rowMeta, len(metas))
	for _, m := range metas {
		byID[m.ID] = m
	}

	page := TurnsPage{Session: req.Session, Total: total, Turns: []Turn{}}
	if end < total {
		page.Next = end + 1
	}
	var prevParts []reqlogdb.StoredPart
	var prevRow RowID
	for i := lo; i < end; i++ {
		tc := window[i-lo]
		var parts []reqlogdb.StoredPart
		if tc.row != 0 {
			if parts, err = s.store.Parts(ctx, int64(tc.row)); err != nil {
				return TurnsPage{}, err
			}
		}
		if i < start {
			prevParts, prevRow = parts, tc.row
			continue
		}
		turn := Turn{
			N: i + 1, CallID: tc.id, Row: tc.row, Time: tc.call.Time.UTC(), Model: tc.call.Model,
			LatencyMS: tc.call.Latency.Milliseconds(), TTFTMS: tc.call.TTFT.Milliseconds(),
			InputTokens: tc.call.Tokens.Input, OutputTokens: tc.call.Tokens.Output,
			GapKind: GapUnknown, NewInput: []Item{}, Output: []Item{},
		}
		if tc.call.Failed {
			turn.Status = tc.call.FailStatus
		}
		if i > 0 {
			prev := calls[i-1].call
			turn.GapMS = max(tc.call.Time.Sub(prev.Time.Add(prev.Latency)).Milliseconds(), 0)
		}
		meta, paired := byID[tc.row]
		if paired {
			turn.Status = meta.Status
		}
		// A second call on the same row (a retry) adds no content of its own.
		if f, ok := formatFor(meta.Method, meta.URL); paired && ok && tc.row != prevRow {
			if turn.NewInput, turn.Output, err = s.turnContent(ctx, f, tc.row, prevParts, parts, req.ItemChars); err != nil {
				return TurnsPage{}, err
			}
			turn.GapKind = gapKind(turn.NewInput)
		}
		page.Turns = append(page.Turns, turn)
		prevParts, prevRow = parts, tc.row
	}
	return page, nil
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
