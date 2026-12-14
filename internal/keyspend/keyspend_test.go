package keyspend

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

var t0 = time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)

// clock is a controllable now for the meter.
type clock struct{ at time.Time }

func (c *clock) now() time.Time { return c.at }

// book prices "m" at $1/M input, $2/M output, $0.5/M cache read, $3/M cache write.
func book() PriceBookDoc {
	return PriceBookDoc{Version: "v1", Models: map[string]ModelPrice{
		"m": {Tariff: Tariff{Rates: Rates{Input: 1, Output: 2, CacheRead: 0.5, CacheWrite: 3}}},
	}}
}

func openMeter(t *testing.T, path string, c *clock) *Meter {
	t.Helper()
	m, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = m.db.Close() })
	m.now = c.now
	return m
}

// call is a usage record for key k on model "m": 1000 uncached input and 500 output tokens.
func call(k string, requested time.Time) coreusage.Record {
	return coreusage.Record{APIKey: k, Model: "m", Provider: "codex", RequestedAt: requested,
		Detail: coreusage.Detail{InputTokens: 1000, OutputTokens: 500, TotalTokens: 1500}}
}

// 1000 × $1/M + 500 × $2/M = 1000 + 1000 micro-dollars.
const callCost = Micros(2000)

var weeklyCap = []Limit{{Kind: Weekly, Cap: 5000}}

func standing(t *testing.T, m *Meter, key string) Standing {
	t.Helper()
	s := m.Standings(HashKey(key), weeklyCap, m.now())
	if len(s) != 1 {
		t.Fatalf("standings: %d, want 1", len(s))
	}
	return s[0]
}

