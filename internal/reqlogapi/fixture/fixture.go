// Package fixture writes a deterministic, synthetic request log and a
// CPAMP-shaped usage database for reqlog-api's tests, smoke and doc evals,
// with the answers the checks expect. Its content is made up: keys, sessions,
// prompts and replies are generated here.
//
// The folder it writes:
//
//	reqlog/requests.sqlite   requests, blobs and calls, as CPA writes them
//	cpamp/usage.sqlite       usage_events and api_key_aliases, as CPAMP writes them
//	cpamp/data.key           a placeholder, so a /dev/null mount can cover it
//	expected/chart.csv       the docs' chart example for key team-a, as CSV
//	expected/expected.json   the other answers (Expected)
//	expected/request.body    the stored body of request row Expected.RequestRow
//
// Both databases use the rollback journal (journal_mode=DELETE), so a reader
// opens them read-only in a read-only folder; a WAL database needs its -wal
// and -shm files there, which SQLite deletes when the last writer closes.
package fixture

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

// Files of the fixture folder, relative to it.
const (
	RequestLogFile = "reqlog/requests.sqlite"
	UsageFile      = "cpamp/usage.sqlite"
	DataKeyFile    = "cpamp/data.key"
	ChartFile      = "expected/chart.csv"
	ExpectedFile   = "expected/expected.json"
	RequestBody    = "expected/request.body"
)

// Key names in api_key_aliases; the fixture's fourth key has no name.
const (
	TeamA = "team-a"
	TeamB = "team-b"
	TeamC = "team-c"
)

