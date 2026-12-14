// Package keyspend meters each client key's spend in USD per window kind and
// holds CPA's copy of CPAMP's price book. The Meter keeps the windows in memory,
// writes a full snapshot to key-usage.sqlite every 30 seconds and on a graceful
// stop, and commits a reset before it answers.
//
// Phi's fork: see internal/keypolicy/README.md ("Weekly spend limit").
package keyspend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	_ "github.com/mattn/go-sqlite3" // SQLite driver; needs CGO
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

// Kind names a window. Weekly is the only kind in this release.
type Kind string

const Weekly Kind = "weekly"

var lengths = map[Kind]time.Duration{Weekly: 7 * 24 * time.Hour}

func (k Kind) Valid() bool { _, ok := lengths[k]; return ok }

// Length is the window's duration.
func (k Kind) Length() time.Duration { return lengths[k] }

// Micros is millionths of a US dollar. USD per 1M tokens equals micro-USD per token.
type Micros int64

// MicrosFromUSD converts dollars to micro-dollars, rounded to the nearest one.
func MicrosFromUSD(usd float64) Micros { return Micros(math.Round(usd * 1e6)) }

// USD converts micro-dollars to dollars.
func (m Micros) USD() float64 { return float64(m) / 1e6 }

// WindowID identifies one opened window, so a reset names the window it clears.
type WindowID string

// Window is one key's spend in one kind. A zero ID is a closed window.
type Window struct {
	ID        WindowID
	StartedAt time.Time
	Spent     Micros
}

// Receipt is the last reset of a key's window kind, kept durable so a retried
// reset with a lost reply succeeds without clearing a newer window.
type Receipt struct {
	WindowID WindowID
	At       time.Time
}

// At returns the window as it stands at now: a window past its reset is closed.
func (w Window) At(kind Kind, now time.Time) Window {
	if w.ID == "" || !now.Before(w.ResetsAt(kind)) {
		return Window{}
	}
	return w
}

// ResetsAt is when the window closes.
func (w Window) ResetsAt(kind Kind) time.Time { return w.StartedAt.Add(lengths[kind]) }

// Limit is built only from a validated policy.
type Limit struct {
	Kind Kind
	Cap  Micros
}

// Standing is a key's position in one window at Now.
type Standing struct {
	Limit
	Window
	Now time.Time
}

func (s Standing) Exhausted() bool { return s.Spent >= s.Cap }

// UsedFraction is the spend over the cap, 0 to 1 and above.
func (s Standing) UsedFraction() float64 {
	if s.Cap <= 0 {
		return 1
	}
	return float64(s.Spent) / float64(s.Cap)
}

// ResetsAt is the open window's reset, or a full window from Now when none is
// open: the next call opens one.
func (s Standing) ResetsAt() time.Time {
	if s.ID == "" {
		return s.Now.Add(lengths[s.Kind])
	}
	return s.Window.ResetsAt(s.Kind)
}

// Rates are USD per million tokens per token class.
type Rates struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// ContextTier replaces the rates for a call whose total input is above AboveInputTokens.
type ContextTier struct {
	AboveInputTokens int64 `json:"above_input_tokens"`
	Rates            Rates `json:"usd_per_1m"`
}

// Tariff is one rate row with its context tiers. Each service tier carries its
// own tiers, which keeps CPAMP's legacy long-context priority split.
type Tariff struct {
	Rates        Rates         `json:"usd_per_1m"`
	ContextTiers []ContextTier `json:"context_tiers,omitempty"`
}

type ModelPrice struct {
	Tariff
	ServiceTiers map[string]Tariff `json:"service_tiers,omitempty"`
}

// PriceBookDoc is the book CPAMP pushes: Version is its hash, so a repeat push is a no-op.
type PriceBookDoc struct {
	Version string                `json:"version"`
	Models  map[string]ModelPrice `json:"models"`
}

const maxVersionLength = 128