func TestWindowOpensOnFirstChargeAndExpiresAfterSevenDays(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	if s := standing(t, m, "k"); s.ID != "" || s.Spent != 0 || !s.ResetsAt().Equal(t0.Add(7*24*time.Hour)) {
		t.Fatalf("before any call: %+v, want no window resetting a full week from now", s)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	c.at = t0.Add(time.Hour)
	m.HandleUsage(t.Context(), call("k", c.at))
	s := standing(t, m, "k")
	if s.ID == "" || !s.StartedAt.Equal(t0) || s.Spent != 2*callCost {
		t.Fatalf("after two calls: %+v, want a window from %s with %d", s, t0, 2*callCost)
	}
	if !s.ResetsAt().Equal(t0.Add(7 * 24 * time.Hour)) {
		t.Fatalf("resets at %s, want %s", s.ResetsAt(), t0.Add(7*24*time.Hour))
	}
	first := s.ID
	c.at = t0.Add(7 * 24 * time.Hour) // the reset instant closes the window
	if s := standing(t, m, "k"); s.ID != "" || s.Spent != 0 {
		t.Fatalf("at the reset: %+v, want a closed window", s)
	}
	m.HandleUsage(t.Context(), call("k", c.at))
	s = standing(t, m, "k")
	if s.ID == "" || s.ID == first || !s.StartedAt.Equal(c.at) || s.Spent != callCost {
		t.Fatalf("after the reset: %+v, want a new window from %s with %d", s, c.at, callCost)
	}
}

func TestAdmitRefusesAtTheCapAndUnpricedModels(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	if d := m.Admit(HashKey("k"), weeklyCap, []string{"m"}, t0); d.Refusal == nil || d.Refusal.Reason != Unavailable {
		t.Fatalf("without a price book: %+v, want Unavailable", d.Refusal)
	}
	if d := m.Admit(HashKey("k"), nil, []string{"unpriced"}, t0); d.Refusal != nil {
		t.Fatalf("a key without limits: %+v, want admitted", d.Refusal)
	}
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	if d := m.Admit(HashKey("k"), weeklyCap, []string{"m(high)"}, t0); d.Refusal != nil {
		t.Fatalf("a priced model with a thinking suffix: %+v, want admitted", d.Refusal)
	}
	if d := m.Admit(HashKey("k"), weeklyCap, []string{"m", "session-phi/m"}, t0); d.Refusal == nil || d.Refusal.Reason != Unpriced || d.Refusal.Model != "session-phi/m" {
		t.Fatalf("a prefixed name the book lacks: %+v, want Unpriced session-phi/m", d.Refusal)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	m.HandleUsage(t.Context(), call("k", t0))
	if d := m.Admit(HashKey("k"), weeklyCap, []string{"m"}, t0); d.Refusal != nil {
		t.Fatalf("at 4000 of 5000: %+v, want admitted", d.Refusal)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	d := m.Admit(HashKey("k"), weeklyCap, []string{"m"}, t0)
	if d.Refusal == nil || d.Refusal.Reason != Exhausted || d.Refusal.Standing.Spent != 3*callCost {
		t.Fatalf("at 6000 of 5000: %+v, want Exhausted", d.Refusal)
	}
}

func TestResetCommitsBeforeItAnswers(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
	id := standing(t, m, "k").ID
	c.at = t0.Add(time.Minute)
	if err := m.Reset(HashKey("k"), Weekly, id); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	// No Save after the reset: the file alone must hold the cleared window
	// and the receipt.
	reopened := openMeter(t, path, c)
	if s := standing(t, reopened, "k"); s.ID != "" || s.Spent != 0 {
		t.Fatalf("the file after Reset: %+v, want the window cleared", s)
	}
	if err := reopened.Reset(HashKey("k"), Weekly, id); err != nil {
		t.Fatalf("a retried reset on the reopened file: %v, want nil from the stored receipt", err)
	}
}

// A reset whose write fails answers the error and leaves the window as it
// was, so the dashboard and CPA agree; a reset that answered before its
// write could not report it.
func TestResetReportsAFailedWrite(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	before := standing(t, m, "k")
	if err := m.db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.Reset(HashKey("k"), Weekly, before.ID); err == nil {
		t.Fatal("Reset with a closed file answered nil, want the write error")
	}
	if s := standing(t, m, "k"); !reflect.DeepEqual(s.Window, before.Window) {
		t.Fatalf("after a failed reset: %+v, want %+v kept", s.Window, before.Window)
	}
}

func TestRetriedResetKeepsTheNewerWindow(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	old := standing(t, m, "k").ID
	c.at = t0.Add(time.Minute)
	if err := m.Reset(HashKey("k"), Weekly, old); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	// The reply was lost; the key made a call that opened a new window.
	c.at = t0.Add(2 * time.Minute)
	m.HandleUsage(t.Context(), call("k", c.at))
	fresh := standing(t, m, "k")
	if fresh.ID == "" || fresh.ID == old || fresh.Spent != callCost {
		t.Fatalf("after the reset and a call: %+v, want a new window with %d", fresh, callCost)
	}
	if err := m.Reset(HashKey("k"), Weekly, old); err != nil {
		t.Fatalf("the retried reset: %v, want nil", err)
	}
	if s := standing(t, m, "k"); s.ID != fresh.ID || s.Spent != callCost {
		t.Fatalf("after the retried reset: %+v, want the new window %s with %d kept", s, fresh.ID, callCost)
	}
	if err := m.Reset(HashKey("k"), Weekly, "stale"); !errors.Is(err, ErrWindowChanged) {
		t.Fatalf("a stale ID: %v, want ErrWindowChanged", err)
	}
	if err := m.Reset(HashKey("k"), Weekly, ""); !errors.Is(err, ErrWindowChanged) {
		t.Fatalf("an empty ID: %v, want ErrWindowChanged", err)
	}
}

func TestCallRequestedBeforeTheResetIsNotCharged(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	c.at = t0.Add(time.Minute)
	if err := m.Reset(HashKey("k"), Weekly, standing(t, m, "k").ID); err != nil {
		t.Fatal(err)
	}
	c.at = t0.Add(2 * time.Minute)
	m.HandleUsage(t.Context(), call("k", t0.Add(30*time.Second))) // in flight across the reset
	if s := standing(t, m, "k"); s.ID != "" {
		t.Fatalf("a call requested before the reset: %+v, want no window", s)
	}
	m.HandleUsage(t.Context(), call("k", c.at))
	if s := standing(t, m, "k"); s.Spent != callCost {
		t.Fatalf("a call after the reset: %+v, want %d", s, callCost)
	}
}

// A save that took its snapshot before a reset must not write the cleared
// window back: Save holds saveMu from snapshot to commit, so the reset waits.
func TestSaveSnapshotBeforeResetNeverWritesOldSpendBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	id := standing(t, m, "k").ID

	snapshotted, release := make(chan struct{}), make(chan struct{})
	afterSnapshot = func() { close(snapshotted); <-release }
	t.Cleanup(func() { afterSnapshot = nil })
	saveDone := make(chan error, 1)
	go func() { saveDone <- m.Save() }()
	<-snapshotted
	afterSnapshot = nil

	resetDone := make(chan error, 1)
	go func() { resetDone <- m.Reset(HashKey("k"), Weekly, id) }()
	select {
	case err := <-resetDone:
		// Without the save lock the reset commits now and the save below
		// writes the old window back; the check after the reopen catches it.
		close(release)
		if err != nil {
			t.Fatalf("Reset: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		close(release) // the reset waits for the save, as it must
		if err := <-resetDone; err != nil {
			t.Fatalf("Reset: %v", err)
		}
	}
	if err := <-saveDone; err != nil {
		t.Fatalf("Save: %v", err)
	}
	reopened := openMeter(t, path, c)
	if s := standing(t, reopened, "k"); s.ID != "" || s.Spent != 0 {
		t.Fatalf("the file after a save raced a reset: %+v, want the window cleared", s)
	}
}

func TestSaveAndReopenKeepWindowsAndPrices(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	before := standing(t, m, "k")
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
	reopened := openMeter(t, path, c)
	if after := standing(t, reopened, "k"); !reflect.DeepEqual(after.Window, before.Window) {
		t.Fatalf("after a reopen: %+v, want %+v", after.Window, before.Window)
	}
	if b := reopened.Prices(); b == nil || b.Version() != "v1" || !b.Priced("m") {
		t.Fatalf("after a reopen the price book is %+v, want v1 pricing m", b)
	}
}

func TestSetPricesSameVersionIsANoOp(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	c.at = t0.Add(time.Hour)
	again := book()
	again.Models["other"] = ModelPrice{}
	if err := m.SetPrices(again); err != nil {
		t.Fatal(err)
	}
	if b := m.Prices(); !b.ReceivedAt().Equal(t0) || b.Priced("other") {
		t.Fatalf("a repeated version replaced the book (received %s)", b.ReceivedAt())
	}
}

func TestMoveGivesTheWindowToTheNewHash(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("old", t0))
	before := standing(t, m, "old")
	if err := m.Move(HashKey("old"), HashKey("new")); err != nil {
		t.Fatal(err)
	}
	if s := standing(t, m, "new"); !reflect.DeepEqual(s.Window, before.Window) {
		t.Fatalf("the new key: %+v, want %+v", s.Window, before.Window)
	}
	// The old hash uses the new key's windows, so admission and charging agree on it.
	if s := standing(t, m, "old"); !reflect.DeepEqual(s.Window, before.Window) {
		t.Fatalf("the old key reads %+v, want the new key's window %+v", s.Window, before.Window)
	}
	if _, has := m.Windows(c.at)[HashKey("old")]; has {
		t.Fatal("the old hash still owns a window")
	}
	reopened := openMeter(t, path, c) // Move saves before it returns
	if s := standing(t, reopened, "new"); !reflect.DeepEqual(s.Window, before.Window) {
		t.Fatalf("the file after Move: %+v, want %+v", s.Window, before.Window)
	}
}

func TestUnreadableFileIsMovedAside(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	if err := writeFile(path, "not a database"); err != nil {
		t.Fatal(err)
	}
	m, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = m.db.Close() })
	matches, _ := filepath.Glob(path + ".bad-*")
	if len(matches) != 1 {
		t.Fatalf("moved-aside files: %v, want one", matches)
	}
}

func TestCostSelectsServiceAndContextTiers(t *testing.T) {
	b := newPriceBook(PriceBookDoc{Version: "v", Models: map[string]ModelPrice{
		"gpt": {
			Tariff: Tariff{
				Rates:        Rates{Input: 2, Output: 10, CacheRead: 0.2, CacheWrite: 0},
				ContextTiers: []ContextTier{{AboveInputTokens: 272000, Rates: Rates{Input: 4, Output: 15, CacheRead: 0.4}}},
			},
			ServiceTiers: map[string]Tariff{"priority": {
				Rates:        Rates{Input: 5, Output: 25, CacheRead: 0.5},
				ContextTiers: []ContextTier{{AboveInputTokens: 272000, Rates: Rates{Input: 10, Output: 37.5, CacheRead: 1}}},
			}},
		},
	}}, t0)
	short := Tokens{Input: 1200, Uncached: 1000, CacheRead: 200, Output: 100}
	long := Tokens{Input: 300000, Uncached: 100000, CacheRead: 200000, Output: 1000}
	cases := []struct {
		name string
		t    Tokens
		want Micros
	}{
		// 1000×2 + 200×0.2 + 100×10 = 2000 + 40 + 1000
		{"base", short, 3040},
		// 100000×4 + 200000×0.4 + 1000×15 = 400000 + 80000 + 15000
		{"long context", long, 495000},
		// tier names are matched lowercase: 1000×5 + 200×0.5 + 100×25 = 5000 + 100 + 2500
		{"priority", Tokens{Input: 1200, Uncached: 1000, CacheRead: 200, Output: 100, ServiceTier: "Priority"}, 7600},
		// 100000×10 + 200000×1 + 1000×37.5 = 1000000 + 200000 + 37500
		{"priority long context", Tokens{Input: 300000, Uncached: 100000, CacheRead: 200000, Output: 1000, ServiceTier: "priority"}, 1237500},
		// a tier the book lacks uses the base tariff
		{"flex falls back to base", Tokens{Input: 1200, Uncached: 1000, CacheRead: 200, Output: 100, ServiceTier: "flex"}, 3040},
		// exactly at the threshold is not above it
		{"at the threshold", Tokens{Input: 272000, Uncached: 272000}, 544000},
	}
	for _, tc := range cases {
		if got, ok := b.Cost("gpt", tc.t); !ok || got != tc.want {
			t.Errorf("%s: %d (priced %v), want %d", tc.name, got, ok, tc.want)
		}
	}
	if _, ok := b.Cost("other", short); ok {
		t.Error("an unknown model is priced")
	}
	// The highest rates over every tariff: input 10, output 37.5, cache read 1, cache write 0.
	if got := short.at(b.highest); got != 10000+200+3750 {
		t.Errorf("highest-rate cost %d, want 13950", got)
	}
}

func TestDecodePriceBookRefusesBadBooks(t *testing.T) {
	good := `{"version":"v","models":{"m":{"usd_per_1m":{"input":1,"output":2,"cache_read":0,"cache_write":0}}}}`
	if _, err := DecodePriceBook([]byte(good)); err != nil {
		t.Fatalf("a good book: %v", err)
	}
	for name, body := range map[string]string{
		"no version":       `{"version":"","models":{}}`,
		"no models":        `{"version":"v"}`,
		"negative rate":    `{"version":"v","models":{"m":{"usd_per_1m":{"input":-1,"output":2,"cache_read":0,"cache_write":0}}}}`,
		"unknown field":    `{"version":"v","models":{},"extra":1}`,
		"trailing content": good + `{}`,
		"descending tiers": `{"version":"v","models":{"m":{"usd_per_1m":` + rates + `,"context_tiers":[{"above_input_tokens":200,"usd_per_1m":` + rates + `},{"above_input_tokens":100,"usd_per_1m":` + rates + `}]}}}`,
		"zero tier":        `{"version":"v","models":{"m":{"usd_per_1m":` + rates + `,"context_tiers":[{"above_input_tokens":0,"usd_per_1m":` + rates + `}]}}}`,
		"uppercase tier":   `{"version":"v","models":{"m":{"usd_per_1m":` + rates + `,"service_tiers":{"Priority":{"usd_per_1m":` + rates + `}}}}}`,
		"spaced model":     `{"version":"v","models":{" m":{"usd_per_1m":` + rates + `}}}`,
	} {
		if _, err := DecodePriceBook([]byte(body)); err == nil {
			t.Errorf("%s: accepted, want an error", name)
		}
	}
}

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o600) }

