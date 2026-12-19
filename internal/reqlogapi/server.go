package reqlogapi

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	sqlite3 "github.com/mattn/go-sqlite3"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	log "github.com/sirupsen/logrus"
)

// Config is read once at startup from the environment.
//
// Every /v1/ request needs a caller's key from KeysPath. Publish the API only
// on 127.0.0.1 and in front of access control too, such as a Tailscale
// Service whose grant names the allowed users and hosts.
type Config struct {
	Listen         string // REQLOG_API_LISTEN, default "127.0.0.1:8319"; a container sets ":8319"
	BaseURL        string // REQLOG_API_BASE_URL: the URL agents use, shown in the docs
	RequestLogPath string // REQLOG_API_REQUEST_LOG
	UsagePath      string // REQLOG_API_USAGE_DB: CPAMP's usage.sqlite, for key names
	DocsPath       string // REQLOG_API_DOCS: a docs template for doc evals; empty for the embedded page
	KeysPath       string // REQLOG_API_KEYS_FILE: the callers' key hashes, see CallerKeys
}

// ConfigFromEnv reads Config and fails with the variable's name when one is
// missing. It also fails while REQLOG_API_KEY_FILE is set: that variable held
// CPA's management key, which the API no longer accepts.
func ConfigFromEnv() (Config, error) {
	if os.Getenv("REQLOG_API_KEY_FILE") != "" {
		return Config{}, errors.New("REQLOG_API_KEY_FILE is set, but reqlog-api no longer reads it: list each caller's key hash in REQLOG_API_KEYS_FILE, then remove the variable")
	}
	cfg := Config{
		Listen:         envOr("REQLOG_API_LISTEN", "127.0.0.1:8319"),
		BaseURL:        strings.TrimSpace(os.Getenv("REQLOG_API_BASE_URL")),
		RequestLogPath: strings.TrimSpace(os.Getenv("REQLOG_API_REQUEST_LOG")),
		UsagePath:      strings.TrimSpace(os.Getenv("REQLOG_API_USAGE_DB")),
		DocsPath:       strings.TrimSpace(os.Getenv("REQLOG_API_DOCS")),
		KeysPath:       strings.TrimSpace(os.Getenv("REQLOG_API_KEYS_FILE")),
	}
	for name, v := range map[string]string{"REQLOG_API_REQUEST_LOG": cfg.RequestLogPath, "REQLOG_API_USAGE_DB": cfg.UsagePath, "REQLOG_API_KEYS_FILE": cfg.KeysPath} {
		if v == "" {
			return Config{}, fmt.Errorf("%s is not set", name)
		}
	}
	if cfg.BaseURL == "" {
		_, port, _ := strings.Cut(cfg.Listen, ":")
		cfg.BaseURL = "http://localhost:" + port
	}
	return cfg, nil
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

// Server holds the read-only handles. It keeps them open for its whole life,
// which also keeps both databases' WAL files present while CPA or CPAMP
// restarts.
type Server struct {
	store        *reqlogdb.Store // decoded parts and rows
	names        *keyNames       // CPAMP's key names, for the keys view
	query        *sql.DB         // agent SQL, through openQueryDB
	docs         []byte          // rendered once at startup
	keys         CallerKeys
	queryTimeout time.Duration
	titleThreads sync.Map // SessionID -> bool: whether the thread is a T3 Code title thread
}

// New reads the callers' keys, opens both databases read-only and renders the
// docs.
func New(cfg Config) (*Server, error) {
	keys, err := LoadCallerKeys(cfg.KeysPath)
	if err != nil {
		return nil, err
	}
	tmpl := embeddedDocs
	if cfg.DocsPath != "" {
		data, err := os.ReadFile(cfg.DocsPath)
		if err != nil {
			return nil, fmt.Errorf("REQLOG_API_DOCS: %w", err)
		}
		tmpl = string(data)
	}
	docs, err := renderDocs(tmpl, cfg.BaseURL, zoneName(), schemaDocs)
	if err != nil {
		return nil, err
	}
	store, err := reqlogdb.OpenReadOnly(cfg.RequestLogPath)
	if err != nil {
		return nil, err
	}
	names, err := openKeyNames(cfg.UsagePath)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	query, err := openQueryDB(cfg.RequestLogPath, names)
	if err != nil {
		_ = names.Close()
		_ = store.Close()
		return nil, err
	}
	return &Server{store: store, names: names, query: query, docs: docs, keys: keys, queryTimeout: queryTimeout}, nil
}

// zoneName is the server's time zone for the docs: TZ, or the zone's
// abbreviation and offset when TZ isn't set.
func zoneName() string {
	if tz := strings.TrimSpace(os.Getenv("TZ")); tz != "" {
		return tz
	}
	return time.Now().Format("MST (UTC-07:00)")
}

// Close closes both databases.
func (s *Server) Close() error {
	return errors.Join(s.query.Close(), s.names.Close(), s.store.Close())
}

// routes are the /v1/ endpoints with the query parameters each one takes; any
// other parameter is refused.
var routes = []struct {
	method, path string
	params       []string
	handle       func(*Server, *gin.Context)
}{
	{http.MethodPost, "/v1/query", []string{"format"}, (*Server).handleQuery},
	{http.MethodGet, "/v1/threads/:session_id/turns", []string{"from", "limit", "item_chars"}, (*Server).handleTurns},
	{http.MethodGet, "/v1/requests/:id/:part", nil, (*Server).handleRequestPart},
	{http.MethodGet, "/v1/threads", []string{"from", "to", "key", "limit", "offset"}, (*Server).handleThreads},
	{http.MethodGet, "/v1/keys", []string{"since"}, (*Server).handleKeys},
	{http.MethodGet, "/v1/threads/:session_id/messages", []string{"from", "limit"}, (*Server).handleMessages},
}

// Handler routes:
//
//	GET  /                                   docs
//	POST /v1/query                           runQuery
//	GET  /v1/threads/{session_id}/turns      turns
//	GET  /v1/requests/{id}/{part}            a decoded part, whole
//	GET  /v1/threads                         threads with previews (Board)
//	GET  /v1/keys                            keys with names and last use (Board)
//	GET  /v1/threads/{session_id}/messages   prompts and replies only (Board)
//
// Every /v1/ route needs a caller's key; GET / doesn't.
func (s *Server) Handler() http.Handler {
	gin.SetMode(gin.ReleaseMode)
	api := gin.New()
	api.Use(gin.CustomRecovery(func(c *gin.Context, err any) {
		log.Errorf("reqlog-api: %s %s panicked: %v", c.Request.Method, c.Request.URL.Path, err)
		abort(c, http.StatusInternalServerError, APIError{Error: "internal error"})
	}))
	for _, r := range routes {
		api.Handle(r.method, r.path, allowParams(r.params), func(c *gin.Context) { r.handle(s, c) })
	}
	api.NoRoute(func(c *gin.Context) {
		abort(c, http.StatusNotFound, APIError{Error: "no such endpoint: " + c.Request.Method + " " + c.Request.URL.Path, Hint: "The endpoints are listed at GET /."})
	})
	mux := http.NewServeMux()
	mux.Handle("/v1/", requireKey(s.keys, api))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			writeError(w, http.StatusNotFound, APIError{Error: "no such endpoint: " + r.Method + " " + r.URL.Path, Hint: "The endpoints are listed at GET /."})
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write(s.docs)
	})
	return mux
}

