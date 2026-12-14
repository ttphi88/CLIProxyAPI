package keypolicy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

var (
	// ErrRevisionMismatch reports that someone else saved the entry first.
	ErrRevisionMismatch = errors.New("key policy revision mismatch")
	// ErrNotFound reports that the entry does not exist.
	ErrNotFound = errors.New("key policy not found")
	// ErrStoreBroken reports that the policy file is missing or unreadable.
	ErrStoreBroken = errors.New("key policy store is unavailable")
	// ErrStoreNotBroken reports a whole-document replace while the store is healthy.
	ErrStoreNotBroken = errors.New("key policy store is healthy; replace is accepted only while it is broken")
)

// Store owns the policy file. Readers take an atomic snapshot and never wait;
// writers serialize on mu and replace the file atomically.
type Store struct {
	path string
	now  func() time.Time
	mu   sync.Mutex
	cur  atomic.Pointer[snapshot]
}

type snapshot struct {
	doc Document
	err error // non-nil while the store is broken
}

// OpenStore reads the policy file once. A missing or corrupt file leaves the
// store broken, which fails closed: every lookup returns ErrStoreBroken until
// Replace repairs it. Hand edits are not watched.
func OpenStore(path string) *Store {
	s := &Store{path: path, now: time.Now}
	doc, err := readDocument(path)
	if err != nil {
		log.WithField("file", path).WithError(err).Error("key policy: store is broken; authenticated requests get 503 until PUT /v0/management/key-policies repairs it")
		s.cur.Store(&snapshot{err: err})
		return s
	}
	s.cur.Store(&snapshot{doc: doc})
	return s
}

// Path returns the policy file's path.
func (s *Store) Path() string {
	return s.path
}

// OpenStoreFromEnv opens the file named by CPA_KEY_POLICY_FILE, or returns nil
// when the variable is unset, which turns the whole feature off.
func OpenStoreFromEnv() *Store {
	path := strings.TrimSpace(os.Getenv(EnvFile))
	if path == "" {
		return nil
	}
	return OpenStore(path)
}

func readDocument(path string) (Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Document{}, fmt.Errorf("read %s: %w", path, err)
	}
	doc, err := DecodeDocument(data)
	if err != nil {
		return Document{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return doc, nil
}

// DecodeDocument parses and validates a whole document. Unknown fields are
// refused so an older CPA never drops a field a newer writer set.
func DecodeDocument(data []byte) (Document, error) {
	var doc Document
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return Document{}, err
	}
	if err := requireEnd(decoder); err != nil {
		return Document{}, err
	}
	if err := doc.validate(); err != nil {
		return Document{}, err
	}
	if doc.Keys == nil {
		doc.Keys = map[KeyHash]Entry{}
	}
	doc.LastRevision = doc.highestRevision()
	return doc, nil
}

// highestRevision returns the counter or the highest entry revision,
// whichever is larger.
func (d Document) highestRevision() uint64 {
	highest := d.LastRevision
	if d.Default != nil {
		highest = max(highest, d.Default.Revision)
	}
	for _, entry := range d.Keys {
		highest = max(highest, entry.Revision)
	}
	return highest
}

// readableRevision returns the highest counter or entry revision that can be
// read from the file at path, 0 when there is none. It reads a file the
// store refused, such as one with another schema, as far as it is JSON.
func readableRevision(path string) uint64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	root := ojson.ParseBytes(data)
	if !root.IsObject() {
		return 0
	}
	highest := max(root.Get("last_revision").Uint(), root.Get("default.revision").Uint())
	root.Get("keys").ForEach(func(_, entry ojson.Result) bool {
		highest = max(highest, entry.Get("revision").Uint())
		return true
	})
	return highest
}

// requireEnd refuses input that continues after the first JSON value, such as
// a concatenated or partly overwritten file.
func requireEnd(decoder *json.Decoder) error {
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("unexpected content after the JSON document")
	}
	return nil
}

func (d Document) validate() error {
	if d.Schema < 1 || d.Schema > SchemaVersion {
		return fmt.Errorf("schema is %d, this CPA understands 1 to %d", d.Schema, SchemaVersion)
	}
	if d.Schema < storedSchema(d) {
		return errors.New("weekly_limit needs schema 2; a schema 1 document can't set it")
	}
	if d.Default != nil {
		if err := d.Default.Validate(); err != nil {
			return fmt.Errorf("default: %w", err)
		}
	}
	for hash, entry := range d.Keys {
		if !hash.valid() {
			return fmt.Errorf("key %q is not a 64-character lowercase hex SHA-256", hash)
		}
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("key %s: %w", hash, err)
		}
	}
	return nil
}

// Lookup returns the policy that applies to the key: its own entry, else the
// default. ok is false when neither exists. err is ErrStoreBroken while the
// file is missing or corrupt.
func (s *Store) Lookup(hash KeyHash) (policy Policy, ok bool, err error) {
	snap := s.cur.Load()
	if snap.err != nil {
		return Policy{}, false, ErrStoreBroken
	}
	if entry, found := snap.doc.Keys[hash]; found {
		return entry.Policy, true, nil
	}
	if snap.doc.Default != nil {
		return snap.doc.Default.Policy, true, nil
	}
	return Policy{}, false, nil
}