// rates is a complete usd_per_1m object for hand-written books.
const rates = `{"input":1,"output":2,"cache_read":0,"cache_write":0}`

func TestDecodePriceBookRequiresEveryRate(t *testing.T) {
	zeros := `{"version":"v","models":{"m":{"usd_per_1m":{"input":0,"output":0,"cache_read":0,"cache_write":0}}}}`
	if doc, err := DecodePriceBook([]byte(zeros)); err != nil || !newPriceBook(doc, t0).Priced("m") {
		t.Fatalf("explicit zero rates: %v, want a priced model", err)
	}
	for name, body := range map[string]string{
		"no tariff":                    `{"version":"v","models":{"m":{}}}`,
		"empty rates":                  `{"version":"v","models":{"m":{"usd_per_1m":{}}}}`,
		"no cache_write":               `{"version":"v","models":{"m":{"usd_per_1m":{"input":1,"output":2,"cache_read":0}}}}`,
		"null rates":                   `{"version":"v","models":{"m":{"usd_per_1m":null}}}`,
		"context tier without rates":   `{"version":"v","models":{"m":{"usd_per_1m":` + rates + `,"context_tiers":[{"above_input_tokens":100}]}}}`,
		"context tier missing a rate":  `{"version":"v","models":{"m":{"usd_per_1m":` + rates + `,"context_tiers":[{"above_input_tokens":100,"usd_per_1m":{"input":1,"output":2,"cache_read":0}}]}}}`,
		"service tier without rates":   `{"version":"v","models":{"m":{"usd_per_1m":` + rates + `,"service_tiers":{"priority":{}}}}}`,
		"service tier missing a rate":  `{"version":"v","models":{"m":{"usd_per_1m":` + rates + `,"service_tiers":{"priority":{"usd_per_1m":{"output":2,"cache_read":0,"cache_write":0}}}}}}`,
		"rate above $1,000,000 per 1M": `{"version":"v","models":{"m":{"usd_per_1m":{"input":0,"output":1e300,"cache_read":0,"cache_write":0}}}}`,
	} {
		if _, err := DecodePriceBook([]byte(body)); err == nil {
			t.Errorf("%s: accepted, want an error", name)
		}
	}
	top := `{"version":"v","models":{"m":{"usd_per_1m":{"input":1000000,"output":1000000,"cache_read":1000000,"cache_write":1000000}}}}`
	if _, err := DecodePriceBook([]byte(top)); err != nil {
		t.Fatalf("rates of exactly $1,000,000 per 1M: %v", err)
	}
}

