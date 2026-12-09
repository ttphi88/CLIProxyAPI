package reqlogapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	sqlite3 "github.com/mattn/go-sqlite3"
)

// Limits of /v1/query. CSV is meant for a file, so it allows far more rows.
const (
	maxSQLBytes  = 64 << 10
	maxJSONRows  = 500
	maxCSVRows   = 200_000
	queryTimeout = 20 * time.Second
)

// sqliteRecursive is SQLITE_RECURSIVE, which the driver doesn't export: the
// authorizer's code for a WITH RECURSIVE query.
const sqliteRecursive = 33

// publicViews are created as TEMP views on every connection. They are part of
// the documented schema; the tables they read belong to CPA and CPAMP.
const publicViews = `
CREATE TEMP VIEW keys AS
  SELECT api_key_hash AS key_hash, alias AS name FROM cpamp.api_key_aliases;
CREATE TEMP VIEW threads AS
  SELECT session_id, max(parent_session_id) AS parent_session_id, min(key_hash) AS key_hash,
         min(ts) AS first_ts, max(ts) AS last_ts, count(*) AS calls,
         group_concat(DISTINCT model) AS models,
         sum(input_tokens) AS input_tokens, sum(output_tokens) AS output_tokens,
         sum(total_tokens) AS total_tokens, sum(latency_ms) AS model_ms,
         sum(failed) AS failed_calls
  FROM calls WHERE session_id IS NOT NULL GROUP BY session_id;
`

// hiddenColumns read as NULL in SQL: compressed content, served decoded by
// /v1/requests/{id}/{part} instead.
var hiddenColumns = map[string]bool{"headers": true, "body_head": true, "body_parts": true, "response": true, "upstream": true}

// readableTables are the tables and views SQL may read, with their database.
var readableTables = map[string]string{
	"calls": "main", "requests": "main", "api_key_aliases": "cpamp", "keys": "temp", "threads": "temp",
}

var queryDrivers atomic.Int64

// openQueryDB opens requests.sqlite read-only for SQL from agents. Each
// connection attaches CPAMP's usage.sqlite read-only as "cpamp", creates
// publicViews, registers percentile(x, p), turns on query_only, and then
// installs authorize. It runs no statement on either database file.
func openQueryDB(requestLogPath, usagePath string) (*sql.DB, error) {
	name := fmt.Sprintf("sqlite3-reqlogapi-%d", queryDrivers.Add(1))
	sql.Register(name, &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
		if _, err := c.Exec("ATTACH DATABASE ? AS cpamp", []driver.Value{"file:" + usagePath + "?mode=ro"}); err != nil {
			return fmt.Errorf("attach usage database %s read-only: %w", usagePath, err)
		}
		if _, err := c.Exec(publicViews+"PRAGMA query_only = 1;", nil); err != nil {
			return fmt.Errorf("create the public views: %w", err)
		}
		if err := c.RegisterAggregator("percentile", newPercentile, true); err != nil {
			return err
		}
		c.RegisterAuthorizer(authorize)
		return nil
	}})
	db, err := sql.Open(name, "file:"+requestLogPath+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	if err = db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open request log %s for queries: %w", requestLogPath, err)
	}
	return db, nil
}

// authorize is the SQLite authorizer: SELECT, functions and recursive queries
// pass, reads of requests' hidden columns return NULL, reads of
// readableTables pass, and everything else is denied: blobs, the schema
// tables, other CPAMP tables, writes, ATTACH and PRAGMA.
// The driver passes the database name as the fourth argument and leaves out
// the view or trigger name.
func authorize(op int, table, column, database string) int {
	switch op {
	case sqlite3.SQLITE_SELECT, sqlite3.SQLITE_FUNCTION, sqliteRecursive:
		return sqlite3.SQLITE_OK
	case sqlite3.SQLITE_READ:
		want, listed := readableTables[table]
		wholeTable := database == "" && column == "" // count(*) of a whole table names no database
		if !listed || (database != want && !wholeTable) {
			return sqlite3.SQLITE_DENY
		}
		if table == "requests" && hiddenColumns[column] {
			return sqlite3.SQLITE_IGNORE
		}
		return sqlite3.SQLITE_OK
	}
	return sqlite3.SQLITE_DENY
}

// percentile is the aggregate percentile(x, p): the nearest-rank p-th
// percentile of x, p from 0 to 100. NULL values of x are skipped; with none
// left the result is NULL. The driver hands over SQLite values as any.
type percentile struct {
	xs []float64
	p  float64
}

func newPercentile() *percentile { return &percentile{} }

