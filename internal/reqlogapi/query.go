package reqlogapi

import (
	"bytes"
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
// The memory of one query is bounded by its result (maxResultBytes), its
// values (maxValueBytes each, maxColumns per result row) and percentile's values;
// maxQueries of them run at once. Together that stays far below the 512 MB
// the container gets.
const (
	maxSQLBytes         = 64 << 10
	maxJSONRows         = 500
	maxCSVRows          = 200_000
	maxResultBytes      = 8 << 20   // the response body, either format
	maxValueBytes       = 256 << 10 // SQLITE_LIMIT_LENGTH: any string, blob or row SQLite builds
	maxColumns          = 64        // columns of a result, checked before its first row
	maxPercentileValues = 100_000   // values one percentile(x, p) keeps
	maxQueries          = 2         // open connections; more queries wait for one
	queryTimeout        = 20 * time.Second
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

// A read of a TEMP view may also come with database main: SQLite reports a
// GROUP BY alias of a view column, joined with a main table, in the other
// table's database. The request log has no table, view or index named keys or
// threads (reqlogdb's TestSchemaLeavesKeysAndThreadsToTheAPIViews), so such a
// read is always the view. The same report in database cpamp stays denied,
// because CPAMP's schema isn't ours.
func readableIn(table, database string) bool {
	want, listed := readableTables[table]
	return listed && (database == want || want == "temp" && database == "main")
}

var queryDrivers atomic.Int64

// openQueryDB opens requests.sqlite read-only for SQL from agents. Each
// connection attaches CPAMP's usage.sqlite read-only as "cpamp", creates
// publicViews, turns on query_only, sets the length limit,
// registers percentile(x, p), and then installs authorize. It runs no
// statement on either database file.
func openQueryDB(requestLogPath, usagePath string) (*sql.DB, error) {
	name := fmt.Sprintf("sqlite3-reqlogapi-%d", queryDrivers.Add(1))
	sql.Register(name, &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
		if _, err := c.Exec("ATTACH DATABASE ? AS cpamp", []driver.Value{"file:" + usagePath + "?mode=ro"}); err != nil {
			return fmt.Errorf("attach usage database %s read-only: %w", usagePath, err)
		}
		if _, err := c.Exec(publicViews+"PRAGMA query_only = 1;", nil); err != nil {
			return fmt.Errorf("create the public views: %w", err)
		}
		// No SQLITE_LIMIT_COLUMN: SQLite applies it to the schema too, and
		// rereads CPAMP's 66-column usage_events whenever CPAMP changes its
		// schema. runQuery checks a result's columns instead.
		c.SetLimit(sqlite3.SQLITE_LIMIT_LENGTH, maxValueBytes)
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
	db.SetMaxOpenConns(maxQueries)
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
		_, listed := readableTables[table]
		wholeTable := database == "" && column == "" // count(*) of a whole table names no database
		if !listed || (!readableIn(table, database) && !wholeTable) {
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
// left the result is NULL. It keeps at most maxPercentileValues values and
// fails past them. The driver hands over SQLite values as any.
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
	if len(a.xs) == maxPercentileValues {
		return fmt.Errorf("percentile(x, p) takes at most %d values; narrow the rows with a time range on ts or GROUP BY", maxPercentileValues)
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

// errTooManyColumns is a result with more than maxColumns columns.
var errTooManyColumns = fmt.Errorf("a result has at most %d columns", maxColumns)

// runQuery runs one statement and writes its rows to w in format f, and
// reports whether it cut the result: JSON past maxJSONRows rows, CSV past
// maxCSVRows, either past maxResultBytes, always at a whole row. A body with
// more than one statement fails before anything runs; the authorizer fails
// any statement that isn't a SELECT over the documented names when SQLite
// prepares it. The caller sets the deadline on ctx.
func runQuery(ctx context.Context, db *sql.DB, statement string, f QueryFormat, w io.Writer) (truncated bool, err error) {
	statement, err = singleStatement(statement)
	if err != nil {
		return false, err
	}
	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return false, err
	}
	if len(columns) > maxColumns {
		return false, fmt.Errorf("%w; this one has %d", errTooManyColumns, len(columns))
	}
	values := make([]any, len(columns))
	ptrs := make([]any, len(columns))
	for i := range values {
		ptrs[i] = &values[i]
	}
	next := func() ([]*string, int, error) {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, 0, err
		}
		out := make([]*string, len(values))
		size := 0
		for i, v := range values {
			out[i] = sqlText(v)
			if out[i] != nil {
				size += len(*out[i])
			}
		}
		return out, size, nil
	}
	budget := maxResultBytes
	if f == FormatCSV {
		truncated, err = writeCSV(rows, columns, next, budget, w)
	} else {
		truncated, err = writeJSONResult(rows, columns, next, budget, w)
	}
	if err != nil {
		return false, err
	}
	return truncated, rows.Err()
}

// writeCSV writes the header and rows of a result, at most maxCSVRows rows
// and budget bytes.
func writeCSV(rows *sql.Rows, columns []string, next func() ([]*string, int, error), budget int, w io.Writer) (bool, error) {
	var line bytes.Buffer
	cw := csv.NewWriter(&line)
	// write adds one record unless it would pass the budget.
	write := func(record []string) (bool, error) {
		line.Reset()
		if err := cw.Write(record); err != nil {
			return false, err
		}
		if cw.Flush(); cw.Error() != nil {
			return false, cw.Error()
		}
		if line.Len() > budget {
			return false, nil
		}
		budget -= line.Len()
		_, err := w.Write(line.Bytes())
		return true, err
	}
	if fits, err := write(columns); err != nil || !fits {
		return !fits, err
	}
	record := make([]string, len(columns))
	for n := 0; rows.Next(); n++ {
		if n == maxCSVRows {
			return true, nil
		}
		row, size, err := next()
		if err != nil {
			return false, err
		}
		if size > budget { // checked before encoding the row
			return true, nil
		}
		for i, v := range row {
			record[i] = ""
			if v != nil {
				record[i] = *v
			}
		}
		if fits, errWrite := write(record); errWrite != nil || !fits {
			return !fits, errWrite
		}
	}
	return false, nil
}

// writeJSONResult writes a QueryResult of at most maxJSONRows rows and budget bytes.
// It encodes row by row, so a cut result costs no more than its budget.
func writeJSONResult(rows *sql.Rows, columns []string, next func() ([]*string, int, error), budget int, w io.Writer) (bool, error) {
	head, err := json.Marshal(columns)
	if err != nil {
		return false, err
	}
	var out bytes.Buffer
	out.WriteString(`{"columns":`)
	out.Write(head)
	out.WriteString(`,"rows":[`)
	const tail = `],"truncated":false}`
	budget -= out.Len() + len(tail)
	truncated := false
	var row bytes.Buffer
	for n := 0; rows.Next(); n++ {
		if n == maxJSONRows {
			truncated = true
			break
		}
		values, size, errRow := next()
		if errRow != nil {
			return false, errRow
		}
		if size > budget { // checked before encoding the row
			truncated = true
			break
		}
		row.Reset()
		if n > 0 {
			row.WriteByte(',')
		}
		row.WriteByte('[')
		for i, v := range values {
			if i > 0 {
				row.WriteByte(',')
			}
			if v == nil {
				row.WriteString("null")
				continue
			}
			data, errValue := json.Marshal(*v)
			if errValue != nil {
				return false, errValue
			}
			if row.Write(data); row.Len() > budget {
				break
			}
		}
		row.WriteByte(']')
		if row.Len() > budget {
			truncated = true
			break
		}
		budget -= row.Len()
		out.Write(row.Bytes())
	}
	out.WriteString(`],"truncated":` + strconv.FormatBool(truncated) + `}`)
	_, err = w.Write(out.Bytes())
	return truncated, err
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
