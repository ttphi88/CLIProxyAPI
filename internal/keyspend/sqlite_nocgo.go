//go:build !cgo

package keyspend

// sqliteCorrupt passes every error unchanged in a build without CGO, whose
// SQLite driver opens no file: Open returns the error and keys with a weekly
// limit get 503.
func sqliteCorrupt(err error) error { return err }