// Document returns a copy of the current document.
func (s *Store) Document() (Document, error) {
	snap := s.cur.Load()
	if snap.err != nil {
		return Document{}, fmt.Errorf("%w: %v", ErrStoreBroken, snap.err)
	}
	return snap.doc.clone(), nil
}

func (d Document) clone() Document {
	out := Document{Schema: d.Schema, Keys: make(map[KeyHash]Entry, len(d.Keys)), LastRevision: d.LastRevision}
	if d.Default != nil {
		def := d.Default.clone()
		out.Default = &def
	}
	for hash, entry := range d.Keys {
		out.Keys[hash] = entry.clone()
	}
	return out
}

func (e Entry) clone() Entry {
	e.Models.Allow = append([]string(nil), e.Models.Allow...)
	e.Reserves = append([]Reserve(nil), e.Reserves...)
	if e.WeeklyLimit != nil {
		limit := *e.WeeklyLimit
		e.WeeklyLimit = &limit
	}
	return e
}

func (d Document) entry(id PolicyID) (Entry, bool) {
	if id.IsDefault {
		if d.Default == nil {
			return Entry{}, false
		}
		return *d.Default, true
	}
	entry, ok := d.Keys[id.Hash]
	return entry, ok
}

// Put sets a policy. expected is the revision the caller last read, 0 to
// create. The new revision comes from the document's counter.
func (s *Store) Put(id PolicyID, p Policy, expected uint64) (Entry, error) {
	if err := p.Validate(); err != nil {
		return Entry{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := s.cur.Load()
	if snap.err != nil {
		return Entry{}, ErrStoreBroken
	}
	current, _ := snap.doc.entry(id)
	if current.Revision != expected {
		return Entry{}, ErrRevisionMismatch
	}
	doc := snap.doc.clone()
	doc.LastRevision = doc.highestRevision() + 1
	next := Entry{Policy: p, Revision: doc.LastRevision, UpdatedAt: s.now().UTC()}
	next = next.clone()
	if id.IsDefault {
		doc.Default = &next
	} else {
		doc.Keys[id.Hash] = next
	}
	if err := s.writeLocked(doc); err != nil {
		return Entry{}, err
	}
	return next.clone(), nil
}

// Delete clears a policy; the key falls back to the default.
func (s *Store) Delete(id PolicyID, expected uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := s.cur.Load()
	if snap.err != nil {
		return ErrStoreBroken
	}
	current, ok := snap.doc.entry(id)
	if !ok {
		return ErrNotFound
	}
	if current.Revision != expected {
		return ErrRevisionMismatch
	}
	doc := snap.doc.clone()
	if id.IsDefault {
		doc.Default = nil
	} else {
		delete(doc.Keys, id.Hash)
	}
	return s.writeLocked(doc)
}

// Replace writes a whole document. It is the repair path and is accepted only
// while the store is broken. The counter never goes back: it starts at or
// above every revision the new document, the file it replaces and that file's
// .prev copy hold.
func (s *Store) Replace(doc Document) error {
	if err := doc.validate(); err != nil {
		return err
	}
	if doc.Keys == nil {
		doc.Keys = map[KeyHash]Entry{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Load().err == nil {
		return ErrStoreNotBroken
	}
	doc = doc.clone()
	doc.LastRevision = max(doc.highestRevision(), readableRevision(s.path), readableRevision(s.path+".prev"))
	return s.writeLocked(doc)
}

// writeLocked saves doc and publishes it. The new bytes go to a temp file in
// the same directory, are fsynced and renamed over the file, and the directory
// is fsynced, so a crash leaves the old file or the new one. The previous bytes
// are kept in <file>.prev for manual recovery.
func (s *Store) writeLocked(doc Document) error {
	doc.Schema = storedSchema(doc)
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode key policies: %w", err)
	}
	data = append(data, '\n')
	if previous, errRead := os.ReadFile(s.path); errRead == nil {
		if errPrev := writeFileSynced(s.path+".prev", previous); errPrev != nil {
			return fmt.Errorf("keep previous key policies: %w", errPrev)
		}
	} else if !errors.Is(errRead, os.ErrNotExist) {
		return fmt.Errorf("read current key policies: %w", errRead)
	}
	if err := writeFileSynced(s.path, data); err != nil {
		return fmt.Errorf("save key policies: %w", err)
	}
	s.cur.Store(&snapshot{doc: doc})
	return nil
}

func writeFileSynced(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		if errRemove := os.Remove(tmpName); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.WithField("file", tmpName).WithError(errRemove).Warn("key policy: could not remove temp file")
		}
	}
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if errClose := tmp.Close(); err == nil {
		err = errClose
	}
	if err == nil {
		err = os.Chmod(tmpName, 0o600)
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		cleanup()
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	errSync := d.Sync()
	if errClose := d.Close(); errSync == nil {
		errSync = errClose
	}
	return errSync
}