func allowParams(names []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		for name := range c.Request.URL.Query() {
			if !slices.Contains(names, name) {
				hint := "This endpoint takes no query parameters."
				if len(names) > 0 {
					hint = "This endpoint takes: " + strings.Join(names, ", ") + "."
				}
				abort(c, http.StatusBadRequest, APIError{Error: "unknown parameter " + name, Hint: hint})
				return
			}
		}
	}
}

func (s *Server) handleQuery(c *gin.Context) {
	f := QueryFormat(c.DefaultQuery("format", string(FormatJSON)))
	if f != FormatJSON && f != FormatCSV {
		abort(c, http.StatusBadRequest, APIError{Error: "unknown format " + string(f), Hint: "Use format=json or format=csv."})
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxSQLBytes+1))
	if err != nil {
		abort(c, http.StatusBadRequest, APIError{Error: "read the body: " + err.Error()})
		return
	}
	if len(body) > maxSQLBytes {
		abort(c, http.StatusBadRequest, APIError{Error: "the statement is longer than 64 KiB"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), s.queryTimeout)
	defer cancel()
	var out bytes.Buffer
	truncated, err := runQuery(ctx, s.query, string(body), f, &out)
	if err != nil {
		s.queryFailed(c, ctx, err)
		return
	}
	contentType := "application/json"
	if f == FormatCSV {
		contentType = "text/csv; charset=utf-8"
	}
	if truncated {
		c.Header("X-Truncated", "true")
	}
	c.Data(http.StatusOK, contentType, out.Bytes())
}

