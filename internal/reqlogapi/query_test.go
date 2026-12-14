package reqlogapi

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogapi/fixture"
)

func queryJSON(t *testing.T, h http.Handler, statement string) (int, QueryResult, string) {
	t.Helper()
	code, body := do(t, h, http.MethodPost, "/v1/query", statement)
	var res QueryResult
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &res); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
	return code, res, body
}

// The guard: one SELECT over the documented names; content columns read NULL.
func TestQueryGuard(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	refused := []string{
		"SELECT * FROM blobs",
		"SELECT count(*) FROM blobs",
		"SELECT name FROM sqlite_master",
		"SELECT count(*) FROM sqlite_master",
		"SELECT * FROM cpamp.usage_events",
		"SELECT count(*) FROM cpamp.usage_events",
		"SELECT * FROM cpamp.settings",
		"DELETE FROM calls",
		"INSERT INTO calls (ts) VALUES ('x')",
		"UPDATE calls SET model = 'x'",
		"CREATE TABLE x (a)",
		"CREATE TEMP VIEW x AS SELECT 1",
		"DROP VIEW keys",
		"PRAGMA table_info(calls)",
		"ATTACH 'file:other.sqlite' AS other",
		"SELECT 1; SELECT 2",
		"SELECT 1; DELETE FROM calls",
		"SELECT 1 ; 'x'",
		"   ",
	}
	for _, s := range refused {
		code, body := do(t, h, http.MethodPost, "/v1/query", s)
		var e map[string]string
		if code != http.StatusBadRequest || json.Unmarshal([]byte(body), &e) != nil || e["error"] == "" {
			t.Errorf("%q: %d %s, want 400 with an error", s, code, body)
		}
	}
	allowed := map[string]string{
		"SELECT count(*) FROM calls":                    "",
		"SELECT count(*) FROM requests":                 "",
		"SELECT name FROM keys ORDER BY name":           "team-a",
		"SELECT count(*) FROM threads WHERE calls > 1":  "",
		"SELECT ';' AS semicolon; -- a closing comment": ";",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3) SELECT sum(i) FROM n": "6",
	}
	for s, first := range allowed {
		code, res, body := queryJSON(t, h, s)
		if code != http.StatusOK || len(res.Rows) == 0 {
			t.Errorf("%q: %d %s, want rows", s, code, body)
			continue
		}
		if first != "" && (res.Rows[0][0] == nil || *res.Rows[0][0] != first) {
			t.Errorf("%q: first value %v, want %q", s, res.Rows[0][0], first)
		}
	}
	code, res, body := queryJSON(t, h, `SELECT count(headers), count(body_head), count(body_parts), count(response), count(upstream),
		count(model) FROM requests`)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	for i, v := range res.Rows[0][:5] {
		if *v != "0" {
			t.Errorf("content column %s reads %s non-NULL values, want 0", res.Columns[i], *v)
		}
	}
	if *res.Rows[0][5] == "0" {
		t.Error("model reads NULL everywhere; the check above proves nothing")
	}
}

func TestQueryRowCaps(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	const rows600 = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 600) SELECT i FROM n"
	code, res, body := queryJSON(t, h, rows600)
	if code != http.StatusOK || len(res.Rows) != 500 || !res.Truncated {
		t.Fatalf("JSON: %d, %d rows, truncated %v (%.200s); want 500 rows, truncated", code, len(res.Rows), res.Truncated, body)
	}
	code, csvBody := do(t, h, http.MethodPost, "/v1/query?format=csv", rows600)
	lines := strings.Split(strings.TrimSuffix(csvBody, "\n"), "\n")
	if code != http.StatusOK || len(lines) != 601 || lines[0] != "i" || lines[600] != "600" {
		t.Fatalf("CSV: %d, %d lines; want a header and 600 rows", code, len(lines))
	}
}

