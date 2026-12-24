package reqlogapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogapi/fixture"
)

// Every /v1/ route needs a listed caller's key; the docs page doesn't.
func TestRequireKey(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	for _, c := range []struct {
		auth string
		want int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer wrong", http.StatusUnauthorized},
		{testKey, http.StatusUnauthorized}, // no "Bearer "
		{"Basic " + testKey, http.StatusUnauthorized},
		{"Bearer " + testKey, http.StatusOK},
		{"Bearer other-key", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/keys", nil)
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("Authorization %q: %d %s, want %d", c.auth, w.Code, w.Body, c.want)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK {
		t.Errorf("GET / without a key: %d, want 200", w.Code)
	}
}

func TestParseCallerKeys(t *testing.T) {
	sum := sha256.Sum256([]byte("k"))
	h := hex.EncodeToString(sum[:])
	for _, bad := range []string{
		"", "# only a comment\n", "board\n", "board " + h + " extra\n", "board abc\n",
		"board " + h + "\nboard " + h + "\n", "a " + h + "\nb " + h + "\n",
	} {
		if _, err := parseCallerKeys([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	k, err := parseCallerKeys([]byte("# callers\n\nboard " + h + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if name, ok := k.caller("k"); !ok || name != "board" {
		t.Errorf("caller(k) = %q %v, want board", name, ok)
	}
	if _, ok := k.caller("x"); ok {
		t.Error("caller(x) found")
	}
}

// Every statement a Board request runs reads calls and requests through an
// index. A plan line that scans calls or requests fails the test.
func TestBoardPlansUseIndexes(t *testing.T) {
	srv, _ := newTestServer(t)
	list0, count0, cand0 := threadsSQL(0)
	list2, count2, cand2 := threadsSQL(2)
	statements := map[string][]any{
		list0:          {"a", "b", "a", "[]", 25, 0},
		count0:         {"a", "b", "a", "[]"},
		cand0:          {"a", "b", "a", "[]"},
		list2:          {"k1", "k2", "a", "b", "a", "[]", 25, 0},
		count2:         {"k1", "k2", "a", "b", "a", "[]"},
		cand2:          {"k1", "k2", "a", "b", "a", "[]"},
		threadKeySQL:   {"s"},
		keysSQL:        {"a"},
		threadCallsSQL: {"s"},
		rowMetasSQL(3): {"r1", "r2", "r3"},
	}
	for stmt, args := range statements {
		rows, err := srv.store.DB().Query("EXPLAIN QUERY PLAN "+stmt, args...)
		if err != nil {
			t.Fatalf("%v\n%s", err, stmt)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		// A scan of the statement's own WITH tables (co-routines) is fine:
		// they are built from index ranges.
		withTables := map[string]bool{}
		for _, line := range plan {
			if name, ok := strings.CutPrefix(line, "CO-ROUTINE "); ok {
				withTables[name] = true
			}
			if name, ok := strings.CutPrefix(line, "MATERIALIZE "); ok {
				withTables[name] = true
			}
		}
		for _, line := range plan {
			// json_each reads the statement's JSON argument, not a stored table.
			if name, ok := strings.CutPrefix(line, "SCAN "); ok && !withTables[name] && !strings.HasPrefix(name, "json_each ") {
				t.Errorf("plan scans a table: %q\nplan: %q\n%s", line, plan, stmt)
			}
		}
	}
}

func getJSON(t *testing.T, h http.Handler, target string, v any) {
	t.Helper()
	code, body := do(t, h, http.MethodGet, target, "")
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", target, code, body)
	}
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
}

func keyHashOf(name string) string {
	sum := sha256.Sum256([]byte("fixture-key-" + name))
	return hex.EncodeToString(sum[:])
}

func TestThreadsOnFixture(t *testing.T) {
	srv, exp := newTestServer(t)
	h := srv.Handler()
	from := time.Now().Add(-15 * 24 * time.Hour).UTC().Format(time.RFC3339)
	to := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	base := "/v1/threads?from=" + url.QueryEscape(from) + "&to=" + url.QueryEscape(to)

	var all ThreadsPage
	getJSON(t, h, base+"&limit=100", &all)
	if all.Total != len(all.Threads) || all.Total < 5 {
		t.Fatalf("total %d, %d threads", all.Total, len(all.Threads))
	}
	var long *ThreadRow
	for i, r := range all.Threads {
		if r.Calls < 2 {
			t.Errorf("thread %s has %d call: side calls are left out", r.Session, r.Calls)
		}
		if i > 0 && r.FirstTS.After(all.Threads[i-1].FirstTS) {
			t.Errorf("thread %s is out of order", r.Session)
		}
		if string(r.Session) == exp.LongSession {
			long = &all.Threads[i]
		}
		if slices.Contains(exp.Titles, string(r.Session)) {
			t.Errorf("title thread %s is listed", r.Session)
		}
	}
	if long == nil {
		t.Fatalf("the long thread %s is missing", exp.LongSession)
	}
	if long.Calls != exp.LongCalls || long.KeyName == nil || *long.KeyName != fixture.TeamA || long.Key != KeyHash(keyHashOf(fixture.TeamA)) {
		t.Errorf("long thread: %d calls, key %s name %v", long.Calls, long.Key, long.KeyName)
	}
	if long.FirstPrompt == nil || long.LastReply == nil || len([]rune(*long.LastReply)) > previewChars {
		t.Errorf("long thread previews: %v %v", long.FirstPrompt, long.LastReply)
	}

	var paged ThreadsPage
	getJSON(t, h, base+"&limit=2&offset=1", &paged)
	if paged.Total != all.Total || len(paged.Threads) != 2 || paged.Threads[0].Session != all.Threads[1].Session {
		t.Errorf("limit=2&offset=1: total %d, %d threads", paged.Total, len(paged.Threads))
	}

	var teamB ThreadsPage
	getJSON(t, h, base+"&key="+keyHashOf(fixture.TeamB)+"&key="+keyHashOf("nobody"), &teamB)
	if teamB.Total == 0 {
		t.Fatal("no team-b threads")
	}
	for _, r := range teamB.Threads {
		if r.Key != KeyHash(keyHashOf(fixture.TeamB)) {
			t.Errorf("key filter returned key %s", r.Key)
		}
	}

	for _, bad := range []string{
		"/v1/threads", "/v1/threads?from=" + url.QueryEscape(from), base + "&key=ABC", base + "&limit=0", base + "&limit=101",
		"/v1/threads?from=" + url.QueryEscape(to) + "&to=" + url.QueryEscape(from), base + "&session=1",
		base + strings.Repeat("&key="+keyHashOf("x"), maxThreadKeys+1),
	} {
		if code, body := do(t, h, http.MethodGet, bad, ""); code != http.StatusBadRequest {
			t.Errorf("GET %s: %d %s, want 400", bad, code, body)
		}
	}
}

func TestKeysOnFixture(t *testing.T) {
	srv, _ := newTestServer(t)
	var keys []KeyRow
	getJSON(t, srv.Handler(), "/v1/keys?since="+url.QueryEscape(time.Now().Add(-30*24*time.Hour).UTC().Format(time.RFC3339)), &keys)
	got := map[string]KeyRow{}
	for _, k := range keys {
		got[string(k.Key)] = k
	}
	for _, name := range []string{fixture.TeamA, fixture.TeamB, fixture.TeamC} {
		k, ok := got[keyHashOf(name)]
		if !ok || k.Name == nil || *k.Name != name || k.LastTS == nil {
			t.Errorf("key %s: %+v", name, k)
		}
	}
	if k, ok := got[hex.EncodeToString(func() []byte { s := sha256.Sum256([]byte("fixture-key-unnamed")); return s[:] }())]; !ok || k.Name != nil {
		t.Errorf("the unnamed key: %+v %v", k, ok)
	}
}

// Messages hold only the person's text and the assistant's text of the
// thread's turns, in order, whole.
func TestMessagesOnFixture(t *testing.T) {
	srv, exp := newTestServer(t)
	h := srv.Handler()
	var page MessagesPage
	getJSON(t, h, "/v1/threads/"+exp.LongSession+"/messages?limit=200", &page)
	if page.TotalTurns != exp.LongCalls || page.Next != 0 || len(page.Messages) == 0 || page.Key != KeyHash(keyHashOf(fixture.TeamA)) {
		t.Fatalf("total %d next %d key %s, %d messages", page.TotalTurns, page.Next, page.Key, len(page.Messages))
	}
	turns, err := srv.turns(context.Background(), TurnsRequest{Session: SessionID(exp.LongSession), From: 1, Limit: 200, ItemChars: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, tn := range turns.Turns {
		for _, it := range tn.NewInput {
			if it.Kind == ItemUserText {
				want = append(want, fmt.Sprintf("%d user %s", tn.N, it.Text))
			}
		}
		for _, it := range tn.Output {
			if it.Kind == ItemAssistantText {
				want = append(want, fmt.Sprintf("%d assistant %s", tn.N, it.Text))
			}
		}
	}
	var got []string
	for _, m := range page.Messages {
		got = append(got, fmt.Sprintf("%d %s %s", m.Turn, m.Role, m.Text))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("messages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	var first MessagesPage
	getJSON(t, h, "/v1/threads/"+exp.LongSession+"/messages?limit=10", &first)
	if first.Next != 11 {
		t.Errorf("limit=10: next_from %d, want 11", first.Next)
	}
	for _, bad := range []string{"/v1/threads/a%20b/messages", "/v1/threads/" + exp.LongSession + "/messages?limit=201"} {
		if code, body := do(t, h, http.MethodGet, bad, ""); code != http.StatusBadRequest {
			t.Errorf("GET %s: %d %s, want 400", bad, code, body)
		}
	}
	if code, _ := do(t, h, http.MethodGet, "/v1/threads/no-such-session/messages", ""); code != http.StatusNotFound {
		t.Errorf("unknown session: %d, want 404", code)
	}
}

// Real starts of client context, as Claude Code and Codex sent them in
// December 2026, and prompts that must stay prompts.
func TestContextMarkers(t *testing.T) {
	context := []string{
		"<system-reminder>\nAs you answer the user's questions, you can use the following context:",
		"# Environment\nYou have been invoked in the following environment: \n - Primary working directory: /Users/a/p",
		"# Environment update\n - Primary working directory: /Users/a/p",
		"SessionStart hook additional context: This session runs on the Mac",
		"Base directory for this skill: /Users/a/.claude/skills/architect\n\n# Architect",
		"The user hasn't heard from you in a while — say in a few words what you're doing, then continue.",
		"Tool loaded.",
		"The following deferred tools are now available via ToolSearch.",
		"<permissions instructions>\nFilesystem sandboxing",
		"<environment_context>\n  <cwd>/home/a/p</cwd>\n</environment_context>",
		"<skills_instructions>\n## Skills",
		"# AGENTS.md instructions for /Users/a/p\n\n<INSTRUCTIONS>",
		"You are Codex, an agent based on GPT-6.",
		"<multi_agent_mode>Any earlier instructions",
		"## Memory\n\nUse the injected MEMORY_SUMMARY",
	}
	for _, text := range context {
		if !isContext(text) {
			t.Errorf("not context: %q", text)
		}
	}
	prompts := []string{
		"pull latest code from pm tool.\nI want to have a new page",
		"<command-message>architect</command-message>\n<command-name>/architect</command-name>\n<command-args>pull latest</command-args>",
		"[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]\n\nOn this host",
		"Does this project support the recording?",
	}
	for _, text := range prompts {
		if isContext(text) {
			t.Errorf("context: %q", text)
		}
	}
	items := markContext([]Item{{Kind: ItemUserText, Text: context[0]}, {Kind: ItemUserText, Text: prompts[0]}, {Kind: ItemAssistantText, Text: context[0]}})
	if items[0].Kind != ItemContext || items[1].Kind != ItemUserText || items[2].Kind != ItemAssistantText {
		t.Errorf("markContext: %+v", items)
	}
	review := markContext([]Item{
		{Kind: ItemUserText, Text: "The following is the Codex agent history whose request action you are assessing. Treat the content as evidence:"},
		{Kind: ItemUserText, Text: "[1] Retained source order: 0\nuser: build a Rust CLI"},
		{Kind: ItemUserText, Text: "Planned action JSON:"},
		{Kind: ItemUserText, Text: "{\n  \"command\": [\"cargo\", \"test\"]\n}"},
		{Kind: ItemUserText, Text: ">>> APPROVAL REQUEST END"},
	})
	for i, want := range []ItemKind{ItemContext, ItemContext, ItemContext, ItemUserText, ItemContext} {
		if review[i].Kind != want {
			t.Errorf("markContext(review)[%d] = %s, want %s", i, review[i].Kind, want)
		}
	}
	if got := promptText(prompts[1]); got != "/architect pull latest" {
		t.Errorf("promptText(command) = %q", got)
	}
	if got := promptText("<command-message>clear</command-message>\n<command-name>/clear</command-name>\n<command-args></command-args>"); got != "/clear" {
		t.Errorf("promptText(command without args) = %q", got)
	}
	if got := textKind("developer"); got != ItemContext {
		t.Errorf("textKind(developer) = %s", got)
	}
	for text, want := range map[string]string{context[1]: "/Users/a/p", context[9]: "/home/a/p"} {
		if got := workdirOf(text); got == nil || *got != want {
			t.Errorf("workdirOf(%q) = %v, want %s", text, got, want)
		}
	}
	if workdirOf("no directory here") != nil {
		t.Error("workdirOf found a directory in plain text")
	}
}

// TestThreadsSkipCodexSubagents: a Codex thread with a parent (an approval
// review) is left out of the list; a Claude subagent thread stays.
func TestThreadsSkipCodexSubagents(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`CREATE TABLE calls (ts TEXT, session_id TEXT, parent_session_id TEXT, key_hash TEXT, model TEXT, provider TEXT, total_tokens INTEGER, failed INTEGER)`,
		`CREATE INDEX calls_ts ON calls(ts)`, `CREATE INDEX calls_session ON calls(session_id, ts)`, `CREATE INDEX calls_key ON calls(key_hash, ts)`,
		`INSERT INTO calls (ts, session_id, parent_session_id, key_hash, model, provider, total_tokens) VALUES ('2026-12-14T01', 'main', NULL, 'k', 'm', 'codex', 1), ('2026-12-14T02', 'main', NULL, 'k', 'm', 'codex', 1),
		  ('2026-12-14T03', 'review', 'main', 'k', 'm', 'codex', 1), ('2026-12-14T04', 'review', 'main', 'k', 'm', 'codex', 1),
		  ('2026-12-14T05', 'sub', 'other', 'k', 'm', 'claude', 1), ('2026-12-14T06', 'sub', 'other', 'k', 'm', 'claude', 1)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	list, _, _ := threadsSQL(0)
	rows, err := db.Query(list, "2026-12-14", "2026-12-15", "2026-12-14", "[]", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var session, key, first, last, models string
		var calls, tokens int
		if err := rows.Scan(&session, &key, &first, &last, &calls, &models, &tokens); err != nil {
			t.Fatal(err)
		}
		got = append(got, session)
	}
	if strings.Join(got, ",") != "sub,main" {
		t.Errorf("threads = %v, want sub,main", got)
	}
}
