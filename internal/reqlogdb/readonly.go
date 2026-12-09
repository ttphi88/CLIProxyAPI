package reqlogdb

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/MoeForge/moego/ojson"
)

// OpenReadOnly opens an existing database without creating or migrating it,
// for readers in another process, such as the query API. It runs no schema
// statement and keeps a connection open, which keeps a WAL database's -wal and
// -shm files in place while the writer restarts.
func OpenReadOnly(path string) (*Store, error) {
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_query_only=1&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open request log db read-only: %w", err)
	}
	if err = db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open request log db %s read-only: %w", path, err)
	}
	return &Store{db: db}, nil
}

// PartHash is the stored hash of one body part.
type PartHash [HashSize]byte

// StoredPart is one part of a request body: the body key it came from
// ("messages", "input", ...), its index under that key, and its hash.
type StoredPart struct {
	Key   string
	Index int
	Hash  PartHash
}

// Parts lists the parts of a row's body in body order, without their data. It
// returns sql.ErrNoRows when the row doesn't exist.
func (s *Store) Parts(ctx context.Context, id int64) ([]StoredPart, error) {
	var head, hashes []byte
	if err := s.db.QueryRowContext(ctx, "SELECT body_head, body_parts FROM requests WHERE id = ?", id).Scan(&head, &hashes); err != nil {
		return nil, err
	}
	if len(hashes) == 0 {
		return nil, nil
	}
	head, err := decompress(head)
	if err != nil {
		return nil, err
	}
	// The head names the split keys in Join's order: whole keys, then arrays.
	root := ojson.ParseBytes(head)
	var parts []StoredPart
	for _, k := range wholeKeys {
		if root.Get(k).Exists() {
			parts = append(parts, StoredPart{Key: k})
		}
	}
	for _, k := range arrayKeys {
		if v := root.Get(k); v.Type == ojson.Number {
			for i := 0; i < int(v.Int()); i++ {
				parts = append(parts, StoredPart{Key: k, Index: i})
			}
		}
	}
	if len(parts)*HashSize != len(hashes) {
		return nil, fmt.Errorf("request %d: body head names %d parts, %d stored", id, len(parts), len(hashes)/HashSize)
	}
	for i := range parts {
		copy(parts[i].Hash[:], hashes[i*HashSize:])
	}
	return parts, nil
}

// PartData returns one part's JSON.
func (s *Store) PartData(ctx context.Context, h PartHash) ([]byte, error) {
	var data []byte
	if err := s.db.QueryRowContext(ctx, "SELECT data FROM blobs WHERE hash = ?", h[:]).Scan(&data); err != nil {
		return nil, fmt.Errorf("blob %x: %w", h, err)
	}
	return decompress(data)
}

// Content returns one compressed content column of a row, decoded:
// "headers", "response" or "upstream". It reads nothing else of the row and
// returns sql.ErrNoRows when the row doesn't exist.
func (s *Store) Content(ctx context.Context, id int64, column string) ([]byte, error) {
	switch column {
	case "headers", "response", "upstream":
	default:
		return nil, fmt.Errorf("%q is not a content column", column)
	}
	var data []byte
	if err := s.db.QueryRowContext(ctx, "SELECT "+column+" FROM requests WHERE id = ?", id).Scan(&data); err != nil {
		return nil, err
	}
	return decompress(data)
}

// Body returns a row's request body, rebuilt from its head and parts, like
// Get but with ctx and without the row's other columns. It returns
// sql.ErrNoRows when the row doesn't exist.
func (s *Store) Body(ctx context.Context, id int64) ([]byte, error) {
	var head, hashes []byte
	if err := s.db.QueryRowContext(ctx, "SELECT body_head, body_parts FROM requests WHERE id = ?", id).Scan(&head, &hashes); err != nil {
		return nil, err
	}
	head, err := decompress(head)
	if err != nil {
		return nil, err
	}
	var parts [][]byte
	for i := 0; i+HashSize <= len(hashes); i += HashSize {
		var h PartHash
		copy(h[:], hashes[i:])
		data, errPart := s.PartData(ctx, h)
		if errPart != nil {
			return nil, errPart
		}
		parts = append(parts, data)
	}
	return Join(head, parts)
}