// DecodePriceBook parses and validates a pushed book. Unknown fields and
// anything after the JSON value are refused; rates must be finite and not
// negative, context tiers ascending, names trimmed and service tiers lowercase.
func DecodePriceBook(data []byte) (PriceBookDoc, error) {
	var doc PriceBookDoc
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return PriceBookDoc{}, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return PriceBookDoc{}, errors.New("unexpected content after the price book")
	}
	if doc.Version == "" || len(doc.Version) > maxVersionLength || strings.TrimSpace(doc.Version) != doc.Version {
		return PriceBookDoc{}, fmt.Errorf("version must be 1..%d characters without surrounding spaces", maxVersionLength)
	}
	if doc.Models == nil {
		return PriceBookDoc{}, errors.New("models is required")
	}
	for name, price := range doc.Models {
		if name == "" || strings.TrimSpace(name) != name {
			return PriceBookDoc{}, fmt.Errorf("model name %q must be non-empty without surrounding spaces", name)
		}
		if err := price.Tariff.validate(); err != nil {
			return PriceBookDoc{}, fmt.Errorf("model %q: %w", name, err)
		}
		for tier, tariff := range price.ServiceTiers {
			if tier == "" || tier != strings.ToLower(strings.TrimSpace(tier)) {
				return PriceBookDoc{}, fmt.Errorf("model %q: service tier %q must be non-empty, trimmed and lowercase", name, tier)
			}
			if err := tariff.validate(); err != nil {
				return PriceBookDoc{}, fmt.Errorf("model %q service tier %q: %w", name, tier, err)
			}
		}
	}
	return doc, nil
}

func (t Tariff) validate() error {
	if err := t.Rates.validate(); err != nil {
		return err
	}
	var last int64
	for _, tier := range t.ContextTiers {
		if tier.AboveInputTokens <= last {
			return errors.New("context_tiers must have positive, strictly ascending above_input_tokens")
		}
		last = tier.AboveInputTokens
		if err := tier.Rates.validate(); err != nil {
			return fmt.Errorf("context tier above %d: %w", tier.AboveInputTokens, err)
		}
	}
	return nil
}

func (r Rates) validate() error {
	for _, v := range []float64{r.Input, r.Output, r.CacheRead, r.CacheWrite} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return errors.New("rates must be finite and not negative")
		}
	}
	return nil
}

type PriceBook struct {
	doc        PriceBookDoc
	receivedAt time.Time
	highest    Rates // the highest rate of each class in the book, for a charge on an unpriced model
}

func newPriceBook(doc PriceBookDoc, receivedAt time.Time) *PriceBook {
	b := &PriceBook{doc: doc, receivedAt: receivedAt}
	raise := func(r Rates) {
		b.highest.Input = max(b.highest.Input, r.Input)
		b.highest.Output = max(b.highest.Output, r.Output)
		b.highest.CacheRead = max(b.highest.CacheRead, r.CacheRead)
		b.highest.CacheWrite = max(b.highest.CacheWrite, r.CacheWrite)
	}
	tariff := func(t Tariff) {
		raise(t.Rates)
		for _, tier := range t.ContextTiers {
			raise(tier.Rates)
		}
	}
	for _, price := range doc.Models {
		tariff(price.Tariff)
		for _, t := range price.ServiceTiers {
			tariff(t)
		}
	}
	return b
}

// Version is the pushed book's version.
func (b *PriceBook) Version() string { return b.doc.Version }

// ReceivedAt is when CPA stored the book.
func (b *PriceBook) ReceivedAt() time.Time { return b.receivedAt }

// Models is how many models the book prices.
func (b *PriceBook) Models() int { return len(b.doc.Models) }

// Tokens are one call's tokens in mutually exclusive input classes; Input is
// their total, which selects the context tier.
type Tokens struct {
	Input, Uncached, CacheRead, CacheWrite, Output int64
	ServiceTier                                    string
}

func (b *PriceBook) lookup(model string) (ModelPrice, bool) {
	if b == nil {
		return ModelPrice{}, false
	}
	name := strings.TrimSpace(model)
	if parsed := thinking.ParseSuffix(name); parsed.ModelName != "" {
		name = strings.TrimSpace(parsed.ModelName)
	}
	price, ok := b.doc.Models[name]
	return price, ok
}

