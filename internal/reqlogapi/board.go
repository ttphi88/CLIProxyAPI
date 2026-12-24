package reqlogapi

// The Board endpoints: threads with previews, keys, and a thread's prompts and
// replies, for the Company AI Usage page on pm.manifera.com. Each statement
// here is pinned to an index with INDEXED BY, so SQLite fails it instead of
// scanning a table if the index is ever gone; TestBoardPlansUseIndexes checks
// the plans.

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	log "github.com/sirupsen/logrus"
)

// Bounds of the Board endpoints.
const (
	defaultThreadLimit  = 25
	maxThreadLimit      = 100
	maxThreadKeys       = 50
	defaultMessageTurns = 100
	maxMessageTurns     = 200
	previewChars        = 360
	previewTurns        = 3 // turns read from each end of a thread for its previews
	defaultKeysSince    = 90 * 24 * time.Hour
)

var (
	keyHashRE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	sessionIDRE = regexp.MustCompile(`^[0-9A-Za-z._:-]{1,128}$`)
)

// threadsSQL returns the list, count and title-candidate statements of
// GET /v1/threads for nKeys keys (0: every key). Their arguments are the keys,
// From and To (the index range), From again (the thread starts in the range),
// a JSON array of session ids to leave out, then for the list LIMIT and
// OFFSET. Codex subagent threads are left out: approval reviews (subagent
// "guardian") and memory consolidation, which Codex starts on its own; the
// subagent kind is only in the request headers. candidates lists the threads
// short enough to be a title thread (2 or 3 answered calls seen); their
// content decides. Failed calls don't count, because CPA logs one for each
// account it tries before the one that answers.
func threadsSQL(nKeys int) (list, count, candidates string) {
	src := "calls INDEXED BY calls_ts WHERE ts >= ? AND ts < ?"
	if nKeys > 0 {
		src = "calls INDEXED BY calls_key WHERE key_hash IN (?" + strings.Repeat(",?", nKeys-1) + ") AND ts >= ? AND ts < ?"
	}
	with := `WITH s AS (SELECT DISTINCT session_id FROM ` + src + ` AND session_id IS NOT NULL),
t AS (SELECT c.session_id, min(c.key_hash) AS key_hash, min(c.ts) AS first_ts, max(c.ts) AS last_ts,
  count(*) AS calls, sum(coalesce(c.failed, 0) = 0) AS answered, group_concat(DISTINCT c.model) AS models, coalesce(sum(c.total_tokens), 0) AS total_tokens
  FROM s CROSS JOIN calls c INDEXED BY calls_session ON c.session_id = s.session_id
  GROUP BY c.session_id HAVING count(*) > 1 AND min(c.ts) >= ?
    AND count(CASE WHEN c.parent_session_id IS NOT NULL AND c.provider = 'codex' THEN 1 END) = 0
    AND c.session_id NOT IN (SELECT value FROM json_each(?)))
`
	list = with + `SELECT session_id, key_hash, first_ts, last_ts, calls, models, total_tokens FROM t
ORDER BY first_ts DESC, session_id LIMIT ? OFFSET ?`
	count = with + `SELECT count(*) FROM t`
	candidates = with + `SELECT session_id FROM t WHERE answered <= 3`
	return list, count, candidates
}

// titlePrompts start the prompts of title requests that a client sends as their
// own thread, which is not a conversation.
var titlePrompts = []string{
	"Generate a title that will help the user recognize this T3 Code thread", // T3 Code's textGenerationPrompts.ts
	"Regenerate the title for an existing T3 Code thread",                    // the same file
	"You are coming up with a succinct title",                                // another client, not identified
}

// titleSessions returns the candidates whose first real turn is a title
// prompt, as a JSON array. Claude Code sends its own title side request
// at the same time, so side requests are skipped. A thread's first real turn
// never changes, so each verdict is cached; a turn not yet in the request log
// gives none.
func (s *Server) titleSessions(ctx context.Context, candidates string, args []any) (string, error) {
	rows, err := s.store.DB().QueryContext(ctx, candidates, args...)
	if err != nil {
		return "", err
	}
	var sessions []SessionID
	for rows.Next() {
		var id SessionID
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return "", err
		}
		sessions = append(sessions, id)
	}
	_ = rows.Close()
	if err = rows.Err(); err != nil {
		return "", err
	}
	titles := []SessionID{}
	for _, id := range sessions {
		title, known := s.titleThreads.Load(id)
		if !known {
			head, errTurns := s.turns(ctx, TurnsRequest{Session: id, From: 1, Limit: maxLookBack, ItemChars: previewChars})
			if errTurns != nil {
				return "", errTurns
			}
			first := slices.IndexFunc(head.Turns, func(t Turn) bool { return !t.Side && len(t.NewInput) > 0 })
			if first < 0 {
				continue
			}
			title = slices.ContainsFunc(head.Turns[first].NewInput, isTitlePrompt)
			s.titleThreads.Store(id, title)
		}
		if title.(bool) {
			titles = append(titles, id)
		}
	}
	out, err := json.Marshal(titles)
	return string(out), err
}

