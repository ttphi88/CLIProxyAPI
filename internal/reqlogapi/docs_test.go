package reqlogapi

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/MoeForge/moego/regexp"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

// Every column of every documented table and view has a schemaDocs entry, and
// every entry names a real column.
func TestSchemaDocsMatchColumns(t *testing.T) {
	srv, _ := newTestServer(t)
	var names []string
	for _, table := range schemaDocs {
		names = append(names, table.Name)
		rows, err := srv.query.Query("SELECT * FROM " + table.Name + " LIMIT 0")
		if err != nil {
			t.Fatalf("%s: %v", table.Name, err)
		}
		real, err := rows.Columns()
		_ = rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		var documented []string
		for _, c := range table.Columns {
			documented = append(documented, c.Name)
			if strings.TrimSpace(c.Meaning) == "" {
				t.Errorf("%s.%s has no meaning", table.Name, c.Name)
			}
		}
		sort.Strings(real)
		sort.Strings(documented)
		if !slices.Equal(real, documented) {
			t.Errorf("%s: columns %v, documented %v", table.Name, real, documented)
		}
	}
	if want := []string{"calls", "threads", "keys", "requests"}; !slices.Equal(names, want) {
		t.Errorf("documented tables %v, want %v", names, want)
	}
}

func TestRenderedDocs(t *testing.T) {
	page, err := renderDocs(embeddedDocs, "http://reqlog.test/", "Test/Zone", schemaDocs)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(page)
	for _, want := range []string{"`http://reqlog.test`", "curl -sS http://reqlog.test/", "`Test/Zone`"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(doc, "{{") {
		t.Error("the page still has a template action")
	}
	for _, table := range schemaDocs {
		if !strings.Contains(doc, "### `"+table.Name+"`") {
			t.Errorf("the page has no section for %s", table.Name)
		}
		for _, c := range table.Columns {
			if !strings.Contains(doc, "| `"+c.Name+"` |") {
				t.Errorf("the page doesn't name %s.%s", table.Name, c.Name)
			}
		}
	}
}

// docsSQL returns the SQL blocks of the docs and the SQL of the heredoc examples.
func docsSQL(doc string) []string {
	var out []string
	for _, re := range []*regexp.Regexp{regexp.MustCompile("(?s)```sql\n(.*?)```"), regexp.MustCompile("(?s)<<'SQL'\n(.*?)\nSQL\n")} {
		for _, m := range re.FindAllStringSubmatch(doc, -1) {
			out = append(out, m[1])
		}
	}
	return out
}

// Every SQL block in docs.md runs on the fixture.
func TestDocsSQLRuns(t *testing.T) {
	srv, _ := newTestServer(t)
	blocks := docsSQL(embeddedDocs)
	if len(blocks) < 4 {
		t.Fatalf("found %d SQL blocks, want the chart example and 3 recipes", len(blocks))
	}
	for _, sql := range blocks {
		if _, err := runQuery(context.Background(), srv.query, sql, FormatCSV, io.Discard); err != nil {
			t.Errorf("%v\n%s", err, sql)
		}
	}
}

// Every curl path and parameter in docs.md, and every path in its endpoint
// table, exists in the router.
func TestDocsEndpointsExist(t *testing.T) {
	srv, exp := newTestServer(t)
	h := srv.Handler()
	type call struct{ method, target string }
	var calls []call
	for _, m := range regexp.MustCompile("\\{\\{\\.BaseURL\\}\\}(/[^\"`\\s]*)").FindAllStringSubmatch(embeddedDocs, -1) {
		method := http.MethodGet
		if strings.HasPrefix(m[1], "/v1/query") {
			method = http.MethodPost
		}
		calls = append(calls, call{method, m[1]})
	}
	for _, m := range regexp.MustCompile("(?m)^\\| `(GET|POST) (/[^`]*)` \\|").FindAllStringSubmatch(embeddedDocs, -1) {
		calls = append(calls, call{m[1], m[2]})
	}
	if len(calls) < 5 {
		t.Fatalf("found %d documented endpoints", len(calls))
	}
	for _, c := range calls {
		path, query, _ := strings.Cut(c.target, "?")
		path = strings.NewReplacer("{session_id}", exp.WSSession, "{id}", fmt.Sprint(exp.RequestRow), "{part}", "request").Replace(path)
		values, err := url.ParseQuery(strings.ReplaceAll(query, `\|`, "|"))
		if err != nil {
			t.Fatalf("%s: %v", c.target, err)
		}
		for k, v := range values {
			values.Set(k, strings.Split(v[0], "|")[0]) // json|csv: the first choice
		}
		target := path
		if len(values) > 0 {
			target += "?" + values.Encode()
		}
		body := ""
		if c.method == http.MethodPost {
			body = "SELECT 1"
		}
		code, resp := do(t, h, c.method, target, testKey, body)
		if code != http.StatusOK {
			t.Errorf("documented %s %s: %d %.300s", c.method, target, code, resp)
		}
	}
}

// Every /v1/ route answers 401 with a JSON error without the key and with a
// wrong one, and the key appears in no answer.
func TestV1NeedsTheKey(t *testing.T) {
	srv, exp := newTestServer(t)
	h := srv.Handler()
	targets := []struct{ method, path string }{
		{http.MethodPost, "/v1/query"},
		{http.MethodGet, "/v1/threads/" + exp.WSSession + "/turns"},
		{http.MethodGet, fmt.Sprintf("/v1/requests/%d/request", exp.RequestRow)},
		{http.MethodGet, "/v1/no-such-route"},
	}
	for _, target := range targets {
		for _, key := range []string{"", "wrong-" + testKey} {
			code, body := do(t, h, target.method, target.path, key, "SELECT 1")
			if code != http.StatusUnauthorized || !strings.HasPrefix(body, `{"error":"`) {
				t.Errorf("%s %s with key %q: %d %s, want 401 with an error", target.method, target.path, key, code, body)
			}
			if strings.Contains(body, testKey) {
				t.Errorf("%s %s: the answer contains the key", target.method, target.path)
			}
		}
	}
	if code, _ := do(t, h, http.MethodGet, "/", "", ""); code != http.StatusOK {
		t.Errorf("GET / without a key: %d, want 200", code)
	}
	if s := fmt.Sprintf("%v %+v %#v", srv.key, Config{Key: srv.key}, srv.key); strings.Contains(s, testKey) {
		t.Errorf("formatting the key prints it: %s", s)
	}
}

// Every strftime time bound in docs.md and the error hints has the
// fixed-width form of calls.ts, so a bound keeps the calls of its own second.
// Without milliseconds, "06:55:00Z" sorts after "06:55:00.004Z".
func TestTimeBoundsMatchCallTS(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	text := embeddedDocs + "\n" + deadlineHint + "\n" + sqlErrorHint
	bounds := regexp.MustCompile(`strftime\('([^']*%H[^']*)'`).FindAllStringSubmatch(text, -1)
	if len(bounds) < 6 {
		t.Fatalf("found %d strftime time bounds, want the 4 in docs.md and the 2 hints", len(bounds))
	}
	const call = "2026-12-09T06:55:00.004Z"
	for _, m := range bounds {
		var bound string
		if err := db.QueryRow("SELECT strftime(?, '2026-12-09 06:55:00')", m[1]).Scan(&bound); err != nil {
			t.Fatal(err)
		}
		if len(bound) != len(reqlogdb.CallTimeLayout) || bound > call {
			t.Errorf("strftime('%s') gives %q: a call at %s, in the bound's own second, sorts before it", m[1], bound, call)
		}
	}
}