// Hints for failed queries. TestTimeBoundsMatchCallTS checks the strftime
// formats in deadlineHint and sqlErrorHint with the ones in docs.md.
const (
	deadlineHint  = "Narrow it with a time range on ts, such as ts >= strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-7 days'), and aggregate with GROUP BY."
	sqlErrorHint  = "See the schema at GET /. Compare times with strftime('%Y-%m-%dT%H:%M:%fZ', ...), not datetime()."
	statementHint = "Only one SELECT over calls, threads, keys and requests is allowed; see GET /. count(*) of a grouped, recursive or MATERIALIZED WITH table is refused too (a plain one works): use count(<column>) instead, such as count(model)."
)

// refusalHint explains a refusal by the authorizer. SQLite names a refused
// read "access to <table>.<column> is prohibited"; a refused statement, or
// count(*) of a WITH table, is only "not authorized".
func refusalHint(msg string) string {
	name, hasPrefix := strings.CutPrefix(msg, "access to ")
	name, hasSuffix := strings.CutSuffix(name, " is prohibited")
	if !hasPrefix || !hasSuffix {
		return statementHint
	}
	return fmt.Sprintf("SQL can't read %s. It can read calls, requests, keys and threads, as GET / describes. Read request content with the turns endpoint or /v1/requests/{id}/{part}.", name)
}

// queryFailed answers a failed query: 504 past the deadline, 503 when
// key_names() can't read CPAMP, 400 for SQL that SQLite or the guard refused,
// 500 otherwise.
func (s *Server) queryFailed(c *gin.Context, ctx context.Context, err error) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		abort(c, http.StatusGatewayTimeout, APIError{
			Error: fmt.Sprintf("the query ran longer than %s and was stopped", s.queryTimeout),
			Hint:  deadlineHint,
		})
		return
	}
	var sqlErr sqlite3.Error
	switch {
	case errors.Is(err, errNotOneStatement):
		abort(c, http.StatusBadRequest, APIError{Error: err.Error(), Hint: "Send one SELECT statement as the body."})
	case strings.Contains(err.Error(), keyNamesFailed):
		log.Errorf("reqlog-api: %v", err)
		abort(c, http.StatusServiceUnavailable, APIError{Error: err.Error(),
			Hint: "The key names can't be read right now, and the statement is fine. Retry in a minute, or query without the keys view."})
	case errors.Is(err, errTooManyColumns):
		abort(c, http.StatusBadRequest, APIError{Error: err.Error(), Hint: "A result is limited to 64 columns. Select the columns you need instead of *, or split the query."})
	case errors.As(err, &sqlErr):
		hint := sqlErrorHint
		switch sqlErr.Code {
		case sqlite3.ErrAuth:
			hint = refusalHint(err.Error())
		case sqlite3.ErrTooBig:
			hint = "A string or blob in a query is limited to 256 KiB. Aggregate in SQL, or read content with the turns endpoint or /v1/requests/{id}/{part}."
		}
		abort(c, http.StatusBadRequest, APIError{Error: err.Error(), Hint: hint})
	default:
		log.Errorf("reqlog-api: query failed: %v", err)
		abort(c, http.StatusInternalServerError, APIError{Error: err.Error()})
	}
}