// Priced reports an exact match after the thinking suffix is stripped; the
// account prefix stays part of the name.
func (b *PriceBook) Priced(model string) bool {
	_, ok := b.lookup(model)
	return ok
}

// Cost prices one call: the service tier's tariff when the book has one for
// it, else the base tariff, then the highest context tier the total input is
// above. The sum is rounded once.
func (b *PriceBook) Cost(model string, t Tokens) (Micros, bool) {
	price, ok := b.lookup(model)
	if !ok {
		return 0, false
	}
	tariff := price.Tariff
	if tier, found := price.ServiceTiers[strings.ToLower(strings.TrimSpace(t.ServiceTier))]; found {
		tariff = tier
	}
	rates := tariff.Rates
	for _, tier := range tariff.ContextTiers {
		if t.Input > tier.AboveInputTokens {
			rates = tier.Rates
		}
	}
	return t.at(rates), true
}

func (t Tokens) at(r Rates) Micros {
	sum := float64(max(t.Uncached, 0))*r.Input + float64(max(t.CacheRead, 0))*r.CacheRead +
		float64(max(t.CacheWrite, 0))*r.CacheWrite + float64(max(t.Output, 0))*r.Output
	return Micros(math.Round(sum))
}

// CodexImageToolModel names the model a Codex request's image tool bills, the
// selector the executor's usage record uses; internal/runtime/executor
// installs it. Empty means no image tool to check.
var CodexImageToolModel = func(body []byte) string { return "" }

// File is the meter's SQLite file, next to the policy file.
const File = "key-usage.sqlite"

type windowKey struct {
	hash string
	kind Kind
}

// Meter is the sole writer of windows, receipts and the cached price book.
type Meter struct {
	db       *sql.DB
	now      func() time.Time
	mu       sync.Mutex // guards windows and receipts
	windows  map[windowKey]Window
	receipts map[windowKey]Receipt
	saveMu   sync.Mutex // serializes every write to db: Save, Reset, SetPrices
	prices   atomic.Pointer[PriceBook]
}

// afterSnapshot runs in Save between the snapshot and its write; tests use it
// to race a reset against a save.
var afterSnapshot func()

const schema = `
CREATE TABLE IF NOT EXISTS windows (
  key_hash     TEXT NOT NULL,
  kind         TEXT NOT NULL,
  window_id    TEXT NOT NULL,
  started_at   INTEGER NOT NULL, -- Unix nanoseconds
  spent_micros INTEGER NOT NULL,
  PRIMARY KEY (key_hash, kind)
);
CREATE TABLE IF NOT EXISTS receipts (
  key_hash  TEXT NOT NULL,
  kind      TEXT NOT NULL,
  window_id TEXT NOT NULL,
  reset_at  INTEGER NOT NULL, -- Unix nanoseconds
  PRIMARY KEY (key_hash, kind)
);
CREATE TABLE IF NOT EXISTS price_book (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  version     TEXT NOT NULL,
  book        BLOB NOT NULL,
  received_at INTEGER NOT NULL -- Unix nanoseconds
);`

// Open opens or creates the meter's file (mode 0600) and loads its windows,
// receipts and price book. An unreadable file is renamed to
// <file>.bad-<time> and replaced by a new one, so limits count from zero.
func Open(path string) (*Meter, error) {
	m, err := open(path)
	if err == nil {
		return m, nil
	}
	bad := fmt.Sprintf("%s.bad-%s", path, time.Now().UTC().Format("20060102T150405Z"))
	log.WithField("file", path).WithError(err).Errorf("key spend: the window file is unreadable; moving it to %s and starting a new one, so limits count from zero", bad)
	if errRename := os.Rename(path, bad); errRename != nil && !errors.Is(errRename, os.ErrNotExist) {
		return nil, fmt.Errorf("open %s: %w; move it aside: %v", path, err, errRename)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if errRename := os.Rename(path+suffix, bad+suffix); errRename != nil && !errors.Is(errRename, os.ErrNotExist) {
			return nil, fmt.Errorf("move %s aside: %w", path+suffix, errRename)
		}
	}
	return open(path)
}

