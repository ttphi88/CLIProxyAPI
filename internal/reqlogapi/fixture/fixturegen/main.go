// Command fixturegen writes reqlog-api's synthetic fixture folder (see package
// fixture) and prints where. Rerunning it with the same -anchor and -tz
// writes the same content.
//
//	go run ./internal/reqlogapi/fixture/fixturegen -out <dir> [-anchor 2026-12-09T12:00:00Z] [-tz Asia/Bangkok]
//
// Used by: scripts/custom-verify.sh (smoke) and the doc evals.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogapi/fixture"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fixturegen:", err)
		os.Exit(1)
	}
}

func run() error {
	out := flag.String("out", "", "the folder to write")
	anchor := flag.String("anchor", "", "RFC 3339 time the traffic ends at (default now)")
	tz := flag.String("tz", strings.TrimSpace(os.Getenv("TZ")), "time zone of the chart's local days (default $TZ, else the system's)")
	flag.Parse()
	if *out == "" {
		return fmt.Errorf("-out is required")
	}
	at := time.Now()
	if *anchor != "" {
		var err error
		if at, err = time.Parse(time.RFC3339, *anchor); err != nil {
			return fmt.Errorf("-anchor: %w", err)
		}
	}
	loc := time.Local
	if *tz != "" {
		var err error
		if loc, err = time.LoadLocation(*tz); err != nil {
			return fmt.Errorf("-tz: %w", err)
		}
	}
	exp, err := fixture.Write(fixture.Options{Dir: *out, Anchor: at, Location: loc})
	if err != nil {
		return err
	}
	fmt.Printf("fixture in %s: %d requests, %d calls, %d backfill events, anchor %s, time zone %s\n",
		*out, exp.Requests, exp.Calls, exp.BackfillEvents, exp.Anchor, exp.TimeZone)
	return nil
}
