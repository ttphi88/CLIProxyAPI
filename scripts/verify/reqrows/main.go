// Command reqrows prints every row of a SQLite request log, oldest first, as
// tab-separated id, request_id, method, status and url, which `reqlog list`
// leaves out or shortens. Used by: scripts/custom-verify.sh and the --ws-log
// mode of scripts/verify/codex-idle-e2e.sh, to find a WebSocket connection's
// GET row and its WS turn rows.
//
//	reqrows <db>
package main

import (
	"fmt"
	"os"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "reqrows:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: reqrows <db>")
	}
	store, err := reqlogdb.Open(args[0])
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	rows, err := store.DB().Query(`SELECT id, request_id, method, status, url FROM requests ORDER BY id`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id, status              int64
			requestID, method, path string
		)
		if err = rows.Scan(&id, &requestID, &method, &status, &path); err != nil {
			return err
		}
		fmt.Printf("%d\t%s\t%s\t%d\t%s\n", id, requestID, method, status, path)
	}
	return rows.Err()
}