func open(path string) (*Meter, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if errClose := f.Close(); errClose != nil {
		return nil, errClose
	}
	db, err := sql.Open("sqlite3", "file:"+path+"?_journal_mode=WAL&_synchronous=FULL&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	m := &Meter{db: db, now: time.Now, windows: map[windowKey]Window{}, receipts: map[windowKey]Receipt{}}
	if err = m.load(); err != nil {
		if errClose := db.Close(); errClose != nil {
			log.WithError(errClose).Warn("key spend: close the window file")
		}
		return nil, err
	}
	return m, nil
}

func (m *Meter) load() error {
	if _, err := m.db.Exec(schema); err != nil {
		return fmt.Errorf("create tables: %w", err)
	}
	rows, err := m.db.Query(`SELECT key_hash, kind, window_id, started_at, spent_micros FROM windows`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var hash, kind, id string
		var started, spent int64
		if err = rows.Scan(&hash, &kind, &id, &started, &spent); err != nil {
			_ = rows.Close()
			return err
		}
		if Kind(kind).Valid() && id != "" {
			m.windows[windowKey{hash, Kind(kind)}] = Window{ID: WindowID(id), StartedAt: time.Unix(0, started).UTC(), Spent: Micros(spent)}
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	rows, err = m.db.Query(`SELECT key_hash, kind, window_id, reset_at FROM receipts`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var hash, kind, id string
		var at int64
		if err = rows.Scan(&hash, &kind, &id, &at); err != nil {
			_ = rows.Close()
			return err
		}
		if Kind(kind).Valid() {
			m.receipts[windowKey{hash, Kind(kind)}] = Receipt{WindowID: WindowID(id), At: time.Unix(0, at).UTC()}
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var data []byte
	var received int64
	err = m.db.QueryRow(`SELECT book, received_at FROM price_book WHERE id = 1`).Scan(&data, &received)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	doc, err := DecodePriceBook(data)
	if err != nil {
		return fmt.Errorf("stored price book: %w", err)
	}
	m.prices.Store(newPriceBook(doc, time.Unix(0, received).UTC()))
	return nil
}

// HashKey is the lowercase hex SHA-256 of a client key, the same hash the
// policy file keys its entries by.
func HashKey(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

// Decision is admission's answer for one priced model call.
type Decision struct {
	Standings []Standing
	Refusal   *Refusal
}

type RefusalReason int

const (
	Exhausted RefusalReason = iota + 1
	Unpriced
	Unavailable // no price book yet, or the window file failed to open
)

type Refusal struct {
	Reason   RefusalReason
	Model    string
	Standing Standing
}

// Admit runs after routing with the billing models the call will charge,
// including the Codex image tool's model when that tool is enabled. A key at
// its cap is refused first, then a call to a model without a price.
func (m *Meter) Admit(hash string, limits []Limit, models []string, now time.Time) Decision {
	if len(limits) == 0 {
		return Decision{}
	}
	if m == nil {
		return Decision{Refusal: &Refusal{Reason: Unavailable}}
	}
	standings := m.Standings(hash, limits, now)
	for _, s := range standings {
		if s.Exhausted() {
			return Decision{Standings: standings, Refusal: &Refusal{Reason: Exhausted, Standing: s}}
		}
	}
	book := m.Prices()
	if book == nil {
		return Decision{Standings: standings, Refusal: &Refusal{Reason: Unavailable}}
	}
	for _, model := range models {
		if !book.Priced(model) {
			return Decision{Standings: standings, Refusal: &Refusal{Reason: Unpriced, Model: model}}
		}
	}
	return Decision{Standings: standings}
}

// HandleUsage is the accounting sink Manager.Publish calls inline, so a
// finished call counts before the next admission. It prices the record's
// model; a model without a price costs the book's highest rates. A record
// whose RequestedAt precedes the key's last reset is dropped: it belongs to
// the cleared window. A call that costs nothing (a failure without tokens)
// opens no window.
func (m *Meter) HandleUsage(_ context.Context, record coreusage.Record) {
	if m == nil || record.APIKey == "" {
		return
	}
	cost := m.cost(record)
	if cost <= 0 {
		return
	}
	hash := HashKey(record.APIKey)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for kind := range lengths {
		k := windowKey{hash, kind}
		if r, ok := m.receipts[k]; ok && !record.RequestedAt.IsZero() && record.RequestedAt.Before(r.At) {
			log.WithField("key_hash", hash).WithField("request_id", record.RequestID).
				Info("key spend: dropped a call requested before the key's last reset")
			continue
		}
		w := m.windows[k].At(kind, now)
		if w.ID == "" {
			w = Window{ID: WindowID(uuid.NewString()), StartedAt: now}
		}
		w.Spent += cost
		m.windows[k] = w
	}
}

func (m *Meter) cost(record coreusage.Record) Micros {
	book := m.Prices()
	if book == nil {
		return 0
	}
	detail := coreusage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	b := detail.TokenBreakdown
	// Tokens CPA could not classify are charged at the output rate, the
	// highest one, so they are never free.
	t := Tokens{
		Input: b.Input.TotalTokens, Uncached: b.Input.UncachedTokens,
		CacheRead: b.Input.CacheReadTokens, CacheWrite: b.Input.CacheWriteTokens,
		Output: b.Output.TotalTokens + b.UnclassifiedTokens, ServiceTier: serviceTier(record),
	}
	if c, ok := book.Cost(record.Model, t); ok {
		return c
	}
	c := t.at(book.highest)
	if c > 0 {
		log.WithField("model", record.Model).WithField("request_id", record.RequestID).
			Warn("key spend: the call's model has no price; charged at the book's highest rates")
	}
	return c
}

// serviceTier is the tier the call was billed at: the upstream's answer first.
func serviceTier(r coreusage.Record) string {
	for _, tier := range []string{r.ResponseServiceTier, r.Detail.ResponseServiceTier, r.EffectiveServiceTier, r.ServiceTier} {
		if tier = strings.TrimSpace(tier); tier != "" {
			return tier
		}
	}
	return ""
}

// Standings returns the key's position in each limited window at now.
func (m *Meter) Standings(hash string, limits []Limit, now time.Time) []Standing {
	out := make([]Standing, 0, len(limits))
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range limits {
		out = append(out, Standing{Limit: l, Window: m.windows[windowKey{hash, l.Kind}].At(l.Kind, now), Now: now})
	}
	return out
}

// Windows returns every key's open windows at now, by key hash.
func (m *Meter) Windows(now time.Time) map[string]map[Kind]Window {
	out := map[string]map[Kind]Window{}
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, w := range m.windows {
		if open := w.At(k.kind, now); open.ID != "" {
			if out[k.hash] == nil {
				out[k.hash] = map[Kind]Window{}
			}
			out[k.hash][k.kind] = open
		}
	}
	return out
}

// ErrWindowChanged reports a reset naming a window that is neither the key's
// current one nor the one it last reset.
var ErrWindowChanged = errors.New("the key's window changed since it was read")

// Reset clears the named window and commits the cleared state and its receipt
// before returning. A retry naming the last reset window returns nil and
// leaves a newer window alone; another stale ID returns ErrWindowChanged. A
// failed write leaves memory and the file as they were.
func (m *Meter) Reset(hash string, kind Kind, expected WindowID) error {
	if m == nil {
		return errors.New("key spend meter is unavailable")
	}
	if !kind.Valid() || expected == "" {
		return ErrWindowChanged
	}
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	k := windowKey{hash, kind}
	current := m.windows[k]
	if current.ID != expected {
		if r, ok := m.receipts[k]; ok && r.WindowID == expected {
			return nil
		}
		return ErrWindowChanged
	}
	receipt := Receipt{WindowID: expected, At: m.now()}
	err := m.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM windows WHERE key_hash = ? AND kind = ?`, hash, string(kind)); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO receipts (key_hash, kind, window_id, reset_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (key_hash, kind) DO UPDATE SET window_id = excluded.window_id, reset_at = excluded.reset_at`,
			hash, string(kind), string(expected), receipt.At.UnixNano())
		return err
	})
	if err != nil {
		return fmt.Errorf("save the reset: %w", err)
	}
	delete(m.windows, k)
	m.receipts[k] = receipt
	log.WithField("key_hash", hash).WithField("window_id", expected).WithField("spent_usd", current.Spent.USD()).
		WithField("started_at", current.StartedAt.Format(time.RFC3339)).Info("key spend: window reset")
	return nil
}

// Move gives the key hash to its open windows and reset receipts, as a key
// rotation does, and saves before it returns.
func (m *Meter) Move(from, to string) error {
	if m == nil || from == to {
		return nil
	}
	moved := false
	m.mu.Lock()
	for kind := range lengths {
		old, next := windowKey{from, kind}, windowKey{to, kind}
		if w, ok := m.windows[old]; ok {
			m.windows[next] = w
			delete(m.windows, old)
			moved = true
		}
		if r, ok := m.receipts[old]; ok {
			m.receipts[next] = r
			delete(m.receipts, old)
			moved = true
		}
	}
	m.mu.Unlock()
	if !moved {
		return nil
	}
	return m.Save()
}

// Prices returns the current price book, nil before the first push.
func (m *Meter) Prices() *PriceBook {
	if m == nil {
		return nil
	}
	return m.prices.Load()
}

// SetPrices stores a pushed book and then uses it. A book with the current
// version is a no-op.
func (m *Meter) SetPrices(doc PriceBookDoc) error {
	if m == nil {
		return errors.New("key spend meter is unavailable")
	}
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	if current := m.prices.Load(); current != nil && current.doc.Version == doc.Version {
		return nil
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	now := m.now().UTC()
	if _, err = m.db.Exec(`INSERT INTO price_book (id, version, book, received_at) VALUES (1, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET version = excluded.version, book = excluded.book, received_at = excluded.received_at`,
		doc.Version, data, now.UnixNano()); err != nil {
		return fmt.Errorf("save the price book: %w", err)
	}
	m.prices.Store(newPriceBook(doc, now))
	log.WithField("version", doc.Version).WithField("models", len(doc.Models)).Info("key spend: price book stored")
	return nil
}

// Save writes every window and receipt in one transaction. It holds saveMu
// from the snapshot to the commit, so a reset can't commit in between and be
// overwritten by this older snapshot.
func (m *Meter) Save() error {
	if m == nil {
		return nil
	}
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	type windowRow struct {
		k windowKey
		w Window
	}
	type receiptRow struct {
		k windowKey
		r Receipt
	}
	windows := make([]windowRow, 0, len(m.windows))
	for k, w := range m.windows {
		windows = append(windows, windowRow{k, w})
	}
	receipts := make([]receiptRow, 0, len(m.receipts))
	for k, r := range m.receipts {
		receipts = append(receipts, receiptRow{k, r})
	}
	m.mu.Unlock()
	if afterSnapshot != nil {
		afterSnapshot()
	}
	return m.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM windows`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM receipts`); err != nil {
			return err
		}
		for _, row := range windows {
			if _, err := tx.Exec(`INSERT INTO windows (key_hash, kind, window_id, started_at, spent_micros) VALUES (?, ?, ?, ?, ?)`,
				row.k.hash, string(row.k.kind), string(row.w.ID), row.w.StartedAt.UnixNano(), int64(row.w.Spent)); err != nil {
				return err
			}
		}
		for _, row := range receipts {
			if _, err := tx.Exec(`INSERT INTO receipts (key_hash, kind, window_id, reset_at) VALUES (?, ?, ?, ?)`,
				row.k.hash, string(row.k.kind), string(row.r.WindowID), row.r.At.UnixNano()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *Meter) inTx(fn func(*sql.Tx) error) error {
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

// Run saves every interval until ctx ends, then saves once more and returns.
// A failed save is logged and retried at the next tick.
func (m *Meter) Run(ctx context.Context, every time.Duration) {
	if m == nil {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := m.Save(); err != nil {
				log.WithError(err).Error("key spend: save failed; retrying at the next tick")
			}
		case <-ctx.Done():
			if err := m.Save(); err != nil {
				log.WithError(err).Error("key spend: final save failed; spend since the last save is lost")
			}
			return
		}
	}
}