func (s *Server) handleTurns(c *gin.Context) {
	req := TurnsRequest{Session: SessionID(c.Param("session_id"))}
	var ok bool
	if req.From, ok = intParam(c, "from", 1, 1, 1<<30); !ok {
		return
	}
	if req.Limit, ok = intParam(c, "limit", defaultTurnLimit, 1, maxTurnLimit); !ok {
		return
	}
	if req.ItemChars, ok = intParam(c, "item_chars", defaultItemChars, 1, maxItemChars); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), s.queryTimeout)
	defer cancel()
	page, err := s.turns(ctx, req)
	if err != nil {
		s.failBefore(c, ctx, err)
		return
	}
	writeJSON(c, page)
}

func intParam(c *gin.Context, name string, fallback, lo, hi int) (int, bool) {
	raw, set := c.GetQuery(name)
	if !set {
		return fallback, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		abort(c, http.StatusBadRequest, APIError{Error: fmt.Sprintf("%s=%q is not a number from %d to %d", name, raw, lo, hi)})
		return 0, false
	}
	return n, true
}

func (s *Server) handleRequestPart(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		abort(c, http.StatusBadRequest, APIError{Error: "id " + c.Param("id") + " is not a number", Hint: "Use requests.id."})
		return
	}
	part := Part(c.Param("part"))
	if !slices.Contains([]Part{PartRequest, PartResponse, PartUpstream, PartHeaders}, part) {
		abort(c, http.StatusBadRequest, APIError{Error: "unknown part " + string(part), Hint: "The parts are request, response, upstream and headers."})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), s.queryTimeout)
	defer cancel()
	var data []byte
	if part == PartRequest {
		data, err = s.store.Body(ctx, id)
	} else {
		data, err = s.store.Content(ctx, id, string(part)) // the other parts are the columns of the same name
	}
	if errors.Is(err, sql.ErrNoRows) {
		abort(c, http.StatusNotFound, APIError{Error: fmt.Sprintf("no request row %d", id)})
		return
	}
	if err != nil {
		s.failBefore(c, ctx, err)
		return
	}
	if len(data) == 0 {
		abort(c, http.StatusNotFound, APIError{Error: fmt.Sprintf("request row %d has no %s part", id, part),
			Hint: "upstream is stored only for failed requests."})
		return
	}
	c.Data(http.StatusOK, "application/octet-stream", data)
}

// httpError is a failure with the status and body the client gets.
type httpError struct {
	status int
	body   APIError
}

func (e *httpError) Error() string { return e.body.Error }

// failBefore answers err like fail, or 504 when ctx passed its deadline.
func (s *Server) failBefore(c *gin.Context, ctx context.Context, err error) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		abort(c, http.StatusGatewayTimeout, APIError{
			Error: fmt.Sprintf("the request ran longer than %s and was stopped", s.queryTimeout),
			Hint:  "For turns, ask for fewer with limit.",
		})
		return
	}
	s.fail(c, err)
}

func (s *Server) fail(c *gin.Context, err error) {
	var he *httpError
	if errors.As(err, &he) {
		abort(c, he.status, he.body)
		return
	}
	log.Errorf("reqlog-api: %s %s: %v", c.Request.Method, c.Request.URL.Path, err)
	abort(c, http.StatusInternalServerError, APIError{Error: err.Error()})
}

func abort(c *gin.Context, status int, body APIError) {
	c.Abort()
	writeError(c.Writer, status, body)
}

func writeJSON(c *gin.Context, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		abort(c, http.StatusInternalServerError, APIError{Error: err.Error()})
		return
	}
	c.Data(http.StatusOK, "application/json", data)
}

func writeError(w http.ResponseWriter, status int, body APIError) {
	data, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
