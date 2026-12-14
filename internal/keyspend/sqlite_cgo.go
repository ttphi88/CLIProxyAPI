//go:build cgo

package keyspend

import (
	"errors"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// sqliteCorrupt marks SQLite's answer for a damaged file or one that isn't a
// database as unreadable; any other error passes unchanged.
func sqliteCorrupt(err error) error {
	var se sqlite3.Error
	if errors.As(err, &se) && (se.Code == sqlite3.ErrCorrupt || se.Code == sqlite3.ErrNotADB) {
		return unreadable(err)
	}
	return err
}
