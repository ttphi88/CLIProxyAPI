package reqlogapi

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func queryJSON(t *testing.T, h http.Handler, statement string) (int, QueryResult, string) {
	t.Helper()
	code, body := do(t, h, http.MethodPost, "/v1/query", testKey, statement)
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
		code, body := do(t, h, http.MethodPost, "/v1/query", testKey, s)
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
	code, csvBody := do(t, h, http.MethodPost, "/v1/query?format=csv", testKey, rows600)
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