func (a *percentile) Step(x, p any) error {
	pv, ok := sqlNumber(p)
	if !ok || pv < 0 || pv > 100 {
		return fmt.Errorf("percentile(x, p): p must be a number from 0 to 100, got %v", p)
	}
	a.p = pv
	if b, isBlob := x.([]byte); x == nil || (isBlob && b == nil) { // the driver passes NULL as a nil []byte
		return nil
	}
	xv, ok := sqlNumber(x)
	if !ok {
		return fmt.Errorf("percentile(x, p): x must be a number, got %v", x)
	}
	a.xs = append(a.xs, xv)
	return nil
}

// Done returns the value at rank ceil(p/100 * n), at least 1. NaN becomes NULL
// in SQLite.
func (a *percentile) Done() float64 {
	if len(a.xs) == 0 {
		return math.NaN()
	}
	sort.Float64s(a.xs)
	rank := int(math.Ceil(a.p * float64(len(a.xs)) / 100))
	return a.xs[max(rank, 1)-1]
}

func sqlNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// errNotOneStatement is a body with no statement or more than one.
var errNotOneStatement = errors.New("the body must hold exactly one SQL statement")

// runQuery runs one statement and writes its rows to w in format f. A body
// with more than one statement fails before anything runs; the authorizer
// fails any statement that isn't a SELECT over the documented names when
// SQLite prepares it. The caller sets the deadline on ctx.
func runQuery(ctx context.Context, db *sql.DB, statement string, f QueryFormat, w io.Writer) error {
	statement, err := singleStatement(statement)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]any, len(columns))
	ptrs := make([]any, len(columns))
	for i := range values {
		ptrs[i] = &values[i]
	}
	next := func() ([]*string, error) {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		out := make([]*string, len(values))
		for i, v := range values {
			out[i] = sqlText(v)
		}
		return out, nil
	}
	switch f {
	case FormatCSV:
		cw := csv.NewWriter(w)
		if err = cw.Write(columns); err != nil {
			return err
		}
		record := make([]string, len(columns))
		for n := 0; n < maxCSVRows && rows.Next(); n++ {
			row, errRow := next()
			if errRow != nil {
				return errRow
			}
			for i, v := range row {
				record[i] = ""
				if v != nil {
					record[i] = *v
				}
			}
			if err = cw.Write(record); err != nil {
				return err
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
		cw.Flush()
		return cw.Error()
	default:
		result := QueryResult{Columns: columns, Rows: [][]*string{}}
		for rows.Next() {
			if len(result.Rows) == maxJSONRows {
				result.Truncated = true
				break
			}
			row, errRow := next()
			if errRow != nil {
				return errRow
			}
			result.Rows = append(result.Rows, row)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		data, errJSON := json.Marshal(result)
		if errJSON != nil {
			return errJSON
		}
		_, err = w.Write(data)
		return err
	}
}

// sqlText is a SQLite value as text, or nil for NULL.
func sqlText(v any) *string {
	var s string
	switch t := v.(type) {
	case nil:
		return nil
	case int64:
		s = strconv.FormatInt(t, 10)
	case float64:
		s = strconv.FormatFloat(t, 'f', -1, 64)
	case []byte:
		s = string(t)
	case string:
		s = t
	case bool:
		s = "0"
		if t {
			s = "1"
		}
	case time.Time:
		s = t.UTC().Format(time.RFC3339Nano)
	default:
		s = fmt.Sprint(t)
	}
	return &s
}

// singleStatement returns the one statement in q without its closing
// semicolon. It fails when q holds no statement or a second one after the
// first semicolon; comments and whitespace may follow.
func singleStatement(q string) (string, error) {
	end := -1
	for i := 0; i < len(q); i++ {
		c := q[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			continue
		case c == '-' && i+1 < len(q) && q[i+1] == '-':
			if j := strings.IndexByte(q[i:], '\n'); j >= 0 {
				i += j
			} else {
				i = len(q)
			}
			continue
		case c == '/' && i+1 < len(q) && q[i+1] == '*':
			if j := strings.Index(q[i+2:], "*/"); j >= 0 {
				i += j + 3
			} else {
				i = len(q)
			}
			continue
		case c == ';':
			if end < 0 {
				end = i
			}
			continue
		}
		if end >= 0 {
			return "", errNotOneStatement
		}
		switch c {
		case '\'', '"', '`':
			i = closingQuote(q, i+1, c)
		case '[':
			if j := strings.IndexByte(q[i:], ']'); j >= 0 {
				i += j
			} else {
				i = len(q)
			}
		}
	}
	if end >= 0 {
		q = q[:end]
	}
	if strings.TrimSpace(q) == "" {
		return "", errNotOneStatement
	}
	return q, nil
}

// closingQuote returns the index of the quote that closes a quoted token
// starting at from; a doubled quote stays inside the token.
func closingQuote(q string, from int, quote byte) int {
	for i := from; i < len(q); i++ {
		if q[i] != quote {
			continue
		}
		if i+1 < len(q) && q[i+1] == quote {
			i++
			continue
		}
		return i
	}
	return len(q)
}