func isTitlePrompt(it Item) bool {
	return it.Kind == ItemUserText && slices.ContainsFunc(titlePrompts, func(p string) bool {
		return strings.HasPrefix(promptText(it.Text), p)
	})
}

// threadKeySQL is the key of a thread's first call.
const threadKeySQL = `SELECT coalesce(key_hash, '') FROM calls INDEXED BY calls_session WHERE session_id = ? ORDER BY ts LIMIT 1`

// keysSQL is GET /v1/keys: the keys with a call since ?.
const keysSQL = `SELECT key_hash, max(ts) FROM calls INDEXED BY calls_ts WHERE ts >= ? AND key_hash IS NOT NULL GROUP BY key_hash`

func callTime(t time.Time) string { return t.UTC().Format(reqlogdb.CallTimeLayout) }

func badRequest(c *gin.Context, msg, hint string) {
	abort(c, http.StatusBadRequest, APIError{Error: msg, Hint: hint})
}

func timeParam(c *gin.Context, name string, fallback *time.Time) (time.Time, bool) {
	raw, set := c.GetQuery(name)
	if !set && fallback != nil {
		return *fallback, true
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		badRequest(c, fmt.Sprintf("%s=%q is not an RFC 3339 time", name, raw), "Use a time such as 2026-12-07T00:00:00Z.")
		return time.Time{}, false
	}
	return t, true
}

func (s *Server) handleThreads(c *gin.Context) {
	var req ThreadsRequest
	var ok bool
	if req.From, ok = timeParam(c, "from", nil); !ok {
		return
	}
	if req.To, ok = timeParam(c, "to", nil); !ok {
		return
	}
	if !req.From.Before(req.To) {
		badRequest(c, "from is not before to", "")
		return
	}
	keys := c.QueryArray("key")
	if len(keys) > maxThreadKeys {
		badRequest(c, fmt.Sprintf("%d keys; at most %d", len(keys), maxThreadKeys), "")
		return
	}
	for _, k := range keys {
		if !keyHashRE.MatchString(k) {
			badRequest(c, fmt.Sprintf("key=%q is not a key hash", k), "A key hash is 64 lowercase hex characters, as calls.key_hash holds it.")
			return
		}
		req.Keys = append(req.Keys, KeyHash(k))
	}
	if req.Limit, ok = intParam(c, "limit", defaultThreadLimit, 1, maxThreadLimit); !ok {
		return
	}
	if req.Offset, ok = intParam(c, "offset", 0, 0, 1<<30); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), s.queryTimeout)
	defer cancel()
	page, err := s.threads(ctx, req)
	if err != nil {
		s.failBefore(c, ctx, err)
		return
	}
	writeJSON(c, page)
}

func (s *Server) threads(ctx context.Context, req ThreadsRequest) (ThreadsPage, error) {
	list, count, candidates := threadsSQL(len(req.Keys))
	args := make([]any, 0, len(req.Keys)+6)
	for _, k := range req.Keys {
		args = append(args, string(k))
	}
	args = append(args, callTime(req.From), callTime(req.To), callTime(req.From))
	titles, err := s.titleSessions(ctx, candidates, append(args, "[]"))
	if err != nil {
		return ThreadsPage{}, err
	}
	args = append(args, titles)
	page := ThreadsPage{Threads: []ThreadRow{}}
	if err := s.store.DB().QueryRowContext(ctx, count, args...).Scan(&page.Total); err != nil {
		return ThreadsPage{}, err
	}
	rows, err := s.store.DB().QueryContext(ctx, list, append(args, req.Limit, req.Offset)...)
	if err != nil {
		return ThreadsPage{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r ThreadRow
		var key sql.NullString
		var first, last, models string
		if err = rows.Scan(&r.Session, &key, &first, &last, &r.Calls, &models, &r.TotalTokens); err != nil {
			return ThreadsPage{}, err
		}
		r.Key = KeyHash(key.String)
		if r.FirstTS, err = time.Parse(time.RFC3339Nano, first); err != nil {
			return ThreadsPage{}, err
		}
		if r.LastTS, err = time.Parse(time.RFC3339Nano, last); err != nil {
			return ThreadsPage{}, err
		}
		r.Models = []string{}
		if models != "" {
			r.Models = strings.Split(models, ",")
		}
		page.Threads = append(page.Threads, r)
	}
	if err = rows.Err(); err != nil {
		return ThreadsPage{}, err
	}
	_ = rows.Close()
	names := s.keyNameMap()
	for i := range page.Threads {
		r := &page.Threads[i]
		if n, ok := names[string(r.Key)]; ok {
			r.KeyName = &n
		}
		if err = s.preview(ctx, r); err != nil {
			return ThreadsPage{}, err
		}
	}
	return page, nil
}

// keyNameMap is the dashboard's key names. When CPAMP can't be read, keys
// show without names rather than failing the page.
func (s *Server) keyNameMap() map[string]string {
	raw, err := s.names.get()
	names := map[string]string{}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &names)
	}
	if err != nil {
		log.Warnf("reqlog-api: key names: %v", err)
	}
	return names
}

