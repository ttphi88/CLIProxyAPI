// Command sqlq runs one query on a SQLite request log opened read-only and
// prints the rows tab-separated, NULL as NULL. Used by:
// scripts/custom-verify.sh, which can't count on the sqlite3 shell.
//
//	sqlq <db> <query>
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "sqlq:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: sqlq <db> <query>")
	}
	store, err := reqlogdb.OpenReadOnly(args[0])
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	rows, err := store.DB().Query(args[1])
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err = rows.Scan(ptrs...); err != nil {
			return err
		}
		out := make([]string, len(values))
		for i, v := range values {
			switch t := v.(type) {
			case nil:
				out[i] = "NULL"
			case []byte:
				out[i] = string(t)
			default:
				out[i] = fmt.Sprint(t)
			}
		}
		fmt.Println(strings.Join(out, "\t"))
	}
	return rows.Err()
}