// Item mirrors the turns endpoint's item JSON, written by hand here so the
// smoke compares against an independent source.
type Item struct {
	Kind      string `json:"kind"`
	Name      string `json:"name,omitempty"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// TurnsExpect is the answer of GET /v1/threads/{WSSession}/turns with From,
// Limit and ItemChars: one entry per returned turn in each list.
type TurnsExpect struct {
	From      int      `json:"from"`
	Limit     int      `json:"limit"`
	ItemChars int      `json:"item_chars"`
	Total     int      `json:"total_turns"`
	Next      int      `json:"next_from"`
	N         []int    `json:"n"`
	Row       []int64  `json:"row"`
	GapKind   []string `json:"gap_kind"`
	NewInput  [][]Item `json:"new_input"`
}

// Expected holds the answers the checks compare with.
type Expected struct {
	Anchor         string      `json:"anchor"`
	TimeZone       string      `json:"time_zone"`
	WSSession      string      `json:"ws_session"`
	WSRequestID    string      `json:"ws_request_id"`
	Turns          TurnsExpect `json:"turns"`
	RequestRow     int64       `json:"request_row"`
	Requests       int         `json:"requests"`
	Calls          int         `json:"calls"`
	BackfillEvents int         `json:"backfill_events"` // usage_events older than the first calls row
	LongSession    string      `json:"long_session"`
	LongCalls      int         `json:"long_calls"`
	ClaudeCode     CCExpect    `json:"claude_code"`
	Titles         []string    `json:"titles"`         // title threads of T3 Code and another client, left out of the thread list
	PlainMessages  CCExpect    `json:"plain_messages"` // a tool-less Messages thread from another client: no side requests
}

// CCExpect is a Messages thread's answers: the fixture's Claude Code thread,
// whose side requests (a title, prompt suggestions, a WebFetch summary) share
// the main session id, or another client's thread with none.
type CCExpect struct {
	Session     string    `json:"session"`
	Calls       int       `json:"calls"`
	Side        []int     `json:"side"`     // turn numbers of the side requests
	Messages    []Message `json:"messages"` // GET .../messages, in order
	FirstPrompt string    `json:"first_prompt"`
	LastReply   string    `json:"last_reply"`
	Pages       []Page    `json:"pages"` // one-turn pages that start right after a side request
}

// Message is one message of GET /v1/threads/{session_id}/messages.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// Page is the new input of the one turn at From, read with limit=1.
type Page struct {
	From     int    `json:"from"`
	NewInput []Item `json:"new_input"`
}

// Options say where to write and around which time.
type Options struct {
	Dir      string
	Anchor   time.Time      // the traffic lies in the 14 days before it
	Location *time.Location // the time zone of the chart's local days
}

type event struct {
	call        *reqlogdb.Call
	rawInput    int64 // input_tokens as the provider reported it
	backfillTag string
}

type gen struct {
	rnd      *rand.Rand
	anchor   time.Time
	loc      *time.Location
	records  []*reqlogdb.Record
	calls    []*reqlogdb.Call
	events   []event
	expected Expected
}

// Write writes the fixture folder and returns its answers. It replaces the
// files of an earlier run in the same folder.
func Write(opts Options) (*Expected, error) {
	if opts.Location == nil {
		opts.Location = time.Local
	}
	g := &gen{rnd: rand.New(rand.NewPCG(20261209, 1019)), anchor: opts.Anchor.UTC().Truncate(time.Second), loc: opts.Location}
	g.expected.Anchor = g.anchor.Format(time.RFC3339)
	g.expected.TimeZone = opts.Location.String()
	g.traffic()
	if err := g.checkTimes(); err != nil {
		return nil, err
	}
	for _, f := range []string{RequestLogFile, UsageFile, DataKeyFile, ChartFile, ExpectedFile, RequestBody} {
		path := filepath.Join(opts.Dir, f)
		for _, p := range []string{path, path + "-journal", path + "-wal", path + "-shm"} {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	if err := g.writeRequestLog(filepath.Join(opts.Dir, RequestLogFile)); err != nil {
		return nil, err
	}
	if err := g.writeUsage(filepath.Join(opts.Dir, UsageFile)); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(opts.Dir, DataKeyFile), []byte("fixture placeholder, not a key\n"), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(opts.Dir, ChartFile), g.chartCSV(), 0o644); err != nil {
		return nil, err
	}
	body := g.records[g.expected.RequestRow-1].Body
	if err := os.WriteFile(filepath.Join(opts.Dir, RequestBody), body, 0o644); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(g.expected, "", "  ")
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(opts.Dir, ExpectedFile), append(data, '\n'), 0o644); err != nil {
		return nil, err
	}
	return &g.expected, nil
}

// clientKey is the synthetic client key of a key name; "" is the unnamed key.
func clientKey(name string) string {
	if name == "" {
		return "fixture-key-unnamed"
	}
	return "fixture-key-" + name
}

func (g *gen) traffic() {
	a := g.anchor
	// Older than 7 days: outside the chart, inside 14 days.
	g.sideCall(TeamA, a.Add(-12*24*time.Hour+3*time.Hour), false)
	g.responsesThread(TeamB, a.Add(-11*24*time.Hour), 4, 0)
	g.sideCall(TeamA, a.Add(-10*24*time.Hour+5*time.Hour), false)
	g.sideCall(TeamA, a.Add(-9*24*time.Hour+1*time.Hour), false)

	// The last 7 days.
	g.responsesThread(TeamB, a.Add(-6*24*time.Hour+4*time.Hour), 5, 0)
	g.sideCall(TeamA, a.Add(-5*24*time.Hour+2*time.Hour), false)
	g.sideCall(TeamA, a.Add(-4*24*time.Hour+7*time.Hour), false)
	// Two side calls 25 minutes before and after a local midnight: the same
	// UTC day in a zone east of UTC, two local days.
	y, m, d := a.Add(-72 * time.Hour).In(g.loc).Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, g.loc)
	g.sideCall(TeamA, midnight.Add(-25*time.Minute), false)
	g.sideCall(TeamA, midnight.Add(25*time.Minute), false)
	g.responsesThread(TeamB, a.Add(-3*24*time.Hour+2*time.Hour), 6, 3)
	g.sideCall(TeamB, a.Add(-2*24*time.Hour), false)

	long := g.newSession()
	g.expected.LongSession = long
	g.expected.LongCalls = 120
	longStart := a.Add(-60 * time.Hour)
	g.messagesThread(TeamA, "claude-opus-5-5", long, "", longStart, 120)
	g.messagesThread(TeamA, "claude-opus-5-5", g.newSession(), long, longStart.Add(20*time.Minute), 4)

	g.sideCall(TeamB, a.Add(-30*time.Hour), false)
	g.wsThread(TeamC, a.Add(-26*time.Hour).Truncate(time.Second))
	g.sideCall(TeamA, a.Add(-24*time.Hour+3*time.Hour), false)
	g.sideCall(TeamA, a.Add(-20*time.Hour), true)
	g.responsesThread(TeamB, a.Add(-10*time.Hour), 3, 0)
	g.chatThread("", a.Add(-8*time.Hour), 3)
	g.refusal(TeamB, a.Add(-7*time.Hour))
	g.sideCall(TeamA, a.Add(-6*time.Hour), false)

	g.backfillEvents(a.Add(-20*24*time.Hour), 25)
	g.claudeCodeThread(TeamA, a.Add(-5*time.Hour))
	g.plainMessagesThread(TeamB, a.Add(-4*time.Hour))
	g.t3TitleThreads(TeamA, a.Add(-3*time.Hour))
	g.otherTitleThread(TeamB, a.Add(-150*time.Minute))
	g.expected.Requests = len(g.records)
	g.expected.Calls = len(g.calls)
}

// checkTimes keeps the traffic in the 14 days before the anchor and every
// call at least an hour from the 7-day boundary, so the chart's answer holds
// for an hour after the fixture is written.
func (g *gen) checkTimes() error {
	boundary := g.anchor.Add(-7 * 24 * time.Hour)
	for _, c := range g.calls {
		if c.Time.After(g.anchor) || c.Time.Before(g.anchor.Add(-14*24*time.Hour)) {
			return fmt.Errorf("fixture: call at %s is outside the 14 days before %s", c.Time, g.anchor)
		}
		if d := c.Time.Sub(boundary); d > -time.Hour && d < time.Hour {
			return fmt.Errorf("fixture: call at %s is within an hour of the 7-day boundary", c.Time)
		}
	}
	return nil
}

func (g *gen) newSession() string {
	return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x", g.rnd.Uint32(), g.rnd.Uint32()&0xffff, g.rnd.Uint32()&0xfff,
		g.rnd.Uint32()&0xfff, g.rnd.Uint64()&0xffffffffffff)
}

func (g *gen) newRequestID() string { return fmt.Sprintf("%08x", g.rnd.Uint32()) }

func (g *gen) between(lo, hi time.Duration) time.Duration {
	return lo + time.Duration(g.rnd.Int64N(int64(hi-lo)))
}

func (g *gen) tokens(n int64) int64 { return n + g.rnd.Int64N(n+1) }

func q(s string) string { return string(ojson.AppendJSONString(nil, s)) }

func headers(key, sessionHeader, session string) []byte {
	h := `{"Authorization":"Bearer fixt*****` + key[len(key)-4:] + `","Content-Type":"application/json"`
	if sessionHeader != "" {
		h += `,` + q(sessionHeader) + `:` + q(session)
	}
	return []byte(h + `}`)
}

// request adds a request row and returns it; its id is its position.
func (g *gen) request(r *reqlogdb.Record) int64 {
	g.records = append(g.records, r)
	return int64(len(g.records))
}

// call adds a calls row and its CPAMP event.
func (g *gen) call(c *reqlogdb.Call, rawInput int64) {
	g.calls = append(g.calls, c)
	g.events = append(g.events, event{call: c, rawInput: rawInput})
}

func claudeTokens(g *gen, turn int) (reqlogdb.CallTokens, int64) {
	t := reqlogdb.CallTokens{UncachedInput: g.tokens(3), CacheRead: 1500 + 120*int64(turn), CacheWrite: g.tokens(150), Output: g.tokens(60)}
	t.Input = t.UncachedInput + t.CacheRead + t.CacheWrite
	t.Total = t.Input + t.Output
	return t, t.UncachedInput // Claude reports input without the cache
}

func codexTokens(g *gen, turn int) (reqlogdb.CallTokens, int64) {
	t := reqlogdb.CallTokens{Input: 800 + 200*int64(turn) + g.tokens(100), Reasoning: g.tokens(40)}
	t.CacheRead = t.Input / 2
	t.UncachedInput = t.Input - t.CacheRead
	t.Output = t.Reasoning + g.tokens(80)
	t.Total = t.Input + t.Output
	return t, t.Input // OpenAI reports input with the cache
}

const (
	claudeSystem = `[{"type":"text","text":"You are the fixture assistant of a synthetic test project."}]`
	claudeTools  = `[{"name":"Bash","description":"Run a shell command","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}]`
)

// messagesThread adds a Claude Code style thread of n calls on /v1/messages:
// most calls end in a tool call answered by a tool result, every fourth in a
// text reply answered by a user message. Every fifth request row lies in its
// call's millisecond, after the call's stored ts: calls.ts keeps milliseconds
// and requests.ts keeps more, so the stored call can look older than its row.
func (g *gen) messagesThread(key, model, session, parent string, start time.Time, n int) {
	history := []string{`{"role":"user","content":"Start the fixture task for this thread: read the notes and plan the steps."}`}
	t := start
	for i := 1; i <= n; i++ {
		body := `{"model":` + q(model) + `,"max_tokens":8192,"stream":true,"system":` + claudeSystem + `,"tools":` + claudeTools +
			`,"messages":[` + strings.Join(history, ",") + `]}`
		latency := g.between(3*time.Second, 25*time.Second)
		callTime := t.Add(4 * time.Millisecond)
		toolTurn := i%4 != 0 && i < n
		var block, reply string
		if toolTurn {
			id := fmt.Sprintf("toolu_fixture_%s_%d", session[:8], i)
			block = `{"type":"tool_use","id":` + q(id) + `,"name":"Bash","input":{"command":"cat notes/step-` + fmt.Sprint(i) + `.txt"}}`
			reply = `{"role":"user","content":[{"type":"tool_result","tool_use_id":` + q(id) + `,"content":"step ` + fmt.Sprint(i) + ` notes: nothing unusual in this synthetic file"}]}`
		} else {
			block = `{"type":"text","text":"Step ` + fmt.Sprint(i) + ` is done. The synthetic notes agree with the plan."}`
			reply = `{"role":"user","content":"Good. Continue with the next part of the fixture task, number ` + fmt.Sprint(i+1) + `."}`
		}
		tokens, raw := claudeTokens(g, i)
		requestID := g.newRequestID()
		rowTime := t
		if i%5 == 0 {
			rowTime = callTime.Truncate(time.Millisecond).Add(300 * time.Microsecond)
		}
		g.request(&reqlogdb.Record{Time: rowTime, Duration: latency + 10*time.Millisecond, RequestID: requestID, Method: "POST", URL: "/v1/messages",
			Status: 200, Model: model, KeyHash: reqlogdb.KeyHash(clientKey(key)), Headers: headers(clientKey(key), "X-Claude-Code-Session-Id", session),
			Body: []byte(body), Response: anthropicSSE(model, tokens, block)})
		g.call(&reqlogdb.Call{Time: callTime, RequestID: requestID, SessionID: session, ParentSessionID: parent, KeyHash: reqlogdb.KeyHash(clientKey(key)),
			Model: model, Provider: "claude", Stream: true, Tokens: tokens, Latency: latency, TTFT: latency / 4}, raw)
		if session == g.expected.LongSession && i == 10 {
			g.expected.RequestRow = int64(len(g.records))
		}
		history = append(history, `{"role":"assistant","content":[`+block+`]}`, reply)
		gap := g.between(20*time.Second, 200*time.Second)
		if toolTurn {
			gap = g.between(300*time.Millisecond, 4*time.Second)
		}
		t = callTime.Add(latency).Add(gap)
	}
}

func anthropicSSE(model string, t reqlogdb.CallTokens, blocks ...string) []byte {
	var b strings.Builder
	ev := func(typ, data string) { fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", typ, data) }
	ev("message_start", `{"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","model":`+q(model)+
		`,"content":[],"usage":{"input_tokens":`+fmt.Sprint(t.UncachedInput)+`,"cache_read_input_tokens":`+fmt.Sprint(t.CacheRead)+
		`,"cache_creation_input_tokens":`+fmt.Sprint(t.CacheWrite)+`,"output_tokens":1}}}`)
	for i, block := range blocks {
		idx := fmt.Sprint(i)
		parsed := ojson.Parse(block)
		if parsed.Get("type").String() == "tool_use" {
			ev("content_block_start", `{"type":"content_block_start","index":`+idx+`,"content_block":{"type":"tool_use","id":`+q(parsed.Get("id").String())+
				`,"name":`+q(parsed.Get("name").String())+`,"input":{}}}`)
			ev("content_block_delta", `{"type":"content_block_delta","index":`+idx+`,"delta":{"type":"input_json_delta","partial_json":`+q(parsed.Get("input").Raw)+`}}`)
		} else {
			ev("content_block_start", `{"type":"content_block_start","index":`+idx+`,"content_block":{"type":"text","text":""}}`)
			ev("content_block_delta", `{"type":"content_block_delta","index":`+idx+`,"delta":{"type":"text_delta","text":`+q(parsed.Get("text").String())+`}}`)
		}
		ev("content_block_stop", `{"type":"content_block_stop","index":`+idx+`}`)
	}
	ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":`+fmt.Sprint(t.Output)+`}}`)
	ev("message_stop", `{"type":"message_stop"}`)
	return []byte(b.String())
}

// claudeCodeThread adds a Claude Code thread with the side requests Claude
// Code sends under the main session id, in their real shapes: a title call
// with no tools key, the first turn (reminders, the prompt and a system-role
// environment message), a prompt suggestion, the second turn (a reply and a
// WebFetch call), the WebFetch summary with tools [], the last turn, and a
// last prompt suggestion.
func (g *gen) claudeCodeThread(key string, start time.Time) {
	const (
		model    = "claude-opus-5-5"
		small    = "claude-haiku-5-5"
		thinking = `{"type":"enabled","budget_tokens":4096}`
		tools    = `[{"name":"Bash","description":"Run a shell command","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},` +
			`{"name":"WebFetch","description":"Fetch a web page","input_schema":{"type":"object","properties":{"url":{"type":"string"},"prompt":{"type":"string"}}}}]`
		titleFormat = `{"effort":"medium","format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}},` +
			`"required":["title"],"additionalProperties":false}}}`
		prompt1    = "Add a dark mode toggle to the synthetic settings page."
		reply1     = "I added the toggle to the synthetic settings page and saved the choice."
		prompt2    = "Check the fixture style guide before you pick the dark colors."
		reply2     = "I'll read the synthetic style guide first."
		reply3     = "The style guide asks for slate tones, so the dark theme now uses them."
		fetchInput = `{"url":"https://example.com/fixture-style","prompt":"Which colors does the guide use for dark themes?"}`
		summary    = "The synthetic guide uses slate tones for dark themes."
		suggestion = "[SUGGESTION MODE: Suggest what the user might naturally type next into Claude Code.]\n\n" +
			"FIRST: Look at the user's recent messages and original request. Then suggest one short next prompt."
		opened = "<ide_opened_file>The user opened the file settings.tsx in the IDE. This may or may not be related to the current task.</ide_opened_file>"
	)
	session := g.newSession()
	keyHash := reqlogdb.KeyHash(clientKey(key))
	hdr := withUserAgent(headers(clientKey(key), "X-Claude-Code-Session-Id", session), "claude-cli/2.1.0 (external, cli)")
	text := func(s string) string { return `{"type":"text","text":` + q(s) + `}` }
	msg := func(role string, blocks ...string) string {
		return `{"role":"` + role + `","content":[` + strings.Join(blocks, ",") + `]}`
	}
	t := start
	add := func(model, body string, latency time.Duration, blocks ...string) {
		tokens, raw := claudeTokens(g, 1)
		requestID := g.newRequestID()
		g.request(&reqlogdb.Record{Time: t, Duration: latency + 8*time.Millisecond, RequestID: requestID, Method: "POST", URL: "/v1/messages",
			Status: 200, Model: model, KeyHash: keyHash, Headers: hdr, Body: []byte(body), Response: anthropicSSE(model, tokens, blocks...)})
		g.call(&reqlogdb.Call{Time: t.Add(3 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
			Provider: "claude", Stream: true, Tokens: tokens, Latency: latency, TTFT: latency / 4}, raw)
		t = t.Add(3*time.Millisecond + latency + 100*time.Millisecond)
	}
	turn := func(messages []string) string {
		return `{"model":` + q(model) + `,"messages":[` + strings.Join(messages, ",") + `],"system":` + claudeSystem + `,"tools":` + tools +
			`,"thinking":` + thinking + `,"max_tokens":32000,"stream":true}`
	}
	side := func(n int) { g.expected.ClaudeCode.Side = append(g.expected.ClaudeCode.Side, n) }

	titlePrompt := "<tools-used-before-summary>unreadable-tools-used-before-summary</tools-used-before-summary>\n<session>\n" + opened + " " + prompt1 +
		"\n</session>\n\nWrite the title in the predominant language of the session."
	side(1)
	add(small, `{"model":`+q(small)+`,"messages":[`+msg("user", text(titlePrompt))+`],"system":`+claudeSystem+
		`,"max_tokens":32000,"output_config":`+titleFormat+`,"stream":true}`, 900*time.Millisecond, text(`{"title":"Dark mode toggle"}`))

	history := []string{
		msg("user", text("<system-reminder>\nThe fixture's first synthetic reminder.\n</system-reminder>"),
			text("<system-reminder>\nThe fixture's second synthetic reminder.\n</system-reminder>"), text(opened), text(prompt1)),
		msg("system", text("# Environment\nYou have been invoked in the following environment: \n - Primary working directory: /Users/fixture/synthetic-app")),
	}
	add(model, turn(history), 6*time.Second, text(reply1))
	history = append(history, msg("assistant", text(reply1)))

	side(3)
	add(model, turn(append(slices.Clone(history), msg("user", text(suggestion)))), 1500*time.Millisecond, text("Now add a test for the toggle."))
	t = t.Add(40 * time.Second)

	fetch := `{"type":"tool_use","id":"toolu_fixture_cc_fetch","name":"WebFetch","input":` + fetchInput + `}`
	history = append(history, msg("user", text(prompt2)))
	add(model, turn(history), 4*time.Second, text(reply2), fetch)

	side(5)
	add(small, `{"model":`+q(small)+`,"messages":[`+msg("user", text("Web page content:\n---\nThe synthetic style guide: dark themes use slate tones.\n---\n\n"+
		"Which colors does the guide use for dark themes?"))+`],"system":`+claudeSystem+`,"tools":[],"max_tokens":8192,"stream":true}`,
		1200*time.Millisecond, text(summary))

	history = append(history, msg("assistant", text(reply2), fetch),
		msg("user", `{"type":"tool_result","tool_use_id":"toolu_fixture_cc_fetch","content":`+q(summary)+`}`))
	add(model, turn(history), 5*time.Second, text(reply3))
	history = append(history, msg("assistant", text(reply3)))

	side(7)
	add(model, turn(append(history, msg("user", text(suggestion)))), 1500*time.Millisecond, text("Commit the dark mode change."))

	cc := &g.expected.ClaudeCode
	cc.Session, cc.Calls = session, 7
	cc.Messages = []Message{{"user", prompt1}, {"assistant", reply1}, {"user", prompt2}, {"assistant", reply2}, {"assistant", reply3}}
	cc.FirstPrompt, cc.LastReply = prompt1, reply3
	cc.Pages = []Page{
		{From: 4, NewInput: []Item{{Kind: "assistant_text", Text: reply1}, {Kind: "user_text", Text: prompt2}}},
		{From: 6, NewInput: []Item{{Kind: "assistant_text", Text: reply2}, {Kind: "tool_call", Name: "WebFetch", Text: fetchInput},
			{Kind: "tool_result", Text: summary}}},
	}
}

func withUserAgent(h []byte, ua string) []byte {
	return append(h[:len(h)-1], `,"User-Agent":`+q(ua)+`}`...)
}

// plainMessagesThread adds a thread of 3 tool-less /v1/messages calls from a
// client that isn't Claude Code (curl, with a session header): no tools, like
// Claude Code's title and WebFetch calls, yet every call is a real turn.
func (g *gen) plainMessagesThread(key string, start time.Time) {
	const model = "claude-opus-5-5"
	session := g.newSession()
	keyHash := reqlogdb.KeyHash(clientKey(key))
	hdr := withUserAgent(headers(clientKey(key), "X-Session-Id", session), "curl/8.7.1")
	prompt := func(i int) string { return fmt.Sprintf("Synthetic chat prompt %d.", i) }
	reply := func(i int) string { return fmt.Sprintf("Synthetic chat reply %d.", i) }
	var history []string
	pe := &g.expected.PlainMessages
	t := start
	for i := 0; i < 3; i++ {
		history = append(history, `{"role":"user","content":`+q(prompt(i))+`}`)
		body := `{"model":` + q(model) + `,"max_tokens":1024,"stream":true,"messages":[` + strings.Join(history, ",") + `]}`
		tokens, raw := claudeTokens(g, i)
		requestID := g.newRequestID()
		latency := 2 * time.Second
		g.request(&reqlogdb.Record{Time: t, Duration: latency + 8*time.Millisecond, RequestID: requestID, Method: "POST", URL: "/v1/messages",
			Status: 200, Model: model, KeyHash: keyHash, Headers: hdr, Body: []byte(body),
			Response: anthropicSSE(model, tokens, `{"type":"text","text":`+q(reply(i))+`}`)})
		g.call(&reqlogdb.Call{Time: t.Add(3 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
			Provider: "claude", Stream: true, Tokens: tokens, Latency: latency, TTFT: latency / 4}, raw)
		history = append(history, `{"role":"assistant","content":[{"type":"text","text":`+q(reply(i))+`}]}`)
		pe.Messages = append(pe.Messages, Message{"user", prompt(i)}, Message{"assistant", reply(i)})
		if i > 0 {
			pe.Pages = append(pe.Pages, Page{From: i + 1, NewInput: []Item{{Kind: "assistant_text", Text: reply(i - 1)}, {Kind: "user_text", Text: prompt(i)}}})
		}
		t = t.Add(latency + 30*time.Second)
	}
	pe.Session, pe.Calls, pe.FirstPrompt, pe.LastReply = session, 3, prompt(0), reply(2)
}

// t3TitleThreads adds T3 Code's title requests as Claude Code sends them: a
// call with T3's title prompt and Claude Code's own title side call, which are
// sent together and logged in either order. The last thread's calls each fail
// on one account before the next account answers.
func (g *gen) t3TitleThreads(key string, at time.Time) {
	const (
		generate   = "Generate a title that will help the user recognize this T3 Code thread weeks later.\nReturn JSON with keys title and needsRefinement."
		regenerate = "Regenerate the title for an existing T3 Code thread so the user can recognize it weeks later.\nThe previous title was \"Fixture title\"."
	)
	g.t3TitleThread(key, at, generate, false, false)
	g.t3TitleThread(key, at.Add(time.Minute), generate, true, false)
	g.t3TitleThread(key, at.Add(2*time.Minute), regenerate, true, false)
	g.t3TitleThread(key, at.Add(3*time.Minute), regenerate, false, true)
}

func (g *gen) t3TitleThread(key string, at time.Time, prompt string, sideFirst, failover bool) {
	const model = "claude-haiku-5-5"
	session := g.newSession()
	g.expected.Titles = append(g.expected.Titles, session)
	keyHash := reqlogdb.KeyHash(clientKey(key))
	calls := []struct{ tools, prompt string }{
		{`,"tools":` + claudeTools, prompt},
		{`,"tools":[]`, "<tools-used-before-summary>unreadable-tools-used-before-summary</tools-used-before-summary>\n<session>\n" + prompt + "\n</session>"},
	}
	if sideFirst {
		calls[0], calls[1] = calls[1], calls[0]
	}
	for _, c := range calls {
		body := `{"model":` + q(model) + `,"max_tokens":1024,"system":` + claudeSystem + c.tools + `,"messages":[{"role":"user","content":` + q(c.prompt) + `}]}`
		tokens, raw := claudeTokens(g, 0)
		requestID := g.newRequestID()
		latency := time.Second
		g.request(&reqlogdb.Record{Time: at, Duration: latency, RequestID: requestID, Method: "POST", URL: "/v1/messages", Status: 200, Model: model,
			KeyHash: keyHash, Headers: headers(clientKey(key), "X-Claude-Code-Session-Id", session), Body: []byte(body),
			Response: anthropicJSON(model, `{"type":"text","text":"{\"title\":\"Fixture title\"}"}`, tokens)})
		if failover {
			g.call(&reqlogdb.Call{Time: at.Add(2 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
				Provider: "claude", Failed: true, FailStatus: 403}, 0)
		}
		g.call(&reqlogdb.Call{Time: at.Add(3 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
			Provider: "claude", Tokens: tokens, Latency: latency}, raw)
		at = at.Add(latency + time.Second)
	}
}

// otherTitleThread adds two tool-less title requests of a client that isn't T3
// Code or Claude Code, under one session id.
func (g *gen) otherTitleThread(key string, at time.Time) {
	const model = "claude-haiku-5-5"
	session := g.newSession()
	g.expected.Titles = append(g.expected.Titles, session)
	keyHash := reqlogdb.KeyHash(clientKey(key))
	body := `{"model":` + q(model) + `,"max_tokens":1024,"messages":[{"role":"user","content":"You are coming up with a succinct title and git branch name for a synthetic session."}]}`
	for range 2 {
		tokens, raw := claudeTokens(g, 0)
		requestID := g.newRequestID()
		g.request(&reqlogdb.Record{Time: at, Duration: time.Second, RequestID: requestID, Method: "POST", URL: "/v1/messages", Status: 200, Model: model,
			KeyHash: keyHash, Headers: withUserAgent(headers(clientKey(key), "X-Session-Id", session), "curl/8.7.1"), Body: []byte(body),
			Response: anthropicJSON(model, `{"type":"text","text":"Fixture title"}`, tokens)})
		g.call(&reqlogdb.Call{Time: at.Add(3 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
			Provider: "claude", Tokens: tokens, Latency: time.Second}, raw)
		at = at.Add(time.Minute)
	}
}

// sideCall adds a one-call thread of claude-haiku-5-5, as a client makes for a
// title; withFailure puts an overloaded call before it in the same thread.
func (g *gen) sideCall(key string, at time.Time, withFailure bool) {
	const model = "claude-haiku-5-5"
	session := g.newSession()
	body := `{"model":"claude-haiku-5-5","max_tokens":64,"system":` + claudeSystem + `,"messages":[{"role":"user","content":"Write a five-word title for this synthetic conversation."}]}`
	keyHash := reqlogdb.KeyHash(clientKey(key))
	if withFailure {
		requestID := g.newRequestID()
		latency := g.between(200*time.Millisecond, 900*time.Millisecond)
		g.request(&reqlogdb.Record{Time: at, Duration: latency, RequestID: requestID, Method: "POST", URL: "/v1/messages", Status: 529, Model: model,
			KeyHash: keyHash, Headers: headers(clientKey(key), "X-Claude-Code-Session-Id", session), Body: []byte(body),
			Response: []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`),
			Upstream: []byte("=== API ERROR 529 ===\nthe fixture upstream is overloaded\n\n")})
		g.call(&reqlogdb.Call{Time: at.Add(3 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
			Provider: "claude", Latency: latency, Failed: true, FailStatus: 529}, 0)
		at = at.Add(latency + 2*time.Second)
	}
	latency := g.between(400*time.Millisecond, 2500*time.Millisecond)
	tokens, raw := claudeTokens(g, 0)
	requestID := g.newRequestID()
	text := `{"type":"text","text":"Synthetic fixture planning session"}`
	g.request(&reqlogdb.Record{Time: at, Duration: latency + 8*time.Millisecond, RequestID: requestID, Method: "POST", URL: "/v1/messages",
		Status: 200, Model: model, KeyHash: keyHash, Headers: headers(clientKey(key), "X-Claude-Code-Session-Id", session),
		Body: []byte(body), Response: anthropicJSON(model, text, tokens)})
	g.call(&reqlogdb.Call{Time: at.Add(3 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
		Provider: "claude", Tokens: tokens, Latency: latency}, raw)
}

func anthropicJSON(model, block string, t reqlogdb.CallTokens) []byte {
	return []byte(`{"id":"msg_fixture","type":"message","role":"assistant","model":` + q(model) + `,"content":[` + block +
		`],"stop_reason":"end_turn","usage":{"input_tokens":` + fmt.Sprint(t.UncachedInput) + `,"output_tokens":` + fmt.Sprint(t.Output) + `}}`)
}

const codexInstructions = "You are the fixture coding agent of a synthetic test project."

// responsesThread adds a Codex style thread of n calls on /v1/responses,
// alternating shell calls and replies. failAt > 0 makes that call fail with
// 429 and retries it in a new request.
func (g *gen) responsesThread(key string, start time.Time, n, failAt int) {
	const model = "gpt-5.5"
	session := g.newSession()
	keyHash := reqlogdb.KeyHash(clientKey(key))
	input := []string{userItem("Look at the synthetic repository and fix the failing fixture test.")}
	t := start
	for i := 1; i <= n; i++ {
		body := `{"model":"gpt-5.5","stream":true,"instructions":` + q(codexInstructions) + `,"input":[` + strings.Join(input, ",") + `]}`
		hdr := headers(clientKey(key), "Session_id", session)
		if i == failAt {
			requestID := g.newRequestID()
			latency := g.between(100*time.Millisecond, 600*time.Millisecond)
			g.request(&reqlogdb.Record{Time: t, Duration: latency, RequestID: requestID, Method: "POST", URL: "/v1/responses", Status: 429, Model: model,
				KeyHash: keyHash, Headers: hdr, Body: []byte(body),
				Response: []byte(`{"error":{"message":"rate limited by the fixture upstream","type":"rate_limit_error"}}`),
				Upstream: []byte("=== API ERROR 429 ===\nrate limited by the fixture upstream\n\n")})
			g.call(&reqlogdb.Call{Time: t.Add(3 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
				Provider: "codex", Stream: true, Latency: latency, Failed: true, FailStatus: 429}, 0)
			t = t.Add(latency + 3*time.Second)
		}
		latency := g.between(time.Second, 15*time.Second)
		callTime := t.Add(5 * time.Millisecond)
		var out, next string
		if i%2 == 1 && i < n {
			callID := fmt.Sprintf("call_fixture_%s_%d", session[:8], i)
			out = functionCall(callID, "go test ./fixture/...")
			next = functionOutput(callID, fmt.Sprintf("ok  fixture/step%d  0.%03ds", i, i))
		} else {
			out = messageItem(fmt.Sprintf("Fixed part %d of the synthetic test.", i))
			next = userItem(fmt.Sprintf("Thanks. Now part %d, please.", i+1))
		}
		tokens, raw := codexTokens(g, i)
		requestID := g.newRequestID()
		g.request(&reqlogdb.Record{Time: t, Duration: latency + 9*time.Millisecond, RequestID: requestID, Method: "POST", URL: "/v1/responses",
			Status: 200, Model: model, KeyHash: keyHash, Headers: hdr, Body: []byte(body), Response: responsesSSE(model, out, tokens)})
		g.call(&reqlogdb.Call{Time: callTime, RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model, Provider: "codex",
			Stream: true, Tokens: tokens, Latency: latency, TTFT: latency / 3}, raw)
		input = append(input, out, next)
		t = callTime.Add(latency).Add(g.between(500*time.Millisecond, 90*time.Second))
	}
}

func userItem(text string) string {
	return `{"type":"message","role":"user","content":[{"type":"input_text","text":` + q(text) + `}]}`
}

func messageItem(text string) string {
	return `{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":` + q(text) + `,"annotations":[]}]}`
}

func functionCall(callID, command string) string {
	return `{"type":"function_call","status":"completed","call_id":` + q(callID) + `,"name":"shell","arguments":` + q(`{"command":`+q(command)+`}`) + `}`
}

func functionOutput(callID, output string) string {
	return `{"type":"function_call_output","call_id":` + q(callID) + `,"output":` + q(output) + `}`
}

func responseObject(id, model, status, item string, t reqlogdb.CallTokens) string {
	output := "[]"
	usage := ""
	if item != "" {
		output = "[" + item + "]"
		usage = `,"usage":{"input_tokens":` + fmt.Sprint(t.Input) + `,"input_tokens_details":{"cached_tokens":` + fmt.Sprint(t.CacheRead) +
			`},"output_tokens":` + fmt.Sprint(t.Output) + `,"output_tokens_details":{"reasoning_tokens":` + fmt.Sprint(t.Reasoning) +
			`},"total_tokens":` + fmt.Sprint(t.Total) + `}`
	}
	return `{"id":` + q(id) + `,"object":"response","model":` + q(model) + `,"status":` + q(status) + `,"output":` + output + usage + `}`
}

func responsesSSE(model, item string, t reqlogdb.CallTokens) []byte {
	var b strings.Builder
	ev := func(typ, data string) { fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", typ, data) }
	ev("response.created", `{"type":"response.created","response":`+responseObject("resp_fixture", model, "in_progress", "", t)+`}`)
	ev("response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":`+item+`}`)
	ev("response.completed", `{"type":"response.completed","response":`+responseObject("resp_fixture", model, "completed", item, t)+`}`)
	return []byte(b.String())
}

// wsTurn is one turn of the fixture's Codex WebSocket thread: when its WS row
// and its call start (offsets from the connection's start), what the client
// sent and what the model answered.
type wsTurn struct {
	row, call time.Duration
	latency   time.Duration
	input     string // the frame's one input item
	output    string // the response's one output item
	want      []Item // the input item as the turns endpoint shows it, uncut
}

// wsThread adds a Codex Responses WebSocket connection: one GET row and one
// WS row per turn, all with the connection's request_id, as the WebSocket
// turn log stores them. Turns after the first send previous_response_id and
// only their new item. The rows of turns 2 and 3 fall in the same second,
// turn 2's on the whole second, so their ts text sorts the wrong way. The rows
// of turns 3 and 4 lie in their call's millisecond, after the call's stored ts.
func (g *gen) wsThread(key string, start time.Time) {
	const model = "gpt-5.5"
	session := g.newSession()
	requestID := g.newRequestID()
	keyHash := reqlogdb.KeyHash(clientKey(key))
	hdr := headers(clientKey(key), "Session_id", session)
	listOut := "README.md main.go fixture-notes.txt go.mod go.sum and twelve generated test files"
	mainOut := "package main\n\nfunc main() { println(\"synthetic fixture\") }"
	turns := []wsTurn{
		{row: 2250 * time.Millisecond, call: 2300 * time.Millisecond, latency: 3200 * time.Millisecond,
			input:  userItem("Please list the files in the synthetic project and describe each one briefly."),
			output: functionCall("call_ws_1", "ls"),
			want:   []Item{{Kind: "user_text", Text: "Please list the files in the synthetic project and describe each one briefly."}}},
		{row: 7 * time.Second, call: 7050 * time.Millisecond, latency: 150 * time.Millisecond,
			input: functionOutput("call_ws_1", listOut), output: messageItem("The project has a README, a main package and generated tests."),
			want: []Item{{Kind: "tool_result", Text: listOut}}},
		{row: 7500*time.Millisecond + 250*time.Microsecond, call: 7500 * time.Millisecond, latency: 2 * time.Second,
			input: userItem("ok, now open main.go"), output: functionCall("call_ws_3", "cat main.go"),
			want: []Item{{Kind: "user_text", Text: "ok, now open main.go"}}},
		{row: 11040*time.Millisecond + 400*time.Microsecond, call: 11040 * time.Millisecond, latency: 4 * time.Second,
			input: functionOutput("call_ws_3", mainOut), output: messageItem("main.go prints one line."),
			want: []Item{{Kind: "tool_result", Text: mainOut}}},
		{row: 95 * time.Second, call: 95030 * time.Millisecond, latency: 2500 * time.Millisecond,
			input: userItem("Run the tests once more."), output: functionCall("call_ws_5", "go test ./..."),
			want: []Item{{Kind: "user_text", Text: "Run the tests once more."}}},
		{row: 104 * time.Second, call: 104020 * time.Millisecond, latency: 1500 * time.Millisecond,
			input: functionOutput("call_ws_5", "ok  synthetic/fixture  0.012s"), output: messageItem("All synthetic tests pass."),
			want: []Item{{Kind: "tool_result", Text: "ok  synthetic/fixture  0.012s"}}},
	}
	last := turns[len(turns)-1]
	conn := &reqlogdb.Record{Time: start, Duration: last.call + last.latency + time.Second, RequestID: requestID, Method: "GET",
		URL: "/v1/responses", Status: 101, KeyHash: keyHash, Headers: hdr}
	g.request(conn)
	rows := make([]int64, len(turns))
	for i, turn := range turns {
		frame := `{"type":"response.create","model":"gpt-5.5"`
		if i == 0 {
			frame += `,"instructions":` + q(codexInstructions)
		} else {
			frame += `,"previous_response_id":"resp_ws_` + fmt.Sprint(i) + `"`
		}
		frame += `,"input":[` + turn.input + `]}`
		tokens, raw := codexTokens(g, i+1)
		respID := "resp_ws_" + fmt.Sprint(i+1)
		end := start.Add(turn.call + turn.latency)
		timeline := wsEvent(start.Add(turn.call+turn.latency/5), `{"type":"response.created","response":`+responseObject(respID, model, "in_progress", "", tokens)+`}`) +
			"\n\n" + wsEvent(end, `{"type":"response.completed","response":`+responseObject(respID, model, "completed", turn.output, tokens)+`}`)
		rows[i] = g.request(&reqlogdb.Record{Time: start.Add(turn.row), Duration: end.Sub(start.Add(turn.row)), RequestID: requestID, Method: "WS",
			URL: "/v1/responses", Status: 200, Model: model, KeyHash: keyHash, Headers: hdr, Body: []byte(frame), Response: []byte(timeline)})
		g.call(&reqlogdb.Call{Time: start.Add(turn.call), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
			Provider: "codex", Stream: true, Tokens: tokens, Latency: turn.latency, TTFT: turn.latency / 5}, raw)
	}

	te := TurnsExpect{From: 2, Limit: 3, ItemChars: 40, Total: len(turns), Next: 5}
	for i := te.From - 1; i < te.From-1+te.Limit; i++ {
		te.N = append(te.N, i+1)
		te.Row = append(te.Row, rows[i])
		kind := "user"
		if turns[i].want[0].Kind == "tool_result" {
			kind = "tool"
		}
		te.GapKind = append(te.GapKind, kind)
		var items []Item
		for _, it := range turns[i].want {
			if r := []rune(it.Text); len(r) > te.ItemChars {
				it.Text, it.Truncated = string(r[:te.ItemChars]), true
			}
			items = append(items, it)
		}
		te.NewInput = append(te.NewInput, items)
	}
	g.expected.WSSession, g.expected.WSRequestID, g.expected.Turns = session, requestID, te
}

func wsEvent(at time.Time, payload string) string {
	return "Timestamp: " + at.UTC().Format(time.RFC3339Nano) + "\nEvent: websocket.response\n" + payload
}

// chatThread adds a thread of n non-streamed Chat Completions calls.
func (g *gen) chatThread(key string, start time.Time, n int) {
	const model = "gpt-5.5"
	session := g.newSession()
	keyHash := reqlogdb.KeyHash(clientKey(key))
	messages := []string{`{"role":"system","content":"You answer questions about a synthetic fixture."}`,
		`{"role":"user","content":"What is in the synthetic fixture?"}`}
	t := start
	for i := 1; i <= n; i++ {
		body := `{"model":"gpt-5.5","messages":[` + strings.Join(messages, ",") + `]}`
		reply := fmt.Sprintf("Answer %d: generated keys, threads and calls.", i)
		tokens, raw := codexTokens(g, i)
		latency := g.between(time.Second, 6*time.Second)
		requestID := g.newRequestID()
		g.request(&reqlogdb.Record{Time: t, Duration: latency + 7*time.Millisecond, RequestID: requestID, Method: "POST", URL: "/v1/chat/completions",
			Status: 200, Model: model, KeyHash: keyHash, Headers: headers(clientKey(key), "X-Session-ID", session), Body: []byte(body),
			Response: []byte(`{"id":"chatcmpl-fixture","object":"chat.completion","model":"gpt-5.5","choices":[{"index":0,"message":{"role":"assistant","content":` +
				q(reply) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":` + fmt.Sprint(tokens.Input) + `,"completion_tokens":` + fmt.Sprint(tokens.Output) + `}}`)})
		g.call(&reqlogdb.Call{Time: t.Add(4 * time.Millisecond), RequestID: requestID, SessionID: session, KeyHash: keyHash, Model: model,
			Provider: "openai", Tokens: tokens, Latency: latency}, raw)
		messages = append(messages, `{"role":"assistant","content":`+q(reply)+`}`, `{"role":"user","content":"And then?"}`)
		t = t.Add(latency + g.between(10*time.Second, 60*time.Second))
	}
}

// refusal adds a request CPA refused itself: a row and no call.
func (g *gen) refusal(key string, at time.Time) {
	g.request(&reqlogdb.Record{Time: at, Duration: 2 * time.Millisecond, RequestID: g.newRequestID(), Method: "POST", URL: "/v1/messages",
		Status: 403, Model: "claude-opus-5-5", KeyHash: reqlogdb.KeyHash(clientKey(key)), Headers: headers(clientKey(key), "", ""),
		Body:     []byte(`{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`),
		Response: []byte(`{"error":{"code":"model_not_found","message":"this key may not use claude-opus-5-5"}}`)})
}

// backfillEvents adds CPAMP events older than every call, for the backfill.
func (g *gen) backfillEvents(start time.Time, n int) {
	keys := []string{TeamA, TeamB, ""}
	for i := 0; i < n; i++ {
		c := &reqlogdb.Call{Time: start.Add(time.Duration(i) * 3 * time.Hour), RequestID: g.newRequestID(), KeyHash: reqlogdb.KeyHash(clientKey(keys[i%3])),
			Model: "claude-opus-5-5", Provider: "claude", Stream: true, Latency: g.between(2*time.Second, 9*time.Second)}
		if i%5 != 4 {
			c.SessionID = g.newSession()
		}
		var raw int64
		c.Tokens, raw = claudeTokens(g, i)
		g.events = append(g.events, event{call: c, rawInput: raw, backfillTag: "backfill"})
		g.expected.BackfillEvents++
	}
}

func (g *gen) writeRequestLog(path string) error {
	store, err := reqlogdb.Open(path)
	if err != nil {
		return err
	}
	if err = store.InsertBatch(g.records); err != nil {
		_ = store.Close()
		return err
	}
	if err = store.InsertCalls(g.calls); err != nil {
		_ = store.Close()
		return err
	}
	if _, err = store.DB().Exec("PRAGMA journal_mode=DELETE"); err != nil {
		_ = store.Close()
		return err
	}
	return store.Close()
}

// usageSchema's usage_events has the 66 columns of CPAMP's own table, so a
// test sees what SQLite reads when it rereads CPAMP's schema.
const usageSchema = `
CREATE TABLE usage_events (
  id integer primary key autoincrement, request_id text, event_hash text not null unique,
  timestamp_ms integer not null, timestamp text not null, provider text, executor_type text, model text not null,
  endpoint text, method text, path text, client_ip text, x_forwarded_for text, user_agent text,
  auth_type text, auth_index text, source text, source_hash text, api_key_hash text,
  account_snapshot text, auth_label_snapshot text, auth_file_snapshot text, auth_provider_snapshot text,
  auth_account_id_snapshot text, auth_project_id_snapshot text, auth_snapshot_at_ms integer,
  requested_model text, resolved_model text, reasoning_effort text, service_tier text,
  request_service_tier text, response_service_tier text, cache_input_mode text,
  input_tokens integer not null default 0, output_tokens integer not null default 0, reasoning_tokens integer not null default 0,
  cached_tokens integer not null default 0, cache_tokens integer not null default 0,
  cache_read_tokens integer not null default 0, cache_creation_tokens integer not null default 0,
  normalized_uncached_input_tokens integer, normalized_total_input_tokens integer,
  normalized_cache_read_tokens integer, normalized_cache_creation_tokens integer,
  total_tokens integer not null default 0, latency_ms integer, ttft_ms integer,
  failed integer not null default 0, fail_status_code integer, fail_summary text, response_metadata_json text,
  header_quota_recover_at_ms integer, header_quota_used_percent real, header_quota_plan_type text,
  header_error_kind text, header_error_code text, header_trace_id text, fail_body text, raw_json text,
  response_model text, session_id text, parent_session_id text, access_token_sha256 text,
  generate integer, stream integer, created_at_ms integer not null
);
CREATE INDEX idx_usage_events_timestamp ON usage_events(timestamp_ms);
CREATE TABLE api_key_aliases (api_key_hash text primary key, alias text not null, updated_at_ms integer not null);
CREATE TABLE settings (key text primary key, value text);
INSERT INTO settings VALUES ('fixture', 'not readable through reqlog-api');
`

func (g *gen) writeUsage(path string) error {
	db, err := sql.Open("sqlite3", "file:"+path+"?_journal_mode=DELETE")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec(usageSchema); err != nil {
		return err
	}
	for i, name := range []string{TeamA, TeamB, TeamC} {
		if _, err = tx.Exec("INSERT INTO api_key_aliases VALUES (?, ?, ?)", reqlogdb.KeyHash(clientKey(name)), name, g.anchor.UnixMilli()-int64(i)); err != nil {
			return err
		}
	}
	events := append([]event(nil), g.events...)
	sort.SliceStable(events, func(i, j int) bool { return events[i].call.Time.Before(events[j].call.Time) })
	for i, ev := range events {
		c := ev.call
		var failStatus any
		if c.Failed {
			failStatus = c.FailStatus
		}
		_, err = tx.Exec(`INSERT INTO usage_events (request_id, event_hash, timestamp_ms, timestamp, provider, model, api_key_hash,
			input_tokens, output_tokens, reasoning_tokens, cached_tokens, cache_read_tokens, cache_creation_tokens,
			normalized_uncached_input_tokens, normalized_total_input_tokens, normalized_cache_read_tokens, normalized_cache_creation_tokens,
			total_tokens, latency_ms, ttft_ms, failed, fail_status_code, session_id, parent_session_id, stream, created_at_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			c.RequestID, fmt.Sprintf("fixture-event-%d-%s", i, ev.backfillTag), c.Time.UnixMilli(), c.Time.UTC().Format(time.RFC3339Nano),
			c.Provider, c.Model, nullable(c.KeyHash), ev.rawInput, c.Tokens.Output, c.Tokens.Reasoning, 0, c.Tokens.CacheRead, c.Tokens.CacheWrite,
			c.Tokens.UncachedInput, c.Tokens.Input, c.Tokens.CacheRead, c.Tokens.CacheWrite, c.Tokens.Total,
			c.Latency.Milliseconds(), c.TTFT.Milliseconds(), c.Failed, failStatus, nullable(c.SessionID), nullable(c.ParentSessionID),
			c.Stream, c.Time.UnixMilli()+500)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// chartCSV is the answer of the docs' chart example for key team-a: tokens
// per local day and model over the last 7 days, from the generated calls.
func (g *gen) chartCSV() []byte {
	type cell struct{ day, model string }
	sums := map[cell]int64{}
	boundary := g.anchor.Add(-7 * 24 * time.Hour)
	teamA := reqlogdb.KeyHash(clientKey(TeamA))
	for _, c := range g.calls {
		if c.KeyHash == teamA && !c.Time.Before(boundary) {
			sums[cell{c.Time.In(g.loc).Format("2006-01-02"), c.Model}] += c.Tokens.Total
		}
	}
	cells := make([]cell, 0, len(sums))
	for k := range sums {
		cells = append(cells, k)
	}
	sort.Slice(cells, func(i, j int) bool {
		if cells[i].day != cells[j].day {
			return cells[i].day < cells[j].day
		}
		return cells[i].model < cells[j].model
	})
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"day", "model", "tokens"})
	for _, c := range cells {
		_ = w.Write([]string{c.day, c.model, fmt.Sprint(sums[c])})
	}
	w.Flush()
	return b.Bytes()
}