func TestSpendSaturatesInsteadOfWrapping(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	// A book built in memory skips DecodePriceBook's bound, as a future caller might.
	m.prices.Store(newPriceBook(PriceBookDoc{Version: "huge", Models: map[string]ModelPrice{
		"m": {Tariff: Tariff{Rates: Rates{Input: 1e300, Output: 1e300}}},
	}}, t0))
	m.HandleUsage(t.Context(), call("k", t0))
	m.HandleUsage(t.Context(), call("k", t0))
	if s := standing(t, m, "k"); s.Spent != math.MaxInt64 || !s.Exhausted() {
		t.Fatalf("spend %d after two $1e300/M calls, want %d and exhausted", s.Spent, int64(math.MaxInt64))
	}
}

func TestRecordFromAnExpiredWeekIsNotChargedToTheNext(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	end := t0.Add(Weekly.Length())
	// After the expiry, before any new window: a call from the old week opens nothing.
	c.at = end.Add(time.Minute)
	m.HandleUsage(t.Context(), call("k", end.Add(-time.Second)))
	if s := standing(t, m, "k"); s.ID != "" || s.Spent != 0 {
		t.Fatalf("a call from the expired week opened %+v", s.Window)
	}
	// A call requested after the expiry but before the new window opened is charged (the builder's rule).
	m.HandleUsage(t.Context(), call("k", end.Add(time.Second)))
	// A call from the old week that ends after the new window opened is not.
	c.at = end.Add(2 * time.Minute)
	m.HandleUsage(t.Context(), call("k", end.Add(-time.Second)))
	if s := standing(t, m, "k"); s.Spent != callCost || !s.StartedAt.Equal(end.Add(time.Minute)) {
		t.Fatalf("new week %+v, want %d from %s", s.Window, callCost, end.Add(time.Minute))
	}
	// The fence survives a restart.
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
	reopened := openMeter(t, path, c)
	reopened.HandleUsage(t.Context(), call("k", end.Add(-time.Second)))
	if s := standing(t, reopened, "k"); s.Spent != callCost {
		t.Fatalf("after a restart, a call from the expired week made %d, want %d", s.Spent, callCost)
	}
}