// A query past the server's timeout returns 504, and the server goes on.
func TestQueryTimeout(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.queryTimeout = 200 * time.Millisecond
	h := srv.Handler()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/query",
		strings.NewReader("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT max(i) FROM n")).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testKey)
	w := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(w, req)
	if elapsed := time.Since(start); w.Code != http.StatusGatewayTimeout || elapsed > 3*time.Second {
		t.Fatalf("runaway query: %d after %s (%s), want 504 within 3s", w.Code, elapsed, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"error"`) {
		t.Fatalf("504 body %s has no error", w.Body.String())
	}
	if code, _, body := queryJSON(t, h, "SELECT count(*) FROM calls"); code != http.StatusOK {
		t.Fatalf("next query: %d %s", code, body)
	}
}

func TestPercentileNearestRank(t *testing.T) {
	run := func(p float64, xs ...any) float64 {
		a := newPercentile()
		for _, x := range xs {
			if err := a.Step(x, p); err != nil {
				t.Fatal(err)
			}
		}
		return a.Done()
	}
	// Nearest rank of n=5: rank = ceil(p/100 * 5).
	list := []any{int64(40), nil, float64(10), int64(50), nil, int64(20), int64(30)}
	for p, want := range map[float64]float64{0: 10, 20: 10, 21: 20, 50: 30, 60: 30, 61: 40, 95: 50, 100: 50} {
		if got := run(p, list...); got != want {
			t.Errorf("percentile(p=%v) = %v, want %v", p, got, want)
		}
	}
	if got := run(50, nil, nil); !math.IsNaN(got) {
		t.Errorf("all NULL: %v, want NaN (NULL in SQLite)", got)
	}
	if err := newPercentile().Step(int64(1), int64(101)); err == nil {
		t.Error("p = 101 accepted")
	}
	if err := newPercentile().Step("x", int64(50)); err == nil {
		t.Error("text x accepted")
	}
}

func TestPercentileInSQL(t *testing.T) {
	srv, _ := newTestServer(t)
	code, res, body := queryJSON(t, srv.Handler(), `WITH v(x) AS (VALUES (3), (NULL), (1), (2), (4))
		SELECT percentile(x, 0), percentile(x, 50), percentile(x, 100), percentile(NULL, 50) FROM v`)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	got := res.Rows[0]
	if *got[0] != "1" || *got[1] != "2" || *got[2] != "4" || got[3] != nil {
		t.Fatalf("got %s", body)
	}
}

// query sends a statement to /v1/query and returns the whole response.
func query(t *testing.T, h http.Handler, format, statement string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/query?format="+format, strings.NewReader(statement))
	req.Header.Set("Authorization", "Bearer "+testKey)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// The documented byte cap of a result, either format.
const documentedResultBytes = 8 << 20

// Small queries that ask for huge values or results are refused or cut, and
// none makes the server allocate anywhere near the 512 MB its container has.
func TestQueryMemoryBounded(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	cases := []struct {
		format, sql string
		refused     bool // else cut at the byte cap
	}{
		{"json", "SELECT zeroblob(100000000)", true},
		{"json", "SELECT hex(zeroblob(200000000))", true},
		{"json", "SELECT zeroblob(20000000) AS z FROM calls LIMIT 5", true},
		{"json", "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT percentile(x, 50) FROM c", true},
		{"json", "SELECT " + strings.Repeat("1, ", 100) + "1", true},
		{"csv", "WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM r LIMIT 200000) SELECT printf('%.*c', 2000, 'x') || x FROM r", false},
		{"json", "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500) SELECT printf('%.*c', 200000, 'x') || i FROM n", false},
	}
	for _, c := range cases {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		w := query(t, h, c.format, c.sql)
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		alloc := after.TotalAlloc - before.TotalAlloc
		name := c.sql[:min(len(c.sql), 60)]
		if c.refused {
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"error"`) {
				t.Errorf("%s: %d (%d bytes), want 400 with an error", name, w.Code, w.Body.Len())
			}
		} else if w.Code != http.StatusOK || w.Body.Len() > documentedResultBytes || w.Header().Get("X-Truncated") != "true" {
			t.Errorf("%s: %d, %d bytes, X-Truncated %q; want 200, at most %d bytes, X-Truncated true",
				name, w.Code, w.Body.Len(), w.Header().Get("X-Truncated"), documentedResultBytes)
		}
		if alloc > 128<<20 || elapsed > 10*time.Second {
			t.Errorf("%s: allocated %d MB in %s, want under 128 MB and 10s", name, alloc>>20, elapsed)
		}
	}
	code, res, body := queryJSON(t, h, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500) SELECT printf('%.*c', 200000, 'x') || i FROM n")
	if code != http.StatusOK || !res.Truncated || len(res.Rows) == 0 || len(res.Rows) >= 500 {
		t.Errorf("JSON cut by bytes: %d, %d rows, truncated %v (%.100s); want some rows, fewer than 500, truncated", code, len(res.Rows), res.Truncated, body)
	}
}

