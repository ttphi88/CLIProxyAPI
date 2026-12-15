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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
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

// plus adds a non-negative amount and stops at the largest Micros instead of wrapping.
func (m Micros) plus(n Micros) Micros {
	if n > math.MaxInt64-m {
		return math.MaxInt64
	}
	return m + n
}

// MicrosFromUSD converts dollars to micro-dollars, rounded to the nearest one.
func MicrosFromUSD(usd float64) Micros { return Micros(math.Round(usd * 1e6)) }

// USD converts micro-dollars to dollars.
func (m Micros) USD() float64 { return float64(m) / 1e6 }

// WindowID identifies one opened window, so a reset names the window it clears.
type WindowID string

// Window is one key's spend in one kind. A zero ID is a closed window.
// Floor is the end of the window this one replaced: a call requested before
// it belongs to that expired week and isn't charged. Unpriced lists the
// models the window charged at the book's highest rates.
type Window struct {
	ID        WindowID
	StartedAt time.Time
	Spent     Micros
	Floor     time.Time
	Unpriced  []string
}

// maxUnpriced bounds a window's list of unpriced model names.
const maxUnpriced = 32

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

// maxRate bounds a rate, in USD per million tokens, so a call's cost stays far
// from the int64 limit.
const maxRate = 1_000_000

// The wire forms of the book's rates: pointers, so a missing rate object or
// field is an error instead of a zero price.
type wireRates struct {
	Input      *float64 `json:"input"`
	Output     *float64 `json:"output"`
	CacheRead  *float64 `json:"cache_read"`
	CacheWrite *float64 `json:"cache_write"`
}

type wireTier struct {
	AboveInputTokens int64      `json:"above_input_tokens"`
	Rates            *wireRates `json:"usd_per_1m"`
}

type wireTariff struct {
	Rates        *wireRates `json:"usd_per_1m"`
	ContextTiers []wireTier `json:"context_tiers"`
}

type wireModel struct {
	wireTariff
	ServiceTiers map[string]wireTariff `json:"service_tiers"`
}

type wireBook struct {
	Version string               `json:"version"`
	Models  map[string]wireModel `json:"models"`
}

func (w *wireRates) rates() (Rates, error) {
	if w == nil {
		return Rates{}, errors.New("usd_per_1m is required")
	}
	for name, v := range map[string]*float64{"input": w.Input, "output": w.Output, "cache_read": w.CacheRead, "cache_write": w.CacheWrite} {
		if v == nil {
			return Rates{}, fmt.Errorf("usd_per_1m.%s is required", name)
		}
	}
	return Rates{Input: *w.Input, Output: *w.Output, CacheRead: *w.CacheRead, CacheWrite: *w.CacheWrite}, nil
}

func (w wireTariff) tariff() (Tariff, error) {
	rates, err := w.Rates.rates()
	if err != nil {
		return Tariff{}, err
	}
	t := Tariff{Rates: rates}
	for _, tier := range w.ContextTiers {
		tierRates, errTier := tier.Rates.rates()
		if errTier != nil {
			return Tariff{}, fmt.Errorf("context tier above %d: %w", tier.AboveInputTokens, errTier)
		}
		t.ContextTiers = append(t.ContextTiers, ContextTier{AboveInputTokens: tier.AboveInputTokens, Rates: tierRates})
	}
	return t, nil
}