func TestResetRefusesAnExpiredWindow(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	id := standing(t, m, "k").ID
	c.at = t0.Add(Weekly.Length() + time.Minute)
	if err := m.Reset(HashKey("k"), Weekly, id); !errors.Is(err, ErrWindowChanged) {
		t.Fatalf("reset of an expired window: %v, want ErrWindowChanged", err)
	}
	// No receipt was written, so a call requested in the new week still counts.
	m.HandleUsage(t.Context(), call("k", t0.Add(Weekly.Length()+time.Second)))
	if s := standing(t, m, "k"); s.Spent != callCost {
		t.Fatalf("new week spent %d, want %d", s.Spent, callCost)
	}
}

func TestLateRecordAfterRotationChargesTheNewKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("old", t0))
	m.HandleUsage(t.Context(), call("new", t0)) // the new key was used between the swap and the move
	c.at = t0.Add(time.Minute)
	if err := m.Move(HashKey("old"), HashKey("new")); err != nil {
		t.Fatal(err)
	}
	if s := standing(t, m, "new"); s.Spent != 2*callCost || !s.StartedAt.Equal(t0) {
		t.Fatalf("after the move the new key has %+v, want both windows merged: %d from %s", s.Window, 2*callCost, t0)
	}
	m.HandleUsage(t.Context(), call("old", t0.Add(time.Second))) // a call that started before the rotation
	if s := standing(t, m, "new"); s.Spent != 3*callCost {
		t.Fatalf("new key spent %d after a late old-key record, want %d (old=%d)", s.Spent, 3*callCost, standing(t, m, "old").Spent)
	}
	if _, has := m.Windows(c.at)[HashKey("old")]; has {
		t.Fatal("the old key opened a window of its own")
	}
	reopened := openMeter(t, path, c) // the move saved the merged window and the old key's life
	reopened.HandleUsage(t.Context(), call("old", t0.Add(time.Second)))
	if s := standing(t, reopened, "new"); s.Spent != 3*callCost {
		t.Fatalf("after a restart the new key spent %d, want %d", s.Spent, 3*callCost)
	}
	// A week after the move the life is over: the old key is its own again.
	c.at = t0.Add(time.Minute + Weekly.Length())
	reopened.HandleUsage(t.Context(), call("old", c.at))
	if s := standing(t, reopened, "old"); s.Spent != callCost {
		t.Fatalf("a week after the move the old key spent %d, want %d", s.Spent, callCost)
	}
}