// A cut result says so in a header, CSV included; a whole one doesn't.
func TestQueryTruncatedHeader(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	rowsN := func(n int) string {
		return fmt.Sprintf("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d) SELECT i FROM n", n)
	}
	for _, c := range []struct {
		format string
		rows   int
		cut    bool
		lines  int // CSV lines with the header, or JSON rows
	}{
		{"csv", 200_000, false, 200_001},
		{"csv", 200_001, true, 200_001},
		{"json", 500, false, 500},
		{"json", 501, true, 500},
	} {
		w := query(t, h, c.format, rowsN(c.rows))
		got := w.Header().Get("X-Truncated")
		if w.Code != http.StatusOK || (got == "true") != c.cut {
			t.Errorf("%s with %d rows: %d, X-Truncated %q, want cut %v", c.format, c.rows, w.Code, got, c.cut)
		}
		if c.format == "csv" {
			if n := strings.Count(w.Body.String(), "\n"); n != c.lines {
				t.Errorf("csv with %d rows: %d lines, want %d", c.rows, n, c.lines)
			}
		}
	}
}

// Queries run on at most two connections; more wait for one.
func TestQueryConnectionsBounded(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			query(t, h, "json", "SELECT count(*) FROM calls")
		}()
	}
	wg.Wait()
	if st := srv.query.Stats(); st.MaxOpenConnections != 2 || st.OpenConnections > 2 {
		t.Fatalf("max open connections %d, open %d; want at most 2", st.MaxOpenConnections, st.OpenConnections)
	}
}

// Refusals carry a hint about their actual cause: count(*) of a grouped or
// MATERIALIZED WITH table (a plain one works), and a value over the length
// limit.
func TestQueryRefusalHints(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	if code, _, body := queryJSON(t, h, "WITH x AS (SELECT model FROM calls) SELECT count(*) FROM x"); code != http.StatusOK {
		t.Errorf("count(*) of a plain WITH table: %d %s, want 200", code, body)
	}
	for statement, want := range map[string][]string{
		"WITH x AS MATERIALIZED (SELECT model FROM calls) SELECT count(*) FROM x":               {"grouped", "MATERIALIZED", "count(<column>)"},
		"WITH x AS (SELECT model, count(*) n FROM calls GROUP BY model) SELECT count(*) FROM x": {"grouped", "MATERIALIZED", "count(<column>)"},
		"SELECT zeroblob(1000000)":                  {"256 KiB"},
		"SELECT " + strings.Repeat("1, ", 64) + "1": {"64 columns"},
	} {
		code, body := do(t, h, http.MethodPost, "/v1/query", statement)
		var e APIError
		if code != http.StatusBadRequest || json.Unmarshal([]byte(body), &e) != nil {
			t.Errorf("%s: %d %s, want 400", statement, code, body)
			continue
		}
		for _, w := range want {
			if !strings.Contains(e.Hint, w) {
				t.Errorf("%s: hint %q doesn't name %q", statement, e.Hint, w)
			}
		}
	}
}

// An alias of a keys or threads column works in GROUP BY, HAVING and ORDER BY
// when the view is joined with a main table. SQLite reports the alias's
// column read in the other table's database, main, instead of temp.
func TestQueryViewColumnAliases(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	for alias, plain := range map[string]string{
		"SELECT k.name AS kn, count(c.id) AS n FROM calls c JOIN keys k USING (key_hash) GROUP BY kn ORDER BY kn":                                              "SELECT k.name, count(c.id) FROM calls c JOIN keys k USING (key_hash) GROUP BY k.name ORDER BY k.name",
		"SELECT k.name AS kn, count(c.id) AS n FROM keys k JOIN calls c USING (key_hash) GROUP BY kn HAVING n > 0 ORDER BY kn":                                 "SELECT k.name, count(c.id) FROM keys k JOIN calls c USING (key_hash) GROUP BY k.name HAVING count(c.id) > 0 ORDER BY k.name",
		"SELECT t.models AS m, count(c.id) AS n FROM calls c JOIN threads t USING (session_id) GROUP BY m ORDER BY m":                                          "SELECT t.models, count(c.id) FROM calls c JOIN threads t USING (session_id) GROUP BY t.models ORDER BY t.models",
		"SELECT k.name AS kn, count(r.id) AS n FROM requests r JOIN calls c USING (request_id) JOIN keys k ON k.key_hash = c.key_hash GROUP BY kn ORDER BY kn": "SELECT k.name, count(r.id) FROM requests r JOIN calls c USING (request_id) JOIN keys k ON k.key_hash = c.key_hash GROUP BY k.name ORDER BY k.name",
	} {
		code, got, body := queryJSON(t, h, alias)
		if code != http.StatusOK {
			t.Errorf("%s: %d %s, want 200", alias, code, body)
			continue
		}
		_, want, _ := queryJSON(t, h, plain)
		g, _ := json.Marshal(got.Rows)
		w, _ := json.Marshal(want.Rows)
		if len(got.Rows) == 0 || string(g) != string(w) {
			t.Errorf("%s: rows %s, want %s", alias, g, w)
		}
	}
}

