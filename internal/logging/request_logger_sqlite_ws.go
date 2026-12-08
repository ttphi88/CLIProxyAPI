package logging

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	log "github.com/sirupsen/logrus"
)

// Phi's fork: one request-log row per Responses WebSocket turn. How it works:
// cmd/reqlog/README.md ("WebSocket turns").

// RequestLogActiveContextKey marks a request that an enabled request logger
// records. The Responses WebSocket handler keeps its timeline when it is set,
// so the SQLite logger can store each turn even with request-log off.
const RequestLogActiveContextKey = "CPA_REQUEST_LOG_ACTIVE"

// websocketTurnMethod is the method of a turn row; the connection keeps its GET row.
const websocketTurnMethod = "WS"

// The handler's timeline (formatWebsocketTimelineEvent in
// sdk/api/handlers/openai) is a list of events joined by "\n", each one
//
//	Timestamp: <RFC 3339 nano>
//	Event: websocket.<kind>
//	<payload, trimmed, may contain newlines>
var (
	wsTimelineTimestamp = []byte("Timestamp: ")
	wsTimelineEvent     = []byte("Event: websocket.")
	wsTimelineNextEvent = []byte("\n\nTimestamp: ")
)

type websocketTimelineEvent struct {
	time       time.Time
	kind       string // request, response, disconnect
	payload    []byte
	start, end int // the event's bytes in the timeline
}

// splitWebsocketTurns cuts a Responses WebSocket timeline into one record per
// turn. A turn starts at a websocket.request event and runs until the next one.
// It sets conn.Response to the events before the first request. The records
// keep slices of timeline, so the caller must not change it afterwards.
func splitWebsocketTurns(conn *reqlogdb.Record, timeline []byte) (turns []*reqlogdb.Record, ok bool) {
	timeline = bytes.TrimSpace(timeline)
	if conn == nil || len(timeline) == 0 {
		return nil, false
	}
	events, err := parseWebsocketTimeline(timeline)
	if err != nil {
		log.Warnf("request log: WebSocket timeline of request_id=%s doesn't parse (%v); stored whole on its %s row", conn.RequestID, err, conn.Method)
		return nil, false
	}
	first := -1
	for i, ev := range events {
		if ev.kind == "request" {
			first = i
			break
		}
	}
	if first < 0 {
		return nil, false
	}
	for i := first; i < len(events); {
		next := i + 1
		for next < len(events) && events[next].kind != "request" {
			next++
		}
		turns = append(turns, websocketTurnRecord(conn, timeline, events[i], events[i+1:next]))
		i = next
	}
	conn.Response = bytes.TrimSpace(timeline[:events[first].start])
	return turns, true
}

// websocketTurnRecord is one turn: the client's frame as the body, the events
// after it as the response, timed from the frame to the ending event that sets
// its status, or to its last response event when nothing ends it.
func websocketTurnRecord(conn *reqlogdb.Record, timeline []byte, request websocketTimelineEvent, after []websocketTimelineEvent) *reqlogdb.Record {
	r := &reqlogdb.Record{
		Time:      request.time,
		RequestID: conn.RequestID,
		Method:    websocketTurnMethod,
		URL:       conn.URL,
		Model:     ojson.GetBytes(request.payload, "model").String(),
		KeyHash:   conn.KeyHash,
		Headers:   conn.Headers,
		Body:      request.payload,
	}
	if len(after) > 0 {
		r.Response = timeline[after[0].start:after[len(after)-1].end]
	}
	for _, ev := range after {
		if ev.kind != "response" || r.Status != 0 {
			continue
		}
		r.Duration = ev.time.Sub(request.time)
		r.Status = websocketTurnStatus(ev.payload)
	}
	return r
}

// websocketTurnStatus is the HTTP status a turn's ending event stands for, or 0
// when the event doesn't end a turn. The first ending event decides.
func websocketTurnStatus(payload []byte) int {
	switch ojson.GetBytes(payload, "type").String() {
	case "response.completed", "response.done", "response.incomplete":
		return http.StatusOK
	case "response.failed":
		return http.StatusBadGateway
	case "error": // as responsesWebsocketErrorMessageFromPayload reads it
		if status := int(ojson.GetBytes(payload, "status").Int()); status > 0 {
			return status
		}
		if status := int(ojson.GetBytes(payload, "status_code").Int()); status > 0 {
			return status
		}
		return http.StatusInternalServerError
	}
	return 0
}

// parseWebsocketTimeline reads the events of a trimmed timeline. A payload ends
// where the next event's header starts; JSON payloads can't contain one.
func parseWebsocketTimeline(timeline []byte) ([]websocketTimelineEvent, error) {
	var events []websocketTimelineEvent
	for pos := 0; pos < len(timeline); {
		ev, payloadStart, err := parseWebsocketTimelineHeader(timeline, pos)
		if err != nil {
			return nil, fmt.Errorf("event %d at byte %d: %w", len(events)+1, pos, err)
		}
		end, next := len(timeline), len(timeline)
		for from := payloadStart; ; {
			i := bytes.Index(timeline[from:], wsTimelineNextEvent)
			if i < 0 {
				break
			}
			if _, _, errNext := parseWebsocketTimelineHeader(timeline, from+i+2); errNext == nil {
				end, next = from+i, from+i+2
				break
			}
			from += i + 2
		}
		ev.start, ev.end, ev.payload = pos, end, timeline[payloadStart:end]
		events = append(events, ev)
		pos = next
	}
	return events, nil
}

// parseWebsocketTimelineHeader reads the Timestamp and Event lines at pos and
// returns where the payload starts.
func parseWebsocketTimelineHeader(timeline []byte, pos int) (websocketTimelineEvent, int, error) {
	var ev websocketTimelineEvent
	rest := timeline[pos:]
	if !bytes.HasPrefix(rest, wsTimelineTimestamp) {
		return ev, 0, errors.New("no Timestamp line")
	}
	stamp, rest, found := bytes.Cut(rest[len(wsTimelineTimestamp):], []byte("\n"))
	if !found {
		return ev, 0, errors.New("no Event line")
	}
	t, err := time.Parse(time.RFC3339Nano, string(stamp))
	if err != nil {
		return ev, 0, fmt.Errorf("timestamp: %w", err)
	}
	kindLine, _, found := bytes.Cut(rest, []byte("\n"))
	if !found || !bytes.HasPrefix(kindLine, wsTimelineEvent) || len(kindLine) == len(wsTimelineEvent) {
		return ev, 0, errors.New("no Event: websocket.<kind> line followed by a payload")
	}
	ev.time, ev.kind = t, string(kindLine[len(wsTimelineEvent):])
	return ev, pos + len(wsTimelineTimestamp) + len(stamp) + 1 + len(kindLine) + 1, nil
}