func TestOpenReturnsAPermissionErrorAndKeepsTheFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
	if err := m.db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if m2, err := Open(path); err == nil {
		_ = m2.db.Close()
		t.Fatal("Open of a file it can't write succeeded, want the permission error")
	}
	if matches, _ := filepath.Glob(path + ".bad-*"); len(matches) != 0 {
		t.Fatalf("a permission error moved the file aside: %v", matches)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if s := standing(t, openMeter(t, path, c), "k"); s.Spent != callCost {
		t.Fatalf("after the permission is fixed: spent %d, want %d", s.Spent, callCost)
	}
}

func TestUndecodableStoredBookKeepsTheWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
	// A book from a newer build, with a field this one doesn't know.
	if _, err := m.db.Exec(`UPDATE price_book SET book = ? WHERE id = 1`, []byte(`{"version":"v2","models":{"m":{"usd_per_1m":`+rates+`,"per_image":1}}}`)); err != nil {
		t.Fatal(err)
	}
	reopened := openMeter(t, path, c)
	if s := standing(t, reopened, "k"); s.Spent != callCost {
		t.Fatalf("after reopen spent=%d, want %d", s.Spent, callCost)
	}
	if reopened.Prices() != nil {
		t.Fatal("an undecodable stored book was used")
	}
	if matches, _ := filepath.Glob(path + ".bad-*"); len(matches) != 0 {
		t.Fatalf("the file was moved aside: %v", matches)
	}
}

func TestUnpricedModelsAreListedPerWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("k", t0))
	for _, model := range []string{"other", "other", "third"} {
		r := call("k", t0)
		r.Model = model
		m.HandleUsage(t.Context(), r)
	}
	if got := standing(t, m, "k").Unpriced; !slices.Equal(got, []string{"other", "third"}) {
		t.Fatalf("unpriced models %v, want [other third]", got)
	}
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
	reopened := openMeter(t, path, c)
	s := standing(t, reopened, "k")
	if !slices.Equal(s.Unpriced, []string{"other", "third"}) {
		t.Fatalf("after reopen unpriced models %v, want [other third]", s.Unpriced)
	}
	if err := reopened.Reset(HashKey("k"), Weekly, s.ID); err != nil {
		t.Fatal(err)
	}
	reopened.HandleUsage(t.Context(), call("k", c.at.Add(time.Second)))
	c.at = c.at.Add(time.Second)
	if got := standing(t, reopened, "k").Unpriced; len(got) != 0 {
		t.Fatalf("after a reset the new window lists %v", got)
	}
}

// A rotation back to an earlier key makes that hash live again: its old
// forward goes, so records never loop between the two hashes.
func TestRotationBackToAnEarlierKeyEndsItsForward(t *testing.T) {
	c := &clock{at: t0}
	m := openMeter(t, filepath.Join(t.TempDir(), File), c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("a", t0))
	if err := m.Move(HashKey("a"), HashKey("b")); err != nil {
		t.Fatal(err)
	}
	if err := m.Move(HashKey("b"), HashKey("a")); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("a", t0))
	m.HandleUsage(t.Context(), call("b", t0)) // a call on b that started before b was rotated away
	if s := standing(t, m, "a"); s.Spent != 3*callCost {
		t.Fatalf("key a spent %d, want %d (b=%d)", s.Spent, 3*callCost, standing(t, m, "b").Spent)
	}
}

// A chain of rotations, however long, leaves every old hash pointing at the
// current key: a late record of the first key is charged to the last.
func TestLateRecordAfterAChainOfRotationsChargesTheCurrentKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	const keys = "abcdefghijklmnopqrstu" // 20 rotations
	for i := 0; i+1 < len(keys); i++ {
		if err := m.Move(HashKey(keys[i:i+1]), HashKey(keys[i+1:i+2])); err != nil {
			t.Fatal(err)
		}
	}
	m.HandleUsage(t.Context(), call("a", t0))
	if got := standing(t, m, "u").Spent; got != callCost {
		t.Fatalf("the current key spent %d, want %d (the second-to-last %d)", got, callCost, standing(t, m, "t").Spent)
	}
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
	reopened := openMeter(t, path, c)
	reopened.HandleUsage(t.Context(), call("j", t0))
	if got := standing(t, reopened, "u").Spent; got != 2*callCost {
		t.Fatalf("after a restart the current key spent %d, want %d", got, 2*callCost)
	}
}