// preview fills a thread's first prompt and working directory from its first
// turns, and its last reply from its last turns. Side requests are skipped.
func (s *Server) preview(ctx context.Context, r *ThreadRow) error {
	head, err := s.turns(ctx, TurnsRequest{Session: r.Session, From: 1, Limit: previewTurns, ItemChars: 4000})
	if err != nil {
		return err
	}
	for _, t := range head.Turns {
		if t.Side {
			continue
		}
		for _, it := range t.NewInput {
			if r.Workdir == nil && it.Kind == ItemContext {
				r.Workdir = workdirOf(it.Text)
			}
			if r.FirstPrompt == nil && it.Kind == ItemUserText {
				if text := promptText(it.Text); text != "" {
					r.FirstPrompt = cutText(text, previewChars)
				}
			}
		}
	}
	tail := head
	if from := max(head.Total-previewTurns+1, 1); from > 1 {
		if tail, err = s.turns(ctx, TurnsRequest{Session: r.Session, From: from, Limit: previewTurns, ItemChars: previewChars}); err != nil {
			return err
		}
	}
	for _, t := range tail.Turns {
		if t.Side {
			continue
		}
		for _, it := range t.Output {
			if it.Kind == ItemAssistantText && strings.TrimSpace(it.Text) != "" {
				r.LastReply = cutText(strings.TrimSpace(it.Text), previewChars)
			}
		}
	}
	return nil
}

func cutText(s string, n int) *string {
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n])
	}
	return &s
}

func (s *Server) handleKeys(c *gin.Context) {
	fallback := time.Now().Add(-defaultKeysSince)
	since, ok := timeParam(c, "since", &fallback)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), s.queryTimeout)
	defer cancel()
	keys, err := s.keyRows(ctx, since)
	if err != nil {
		s.failBefore(c, ctx, err)
		return
	}
	writeJSON(c, keys)
}

// keyRows lists every key with a call since since, and every named key, sorted
// by key hash.
func (s *Server) keyRows(ctx context.Context, since time.Time) ([]KeyRow, error) {
	rows, err := s.store.DB().QueryContext(ctx, keysSQL, callTime(since))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byKey := map[string]*KeyRow{}
	for rows.Next() {
		var key, last string
		if err = rows.Scan(&key, &last); err != nil {
			return nil, err
		}
		t, errTime := time.Parse(time.RFC3339Nano, last)
		if errTime != nil {
			return nil, errTime
		}
		byKey[key] = &KeyRow{Key: KeyHash(key), LastTS: &t}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for key, name := range s.keyNameMap() {
		if byKey[key] == nil {
			byKey[key] = &KeyRow{Key: KeyHash(key)}
		}
		byKey[key].Name = &name
	}
	out := make([]KeyRow, 0, len(byKey))
	for _, k := range byKey {
		out = append(out, *k)
	}
	slices.SortFunc(out, func(a, b KeyRow) int { return strings.Compare(string(a.Key), string(b.Key)) })
	return out, nil
}

func (s *Server) handleMessages(c *gin.Context) {
	req := MessagesRequest{Session: SessionID(c.Param("session_id"))}
	if !sessionIDRE.MatchString(string(req.Session)) {
		badRequest(c, fmt.Sprintf("%q is not a session id", req.Session), "")
		return
	}
	var ok bool
	if req.From, ok = intParam(c, "from", 1, 1, 1<<30); !ok {
		return
	}
	if req.Limit, ok = intParam(c, "limit", defaultMessageTurns, 1, maxMessageTurns); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), s.queryTimeout)
	defer cancel()
	page, err := s.messages(ctx, req)
	if err != nil {
		s.failBefore(c, ctx, err)
		return
	}
	writeJSON(c, page)
}

// messages reads a page of turns and keeps only the person's prompts (user
// text of each turn's new input) and the assistant's text replies (its
// output). New input echoes the last real turn's output, so the two never
// repeat each other. Side requests are skipped.
func (s *Server) messages(ctx context.Context, req MessagesRequest) (MessagesPage, error) {
	turns, err := s.turns(ctx, TurnsRequest{Session: req.Session, From: req.From, Limit: req.Limit, ItemChars: math.MaxInt32})
	if err != nil {
		return MessagesPage{}, err
	}
	page := MessagesPage{Session: req.Session, Messages: []Message{}, TotalTurns: turns.Total, Next: turns.Next}
	if err = s.store.DB().QueryRowContext(ctx, threadKeySQL, string(req.Session)).Scan(&page.Key); err != nil {
		return MessagesPage{}, err
	}
	for _, t := range turns.Turns {
		if t.Side {
			continue
		}
		for _, it := range t.NewInput {
			if it.Kind != ItemUserText {
				continue
			}
			if text := promptText(it.Text); text != "" {
				page.Messages = append(page.Messages, Message{Turn: t.N, Role: RoleUser, Time: t.Time, Text: text})
			}
		}
		for _, it := range t.Output {
			if text := strings.TrimSpace(it.Text); it.Kind == ItemAssistantText && text != "" {
				page.Messages = append(page.Messages, Message{Turn: t.N, Role: RoleAssistant, Time: t.Time, Model: t.Model, Text: text})
			}
		}
	}
	return page, nil
}