// A refused read names what was refused and what SQL may read, and the
// guard's other refusals keep the hint about statements and WITH tables.
func TestQueryRefusedReadHints(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	for statement, want := range map[string][]string{
		"SELECT * FROM blobs":            {"SQL can't read blobs.", "calls, requests, keys and threads", "/v1/requests/{id}/{part}"},
		"SELECT name FROM sqlite_master": {"SQL can't read sqlite_master.name", "calls, requests, keys and threads"},
		"DELETE FROM calls":              {"one SELECT", "count(<column>)"},
	} {
		code, body := do(t, h, http.MethodPost, "/v1/query", statement)
		var e APIError
		if code != http.StatusBadRequest || json.Unmarshal([]byte(body), &e) != nil {
			t.Errorf("%s: %d %s, want 400", statement, code, body)
			continue
		}
		for _, w := range want {
			if !strings.Contains(e.Hint, w) {
				t.Errorf("%s: hint %q doesn't name %q", statement, e.Hint, w)
			}
		}
	}
}

// CPAMP changes its schema while reqlog-api runs: a deferred index, a cleanup
// table, a migration. SQLite rereads the schema, CPAMP's 66-column
// usage_events included, on key_names()' next read, and every query must
// still answer. A WITH table may be wider than a result.
func TestQuerySurvivesCPAMPSchemaChange(t *testing.T) {
	saved := keyNamesMaxAge
	keyNamesMaxAge = 0
	t.Cleanup(func() { keyNamesMaxAge = saved })
	srv, dir := newFixtureServer(t)
	h := srv.Handler()
	usage, err := sql.Open("sqlite3", filepath.Join(dir, fixture.UsageFile))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = usage.Close() }()
	var columns int
	if err = usage.QueryRow("SELECT count(*) FROM pragma_table_info('usage_events')").Scan(&columns); err != nil || columns != 66 {
		t.Fatalf("fixture usage_events has %d columns (%v), want CPAMP's 66", columns, err)
	}
	wide := "WITH w AS (SELECT " + strings.Repeat("model AS m, ", 99) + "model FROM calls) SELECT count(model) FROM w"
	statements := []string{"SELECT count(*) FROM keys", "SELECT count(*) FROM calls", "SELECT count(*) FROM requests", "SELECT count(*) FROM threads", wide}
	run := func(when string) {
		var wg sync.WaitGroup
		for _, s := range statements {
			for range maxQueries { // as many as there are connections
				wg.Add(1)
				go func() {
					defer wg.Done()
					if code, _, body := queryJSON(t, h, s); code != http.StatusOK {
						t.Errorf("%s, %.40s: %d %.200s, want 200", when, s, code, body)
					}
				}()
			}
		}
		wg.Wait()
	}
	run("before CPAMP's schema change")
	for _, change := range []string{
		"CREATE TABLE usage_derived_deferred_indexes (index_name text primary key)",
		"CREATE INDEX idx_usage_events_model ON usage_events(model)",
		"ALTER TABLE usage_events ADD COLUMN later_column text",
	} {
		if _, err = usage.Exec(change); err != nil {
			t.Fatal(err)
		}
		run("after " + change[:min(len(change), 40)])
	}
}