// A rotation joining an expired week with an open one keeps each side's
// boundary for that side's late records, in both directions and across a
// restart; a late record from inside the other side's week still counts.
func TestRotationKeepsEachSidesExpiredWeek(t *testing.T) {
	end := t0.Add(Weekly.Length())
	t.Run("the rotated key's week expired", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), File)
		c := &clock{at: t0}
		m := openMeter(t, path, c)
		if err := m.SetPrices(book()); err != nil {
			t.Fatal(err)
		}
		m.HandleUsage(t.Context(), call("a", t0))
		c.at = end.Add(time.Minute)
		m.HandleUsage(t.Context(), call("b", end.Add(-5*time.Minute))) // b's week opens now, with a call from 5 minutes ago
		if err := m.Move(HashKey("a"), HashKey("b")); err != nil {
			t.Fatal(err)
		}
		for name, mm := range map[string]*Meter{"after the move": m, "after a restart": openMeter(t, path, c)} {
			mm.HandleUsage(t.Context(), call("a", end.Add(-2*time.Minute)))
			if got := standing(t, mm, "b").Spent; got != callCost {
				t.Fatalf("%s: a record from a's expired week made b spend %d, want %d", name, got, callCost)
			}
			mm.HandleUsage(t.Context(), call("b", end.Add(-2*time.Minute)))
			if got := standing(t, mm, "b").Spent; got != 2*callCost {
				t.Fatalf("%s: b's own late record left b at %d, want %d", name, got, 2*callCost)
			}
		}
	})
	t.Run("the new key's week expired", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), File)
		c := &clock{at: t0}
		m := openMeter(t, path, c)
		if err := m.SetPrices(book()); err != nil {
			t.Fatal(err)
		}
		m.HandleUsage(t.Context(), call("b", t0))
		c.at = end.Add(-5 * time.Minute)
		m.HandleUsage(t.Context(), call("a", c.at)) // a's week opens before b's ends
		c.at = end.Add(time.Minute)
		if err := m.Move(HashKey("a"), HashKey("b")); err != nil {
			t.Fatal(err)
		}
		for name, mm := range map[string]*Meter{"after the move": m, "after a restart": openMeter(t, path, c)} {
			mm.HandleUsage(t.Context(), call("b", end.Add(-2*time.Minute)))
			if got := standing(t, mm, "b").Spent; got != callCost {
				t.Fatalf("%s: a record from b's expired week made b spend %d, want %d", name, got, callCost)
			}
			mm.HandleUsage(t.Context(), call("a", end.Add(-2*time.Minute)))
			if got := standing(t, mm, "b").Spent; got != 2*callCost {
				t.Fatalf("%s: a's late record from its open week left b at %d, want %d", name, got, 2*callCost)
			}
		}
	})
}

// A key created again with a value that was rotated away uses its own
// windows: its spend counts against its own limit, while a record its old
// life requested still goes to the key that life's spend moved to.
func TestReissuedKeyUsesItsOwnWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	c := &clock{at: t0}
	m := openMeter(t, path, c)
	if err := m.SetPrices(book()); err != nil {
		t.Fatal(err)
	}
	m.HandleUsage(t.Context(), call("a", t0))
	c.at = t0.Add(time.Minute)
	if err := m.Move(HashKey("a"), HashKey("b")); err != nil {
		t.Fatal(err)
	}
	c.at = t0.Add(2 * time.Minute)
	if err := m.Issue(HashKey("a")); err != nil {
		t.Fatal(err)
	}
	c.at = t0.Add(3 * time.Minute)
	m.HandleUsage(t.Context(), call("a", c.at))
	if a, b := standing(t, m, "a").Spent, standing(t, m, "b").Spent; a != callCost || b != callCost {
		t.Fatalf("after the new a's call: a=%d b=%d, want %d each", a, b, callCost)
	}
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
	reopened := openMeter(t, path, c)
	reopened.HandleUsage(t.Context(), call("a", t0.Add(30*time.Second))) // the old a's call, before its rotation
	if a, b := standing(t, reopened, "a").Spent, standing(t, reopened, "b").Spent; a != callCost || b != 2*callCost {
		t.Fatalf("after the old a's late record: a=%d b=%d, want a=%d b=%d", a, b, callCost, 2*callCost)
	}
}