// DecodePriceBook parses and validates a pushed book. Unknown fields and
// anything after the JSON value are refused; every tariff needs all four
// rates, each finite, not negative and at most maxRate; context tiers
// ascend, names are trimmed and service tiers lowercase.
func DecodePriceBook(data []byte) (PriceBookDoc, error) {
	var wire wireBook
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return PriceBookDoc{}, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return PriceBookDoc{}, errors.New("unexpected content after the price book")
	}
	doc := PriceBookDoc{Version: wire.Version}
	if wire.Models != nil {
		doc.Models = make(map[string]ModelPrice, len(wire.Models))
	}
	for name, model := range wire.Models {
		base, err := model.tariff()
		if err != nil {
			return PriceBookDoc{}, fmt.Errorf("model %q: %w", name, err)
		}
		price := ModelPrice{Tariff: base}
		for tier, wt := range model.ServiceTiers {
			t, errTier := wt.tariff()
			if errTier != nil {
				return PriceBookDoc{}, fmt.Errorf("model %q service tier %q: %w", name, tier, errTier)
			}
			if price.ServiceTiers == nil {
				price.ServiceTiers = map[string]Tariff{}
			}
			price.ServiceTiers[tier] = t
		}
		doc.Models[name] = price
	}
	if doc.Version == "" || len(doc.Version) > maxVersionLength || strings.TrimSpace(doc.Version) != doc.Version {
		return PriceBookDoc{}, fmt.Errorf("version must be 1..%d characters without surrounding spaces", maxVersionLength)
	}
	if len(doc.Models) == 0 {
		return PriceBookDoc{}, errors.New("models must price at least one model")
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
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > maxRate {
			return fmt.Errorf("rates must be finite, not negative and at most %d", maxRate)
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
	if sum >= math.MaxInt64 { // float64(MaxInt64) is 2^63, one past the largest int64
		return math.MaxInt64
	}
	return Micros(math.Round(sum))
}

const CodexDefaultImageToolModel = "gpt-image-2"

// CodexImageToolModel returns the billing model and whether the request
// includes the tool. Usage reports still need a default for injected tools.
func CodexImageToolModel(body []byte) (string, bool) {
	for _, tool := range ojson.GetBytesNoCopy(body, "tools").Array() {
		if tool.Get("type").String() != "image_generation" {
			continue
		}
		if model := strings.TrimSpace(tool.Get("model").String()); model != "" {
			return strings.Clone(model), true
		}
		return CodexDefaultImageToolModel, true
	}
	return CodexDefaultImageToolModel, false
}

// File is the meter's SQLite file, next to the policy file.
const File = "key-usage.sqlite"

type windowKey struct {
	hash string
	kind Kind
}

// Ownership. Windows and receipts are keyed by the hash that owns them. A key
// hash owns its own windows, except during a life: from the rotation that
// took the hash away (Retired) until the hash is issued again as a key
// (Until; zero while it isn't), its records and admissions use Owner's
// windows, the hash of the key the spend went to. A record requested during
// the life, however late it arrives, stays with that life's owner; one
// requested before Floors[kind] belongs to a week that had ended or been
// reset when the windows were joined, and is not charged. Every member of a
// rotation chain points at the chain's current key, so there are no hops. A
// life ends a week after its last day; the hash then owns itself again.
type life struct {
	Owner   string             `json:"owner"`
	Retired time.Time          `json:"retired"`
	Until   time.Time          `json:"until"`
	Joined  time.Time          `json:"joined"` // when its spend last joined Owner's windows
	Floors  map[Kind]time.Time `json:"floors"`
}

// over reports whether a record that resolves through the life could still
// matter at now: a week after the life's last day it can't.
func (l life) over(now time.Time) bool {
	last := l.Until
	if last.IsZero() {
		last = l.Retired
	}
	return !now.Before(last.Add(longestWindow()))
}

func longestWindow() time.Duration {
	longest := time.Duration(0)
	for _, l := range lengths {
		longest = max(longest, l)
	}
	return longest
}

// ErrUnavailable reports a meter that could not be opened.
var ErrUnavailable = errors.New("key spend meter is unavailable")

// Meter is the sole writer of windows, receipts, lives and the cached price book.
type Meter struct {
	db       *sql.DB
	now      func() time.Time
	mu       sync.Mutex // guards windows, receipts and lives
	windows  map[windowKey]Window
	receipts map[windowKey]Receipt
	lives    map[string][]life // by key hash, oldest first
	saveMu   sync.Mutex        // serializes every write to db: Save, Reset, SetPrices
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
  floor_at     INTEGER NOT NULL DEFAULT 0, -- Unix nanoseconds; 0 is none
  unpriced     TEXT NOT NULL DEFAULT '[]', -- JSON array of model names
  PRIMARY KEY (key_hash, kind)
);
CREATE TABLE IF NOT EXISTS lives (
  key_hash TEXT PRIMARY KEY,
  lives    TEXT NOT NULL -- JSON array, oldest first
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

// errUnreadable marks a file whose contents can't be read: SQLite reports it
// corrupt or not a database, or a row doesn't scan.
var errUnreadable = errors.New("the window file's contents are unreadable")

func unreadable(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", errUnreadable, err)
}

// Open opens or creates the meter's file (mode 0600) and loads its windows,
// receipts, lives and price book. A file whose contents are unreadable is
// renamed to <file>.bad-<time> and replaced by a new one, so limits count
// from zero. Any other error (a permission, a lock) is returned with the file
// left as it is; keys with a weekly limit then get 503. A stored book this
// build can't decode is dropped with an error log, keeping the windows.
func Open(path string) (*Meter, error) {
	m, err := open(path)
	if err == nil {
		return m, nil
	}
	if !errors.Is(err, errUnreadable) {
		return nil, err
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
	m := &Meter{db: db, now: time.Now, windows: map[windowKey]Window{}, receipts: map[windowKey]Receipt{}, lives: map[string][]life{}}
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
		return fmt.Errorf("create tables: %w", sqliteCorrupt(err))
	}
	rows, err := m.db.Query(`SELECT key_hash, kind, window_id, started_at, spent_micros, floor_at, unpriced FROM windows`)
	if err != nil {
		return sqliteCorrupt(err)
	}
	for rows.Next() {
		var hash, kind, id, unpriced string
		var started, spent, floor int64
		if err = rows.Scan(&hash, &kind, &id, &started, &spent, &floor, &unpriced); err != nil {
			_ = rows.Close()
			return unreadable(err)
		}
		w := Window{ID: WindowID(id), StartedAt: time.Unix(0, started).UTC(), Spent: Micros(spent)}
		if floor != 0 {
			w.Floor = time.Unix(0, floor).UTC()
		}
		if err = json.Unmarshal([]byte(unpriced), &w.Unpriced); err != nil {
			_ = rows.Close()
			return unreadable(fmt.Errorf("unpriced models: %w", err))
		}
		if len(w.Unpriced) == 0 {
			w.Unpriced = nil
		}
		if Kind(kind).Valid() && id != "" {
			m.windows[windowKey{hash, Kind(kind)}] = w
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return sqliteCorrupt(err)
	}
	rows, err = m.db.Query(`SELECT key_hash, kind, window_id, reset_at FROM receipts`)
	if err != nil {
		return sqliteCorrupt(err)
	}
	for rows.Next() {
		var hash, kind, id string
		var at int64
		if err = rows.Scan(&hash, &kind, &id, &at); err != nil {
			_ = rows.Close()
			return unreadable(err)
		}
		if Kind(kind).Valid() {
			m.receipts[windowKey{hash, Kind(kind)}] = Receipt{WindowID: WindowID(id), At: time.Unix(0, at).UTC()}
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return sqliteCorrupt(err)
	}
	rows, err = m.db.Query(`SELECT key_hash, lives FROM lives`)
	if err != nil {
		return sqliteCorrupt(err)
	}
	for rows.Next() {
		var hash, data string
		var lives []life
		if err = rows.Scan(&hash, &data); err != nil {
			_ = rows.Close()
			return unreadable(err)
		}
		if err = json.Unmarshal([]byte(data), &lives); err != nil {
			_ = rows.Close()
			return unreadable(fmt.Errorf("lives: %w", err))
		}
		m.lives[hash] = lives
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return sqliteCorrupt(err)
	}
	var data []byte
	var received int64
	err = m.db.QueryRow(`SELECT book, received_at FROM price_book WHERE id = 1`).Scan(&data, &received)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return sqliteCorrupt(err)
	}
	doc, err := DecodePriceBook(data)
	if err != nil {
		log.WithError(err).Error("key spend: the stored price book can't be read by this build; keys with a weekly limit get 503 until CPAMP pushes prices again")
		return nil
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
	Standing *Standing
	Refusal  *Refusal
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
func (m *Meter) Admit(hash string, limit *Limit, models []string, now time.Time) Decision {
	if limit == nil {
		return Decision{}
	}
	if m == nil {
		return Decision{Refusal: &Refusal{Reason: Unavailable}}
	}
	standing := m.Standing(hash, *limit, now)
	if standing.Exhausted() {
		return Decision{Refusal: &Refusal{Reason: Exhausted, Standing: standing}}
	}
	if !m.CanCount() {
		return Decision{Refusal: &Refusal{Reason: Unavailable}}
	}
	book := m.Prices()
	for _, model := range models {
		if !book.Priced(model) {
			return Decision{Refusal: &Refusal{Reason: Unpriced, Model: model}}
		}
	}
	return Decision{Standing: &standing}
}

// HandleUsage is the accounting sink Manager.Publish calls inline, so a
// finished call counts before the next admission. It prices the record's
// model; a model without a price costs the book's highest rates and is listed
// in the window. The record is charged to the windows its key hash used when
// the record was requested (ownerLocked). A record is dropped when its
// RequestedAt precedes the owner's last reset, the end of an expired window
// (it belongs to that week) or the record's life floor; a record requested
// in the current week before the first charge opened the window counts. A
// record that reaches the owner through a life is held to the owner's
// fences set after the life joined it, and to the life's floors for before.
// A call that costs nothing (a failure without tokens) opens no window.
func (m *Meter) HandleUsage(_ context.Context, record coreusage.Record) {
	if m == nil || record.APIKey == "" {
		return
	}
	cost, unpriced := m.cost(record)
	if cost <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	hash, l := m.ownerLocked(HashKey(record.APIKey), record.RequestedAt, now)
	requestedBefore := func(t time.Time) bool {
		return !record.RequestedAt.IsZero() && !t.IsZero() && record.RequestedAt.Before(t)
	}
	// An owner's fence from before the record's life joined it (a reset, or
	// a window that ended) was the owner's own; the life's floors stand for
	// the life's side of that time.
	applies := func(fence time.Time) bool { return l == nil || fence.After(l.Joined) }
	drop := func(why string) {
		log.WithField("key_hash", hash).WithField("request_id", record.RequestID).Info("key spend: dropped a call requested before " + why)
	}
	for kind := range lengths {
		k := windowKey{hash, kind}
		if l != nil && requestedBefore(l.Floors[kind]) {
			drop("its rotated key's window ended or was reset")
			continue
		}
		if r, ok := m.receipts[k]; ok && applies(r.At) && requestedBefore(r.At) {
			drop("the key's last reset")
			continue
		}
		stored := m.windows[k]
		w := stored.At(kind, now)
		if w.ID == "" {
			var floor time.Time
			if stored.ID != "" {
				floor = stored.ResetsAt(kind)
			}
			if applies(floor) && requestedBefore(floor) {
				drop("its window expired")
				continue
			}
			w = Window{ID: WindowID(uuid.NewString()), StartedAt: now, Floor: floor}
		} else if applies(w.Floor) && requestedBefore(w.Floor) {
			drop("the previous window expired")
			continue
		}
		w.Spent = w.Spent.plus(cost)
		w.Unpriced = withUnpriced(w.Unpriced, unpriced)
		m.windows[k] = w
	}
}

// ownerLocked is the one answer to "whose windows does this key hash use":
// admission, standings and resets ask it at now, a usage record at the time
// it was requested (zero: now). It returns the owning hash and the life the
// answer came through, nil when the hash uses its own windows.
func (m *Meter) ownerLocked(hash string, at, now time.Time) (string, *life) {
	lives := m.lives[hash]
	for i := range lives {
		if lives[i].over(now) {
			continue
		}
		if lives[i].Until.IsZero() || (!at.IsZero() && at.Before(lives[i].Until)) {
			return lives[i].Owner, &lives[i]
		}
	}
	return hash, nil
}

// withUnpriced returns names with model added once, as a new slice so a
// Standing already handed out never changes.
func withUnpriced(names []string, model string) []string {
	if model == "" || slices.Contains(names, model) || len(names) >= maxUnpriced {
		return names
	}
	return append(slices.Clone(names), model)
}

// cost prices the record, and names its model when the book has no price for it.
func (m *Meter) cost(record coreusage.Record) (Micros, string) {
	book := m.Prices()
	if book == nil {
		return 0, ""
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
		return c, ""
	}
	c := t.at(book.highest)
	if c > 0 {
		log.WithField("model", record.Model).WithField("request_id", record.RequestID).
			Warn("key spend: the call's model has no price; charged at the book's highest rates")
	}
	return c, strings.TrimSpace(record.Model)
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

// Standing returns the key's current spend against the limit.
func (m *Meter) Standing(hash string, limit Limit, now time.Time) Standing {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner, _ := m.ownerLocked(hash, now, now)
	window := m.windows[windowKey{owner, limit.Kind}].At(limit.Kind, now)
	return Standing{Limit: limit, Window: window, Now: now}
}

// Windows returns the open windows at now by owning hash: a hash rotated
// away has none of its own.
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
		return ErrUnavailable
	}
	if !kind.Valid() || expected == "" {
		return ErrWindowChanged
	}
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	hash, _ = m.ownerLocked(hash, m.now(), m.now())
	k := windowKey{hash, kind}
	current := m.windows[k].At(kind, m.now()) // an expired window is no longer the key's current one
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

// Move rotates a key: from's spend goes to to, and to becomes the hash every
// member of from's chain points at. from starts a life owned by to, so its
// records requested before it was rotated away, however late they arrive,
// are charged to to; to, if it was itself rotated away earlier, is a key
// again. joinWindows gives to one window per kind. Each side's fence stays
// with that side's records: from's on its life, to's on the window. It saves
// before it returns; a failed save leaves the change in memory for the next.
func (m *Meter) Move(from, to string) error {
	if m == nil {
		return ErrUnavailable
	}
	if from == to {
		return nil
	}
	m.mu.Lock()
	now := m.now()
	m.issueLocked(from, now) // from is the key being rotated: it uses its own windows
	group, _ := m.ownerLocked(to, now, now)
	m.issueLocked(to, now)
	movedFences, keptFences := map[Kind]time.Time{}, map[Kind]time.Time{}
	for kind := range lengths {
		moved := m.takeLocked(windowKey{from, kind}, now)
		var kept joinSide
		if group != from {
			kept = m.takeLocked(windowKey{group, kind}, now)
		}
		movedFences[kind], keptFences[kind] = moved.fence, kept.fence
		if w := joinWindows(kind, now, moved.window, kept.window); w.ID != "" {
			m.windows[windowKey{to, kind}] = w
		}
		if kept.receipt.WindowID != "" {
			m.receipts[windowKey{to, kind}] = kept.receipt
		}
	}
	for _, lives := range m.lives {
		for i := range lives {
			switch {
			case lives[i].Owner == from:
				lives[i].Floors = withFences(lives[i].Floors, movedFences, lives[i].Joined)
			case lives[i].Owner == group && group != to:
				lives[i].Floors = withFences(lives[i].Floors, keptFences, lives[i].Joined)
			default:
				continue
			}
			lives[i].Owner, lives[i].Joined = to, now
		}
	}
	m.lives[from] = append(m.lives[from], life{Owner: to, Retired: now, Joined: now, Floors: movedFences})
	m.mu.Unlock()
	return m.Save()
}

// Issue records that hash became a key again (a key created with a value
// that was rotated away): records it makes from now on use its own windows,
// while those requested before stay with the key its old spend went to. It
// saves before it returns.
func (m *Meter) Issue(hash string) error {
	if m == nil {
		return ErrUnavailable
	}
	m.mu.Lock()
	changed := m.issueLocked(hash, m.now())
	m.mu.Unlock()
	if !changed {
		return nil
	}
	return m.Save()
}

// issueLocked ends hash's current life at now and reports whether it had one.
func (m *Meter) issueLocked(hash string, now time.Time) bool {
	lives := m.lives[hash]
	if n := len(lives); n > 0 && lives[n-1].Until.IsZero() && !lives[n-1].over(now) {
		lives[n-1].Until = now
		return true
	}
	return false
}

// joinSide is what one hash brings to a rotation in one kind: its stored
// window, its last reset, and the fence below which its own records are not
// charged (an expired window's end, an open window's floor, or the reset).
type joinSide struct {
	window  Window
	receipt Receipt
	fence   time.Time
}

// takeLocked removes k's window and receipt and returns them with k's fence.
func (m *Meter) takeLocked(k windowKey, now time.Time) joinSide {
	side := joinSide{window: m.windows[k], receipt: m.receipts[k]}
	delete(m.windows, k)
	delete(m.receipts, k)
	if side.window.ID != "" {
		if side.window.At(k.kind, now).ID == "" {
			side.fence = side.window.ResetsAt(k.kind)
		} else {
			side.fence = side.window.Floor
		}
	}
	if side.receipt.At.After(side.fence) {
		side.fence = side.receipt.At
	}
	return side
}

// withFences raises a life's floors to the fences its old owner set after
// the life joined it; a fence from before was the old owner's own.
func withFences(floors, fences map[Kind]time.Time, joined time.Time) map[Kind]time.Time {
	out := make(map[Kind]time.Time, len(floors)+len(fences))
	for k, v := range floors {
		out[k] = v
	}
	for k, v := range fences {
		if v.After(joined) && v.After(out[k]) {
			out[k] = v
		}
	}
	return out
}

// joinWindows gives the new owner one window from the rotated key's (moved)
// and the one it already had (kept). Both open add up in the older; else the
// open one, or kept to fence the new owner's own late records. The moved
// side's fence goes with the rotated hash's life, not on the window, so it
// never drops a record of the new owner's own.
func joinWindows(kind Kind, now time.Time, moved, kept Window) Window {
	movedOpen, keptOpen := moved.At(kind, now).ID != "", kept.At(kind, now).ID != ""
	switch {
	case movedOpen && keptOpen:
		base, other := kept, moved
		if moved.StartedAt.Before(kept.StartedAt) {
			base, other = moved, kept
		}
		base.Spent = base.Spent.plus(other.Spent)
		for _, name := range other.Unpriced {
			base.Unpriced = withUnpriced(base.Unpriced, name)
		}
		base.Floor = kept.Floor
		return base
	case movedOpen:
		moved.Floor = time.Time{}
		if kept.ID != "" {
			moved.Floor = kept.ResetsAt(kind)
		}
		return moved
	default:
		return kept
	}
}

// CanCount reports whether the meter can count spend: it is open and holds
// a price book, which names at least one model. Admission, the usage
// endpoints and management all ask it.
func (m *Meter) CanCount() bool { return m.Prices() != nil }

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
		return ErrUnavailable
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

// Save writes every window, receipt and life in one transaction, dropping
// the lives that are over. It holds saveMu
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
	now := m.now()
	lives := make(map[string][]byte, len(m.lives))
	for hash, list := range m.lives {
		list = slices.DeleteFunc(list, func(l life) bool { return l.over(now) })
		if len(list) == 0 {
			delete(m.lives, hash)
			continue
		}
		m.lives[hash] = list
		data, err := json.Marshal(list)
		if err != nil {
			m.mu.Unlock()
			return err
		}
		lives[hash] = data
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
		if _, err := tx.Exec(`DELETE FROM lives`); err != nil {
			return err
		}
		for _, row := range windows {
			var floor int64
			if !row.w.Floor.IsZero() {
				floor = row.w.Floor.UnixNano()
			}
			unpriced, err := json.Marshal(row.w.Unpriced)
			if err != nil {
				return err
			}
			if row.w.Unpriced == nil {
				unpriced = []byte("[]")
			}
			if _, err = tx.Exec(`INSERT INTO windows (key_hash, kind, window_id, started_at, spent_micros, floor_at, unpriced) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				row.k.hash, string(row.k.kind), string(row.w.ID), row.w.StartedAt.UnixNano(), int64(row.w.Spent), floor, string(unpriced)); err != nil {
				return err
			}
		}
		for hash, data := range lives {
			if _, err := tx.Exec(`INSERT INTO lives (key_hash, lives) VALUES (?, ?)`, hash, string(data)); err != nil {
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