// newFixtureServer serves a fresh fixture and returns the fixture's folder.
func newFixtureServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	if _, err := fixture.Write(fixture.Options{Dir: dir, Anchor: time.Now(), Location: time.Local}); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{BaseURL: "http://reqlog.test", RequestLogPath: filepath.Join(dir, fixture.RequestLogFile),
		UsagePath: filepath.Join(dir, fixture.UsageFile), KeysPath: writeTestKeys(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, dir
}

// SQL can't reach CPAMP's database: the query connection doesn't attach it,
// and ATTACH stays refused. A USING or NATURAL join gets past the authorizer's
// read checks, so with CPAMP attached the joins below read its settings table.
func TestQueryCantReachCPAMP(t *testing.T) {
	srv, dir := newFixtureServer(t)
	h := srv.Handler()
	for _, s := range []string{
		"SELECT * FROM cpamp.settings",
		"SELECT * FROM settings",
		"SELECT * FROM api_key_aliases",
		"SELECT key, value FROM (SELECT NULL AS key, NULL AS value WHERE 0) g FULL JOIN cpamp.settings USING (key, value)",
		"SELECT key, value FROM (SELECT NULL AS key, NULL AS value WHERE 0) g FULL JOIN settings USING (key, value)",
		"SELECT * FROM (SELECT NULL AS key, NULL AS value WHERE 0) g NATURAL FULL JOIN settings",
		"SELECT alias FROM (SELECT NULL AS alias WHERE 0) g FULL JOIN api_key_aliases USING (alias)",
		"ATTACH DATABASE 'file:" + filepath.Join(dir, fixture.UsageFile) + "?mode=ro' AS usage",
	} {
		code, body := do(t, h, http.MethodPost, "/v1/query", s)
		if code != http.StatusBadRequest || strings.Contains(body, "not readable through reqlog-api") {
			t.Errorf("%s: %d %s, want 400 without CPAMP's data", s, code, body)
		}
	}
}

// keys shows the dashboard's current names: a key renamed there shows its new
// name once key_names() reads CPAMP again.
func TestKeysFollowDashboardRenames(t *testing.T) {
	saved := keyNamesMaxAge
	keyNamesMaxAge = 0
	t.Cleanup(func() { keyNamesMaxAge = saved })
	srv, dir := newFixtureServer(t)
	h := srv.Handler()
	count := func(name string) string {
		t.Helper()
		code, res, body := queryJSON(t, h, "SELECT count(*) FROM keys WHERE name = '"+name+"'")
		if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] == nil {
			t.Fatalf("%d %s", code, body)
		}
		return *res.Rows[0][0]
	}
	if got := count(fixture.TeamA); got != "1" {
		t.Fatalf("keys named %s: %s, want 1", fixture.TeamA, got)
	}
	usage, err := sql.Open("sqlite3", filepath.Join(dir, fixture.UsageFile))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = usage.Close() }()
	if _, err = usage.Exec("UPDATE api_key_aliases SET alias = 'renamed' WHERE alias = ?", fixture.TeamA); err != nil {
		t.Fatal(err)
	}
	if a, r := count(fixture.TeamA), count("renamed"); a != "0" || r != "1" {
		t.Fatalf("after the rename: %s keys named %s and %s named renamed, want 0 and 1", a, fixture.TeamA, r)
	}
}

// When key_names() can't read CPAMP, a query over keys gets 503 with a hint
// that the statement is fine, and queries without keys still work.
func TestQueryKeysUnavailable(t *testing.T) {
	saved := keyNamesMaxAge
	keyNamesMaxAge = 0
	t.Cleanup(func() { keyNamesMaxAge = saved })
	srv, dir := newFixtureServer(t)
	h := srv.Handler()
	usage, err := sql.Open("sqlite3", filepath.Join(dir, fixture.UsageFile))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = usage.Close() }()
	if _, err = usage.Exec("ALTER TABLE api_key_aliases RENAME TO api_key_aliases_old"); err != nil {
		t.Fatal(err)
	}
	code, body := do(t, h, http.MethodPost, "/v1/query", "SELECT name FROM keys")
	var e APIError
	if code != http.StatusServiceUnavailable || json.Unmarshal([]byte(body), &e) != nil || !strings.Contains(e.Hint, "statement is fine") {
		t.Errorf("keys without CPAMP's table: %d %s, want 503 with a hint", code, body)
	}
	if code, _, body := queryJSON(t, h, "SELECT count(*) FROM calls"); code != http.StatusOK {
		t.Errorf("calls without CPAMP's table: %d %s, want 200", code, body)
	}
}
