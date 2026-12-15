package keypolicy

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func cappedPolicy(usd float64) Policy {
	return Policy{Models: ModelRule{Mode: ModelsAll}, WeeklyLimit: &WeeklyLimit{USD: usd}}
}

func storedSchemaOf(t *testing.T, path string) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return ojson.ParseBytes(data).Get("schema").Int()
}

// Schema 1 and 2 both load. A document without weekly_limit is written as
// schema 1, so a CPA rolled back to schema 1 can still read it; a schema 1
// document that sets weekly_limit is refused.
func TestSchemaOneAndTwoDecoderRules(t *testing.T) {
	entry := func(policy string) string {
		return `{"` + string(HashKey("k")) + `":{"models":{"mode":"all"}` + policy + `,"revision":1,"updated_at":"2026-12-03T10:00:00Z"}}`
	}
	for name, tc := range map[string]struct {
		doc string
		ok  bool
	}{
		"schema 1 without a limit":     {`{"schema":1,"keys":` + entry("") + `}`, true},
		"schema 2 with a limit":        {`{"schema":2,"keys":` + entry(`,"weekly_limit":{"usd":50}`) + `}`, true},
		"schema 2 without a limit":     {`{"schema":2,"keys":` + entry("") + `}`, true},
		"schema 1 with a limit":        {`{"schema":1,"keys":` + entry(`,"weekly_limit":{"usd":50}`) + `}`, false},
		"schema 1 with a default cap":  {`{"schema":1,"default":{"models":{"mode":"all"},"weekly_limit":{"usd":5},"revision":1,"updated_at":"2026-12-03T10:00:00Z"},"keys":{}}`, false},
		"schema 3":                     {`{"schema":3,"keys":{}}`, false},
		"schema 0":                     {`{"schema":0,"keys":{}}`, false},
		"a zero limit":                 {`{"schema":2,"keys":` + entry(`,"weekly_limit":{"usd":0}`) + `}`, false},
		"a limit with an unknown unit": {`{"schema":2,"keys":` + entry(`,"weekly_limit":{"eur":5}`) + `}`, false},
	} {
		_, err := DecodeDocument([]byte(tc.doc))
		if (err == nil) != tc.ok {
			t.Errorf("%s: DecodeDocument error %v, want ok=%v", name, err, tc.ok)
		}
	}

	path := writePolicyFile(t, `{"schema":1,"keys":{}}`)
	store := OpenStore(path)
	plain, err := store.Put(PolicyID{Hash: HashKey("plain")}, Policy{Models: ModelRule{Mode: ModelsAll}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := storedSchemaOf(t, path); got != 1 {
		t.Fatalf("a file without weekly_limit was written as schema %d, want 1", got)
	}
	capped, err := store.Put(PolicyID{Hash: HashKey("capped")}, cappedPolicy(50), 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := storedSchemaOf(t, path); got != 2 {
		t.Fatalf("a file with weekly_limit was written as schema %d, want 2", got)
	}
	if err = store.Delete(PolicyID{Hash: HashKey("capped")}, capped.Revision); err != nil {
		t.Fatal(err)
	}
	if got := storedSchemaOf(t, path); got != 1 {
		t.Fatalf("after the last limit went the file is schema %d, want 1", got)
	}
	if reopened := OpenStore(path); reopened.cur.Load().err != nil {
		t.Fatalf("the rewritten file does not load: %v", reopened.cur.Load().err)
	}
	_ = plain
}

// spendEnforcer has key "capped" at a $0.05 weekly limit and key "free"
// without one, and a meter whose book prices "m" at $1000/M input and
// $2000/M output: the mock's 12 in and 7 out cost $0.026.
func spendEnforcer(t *testing.T) (*Enforcer, *keyspend.Meter) {
	t.Helper()
	store := OpenStore(writePolicyFile(t, `{"schema":1,"keys":{}}`))
	if _, err := store.Put(PolicyID{Hash: HashKey("capped")}, cappedPolicy(0.05), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(PolicyID{Hash: HashKey("free")}, Policy{Models: ModelRule{Mode: ModelsAll}}, 0); err != nil {
		t.Fatal(err)
	}
	meter, err := keyspend.Open(filepath.Join(t.TempDir(), keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	if err = meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{
		"m": {Tariff: keyspend.Tariff{Rates: keyspend.Rates{Input: 1000, Output: 2000}}},
	}}); err != nil {
		t.Fatal(err)
	}
	return NewEnforcer(store, nil).WithMeter(meter), meter
}

func charge(t *testing.T, meter *keyspend.Meter, key string) {
	t.Helper()
	meter.HandleUsage(t.Context(), coreusage.Record{APIKey: key, Model: "m", Provider: "codex", RequestedAt: time.Now(),
		Detail: coreusage.Detail{InputTokens: 12, OutputTokens: 7, TotalTokens: 19}})
}

func TestAdmitSpendRefusesInTheProtocolsShape(t *testing.T) {
	e, meter := spendEnforcer(t)
	if w, refusal := e.AdmitSpend("capped", "claude", []string{"m"}); refusal != nil || w == nil || w.Cap != 50000 || w.Spent != 0 {
		t.Fatalf("fresh capped key: standing %+v, refusal %+v", w, refusal)
	}
	if _, refusal := e.AdmitSpend("capped", "openai-response", []string{"m", "unpriced"}); refusal == nil || refusal.StatusCode != http.StatusForbidden ||
		ojson.GetBytesNoCopy(refusal.Body, "error.code").String() != "model_not_priced" {
		t.Fatalf("a capped key on an unpriced model: %+v, want 403 model_not_priced", refusal)
	}
	if w, refusal := e.AdmitSpend("free", "claude", []string{"unpriced"}); refusal != nil || w != nil {
		t.Fatalf("uncapped key: standing %+v, refusal %+v", w, refusal)
	}
	charge(t, meter, "capped")
	if h := e.SpendHeaders("capped", "claude"); h.Get("Anthropic-Ratelimit-Unified-7d-Utilization") != "0.52" {
		t.Fatalf("after $0.026 of $0.05 the Claude headers are %v, want utilization 0.52", h)
	}
	charge(t, meter, "capped") // $0.052, at the limit
	_, refusal := e.AdmitSpend("capped", "claude", []string{"m"})
	if refusal == nil || refusal.StatusCode != http.StatusTooManyRequests || ojson.GetBytesNoCopy(refusal.Body, "error.type").String() != "rate_limit_error" ||
		refusal.Headers.Get("Retry-After") == "" || refusal.Headers.Get("Anthropic-Ratelimit-Unified-7d-Status") != "rejected" {
		t.Fatalf("Claude at the limit: %+v", refusal)
	}
	_, refusal = e.AdmitSpend("capped", "openai-response", []string{"m"})
	if refusal == nil || refusal.StatusCode != http.StatusTooManyRequests || ojson.GetBytesNoCopy(refusal.Body, "error.type").String() != "usage_limit_reached" ||
		ojson.GetBytesNoCopy(refusal.Body, "error.limit_window_minutes").Int() != 10080 || refusal.Addon.Get("X-Codex-Secondary-Used-Percent") != "104" {
		t.Fatalf("Codex at the limit: %+v %s", refusal, refusal.Body)
	}
	if _, refusal = e.AdmitSpend("capped", "gemini", []string{"m"}); refusal == nil || ojson.GetBytesNoCopy(refusal.Body, "error.code").String() != "key_weekly_limit_reached" {
		t.Fatalf("Gemini at the limit: %+v", refusal)
	}
	if _, refusal = NewEnforcer(e.store, nil).AdmitSpend("capped", "claude", []string{"m"}); refusal == nil || refusal.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("without a meter: %+v, want 503", refusal)
	}
}

func TestResetRouteUsesTheReceipt(t *testing.T) {
	h := newMgmtHarness(t, `{"schema":1,"keys":{}}`, "k")
	hash := string(HashKey("k"))
	if err := h.meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{"m": {Tariff: keyspend.Tariff{Rates: keyspend.Rates{Input: 1000}}}}}); err != nil {
		t.Fatal(err)
	}
	code, body := h.do(http.MethodGet, "/key-policies/usage", "")
	if code != http.StatusOK || !strings.Contains(toJSON(t, body), `"`+hash+`":{"weekly":null,"weekly_limit_usd":null}`) {
		t.Fatalf("usage before any call: %d %v", code, body)
	}
	charge(t, h.meter, "k")
	first := h.meter.Windows(time.Now())[hash][keyspend.Weekly].ID
	reset := func(id string) int {
		code, _ := h.do(http.MethodPost, "/key-policies/"+hash+"/usage/reset", `{"expected_window_id":"`+id+`"}`)
		return code
	}
	if got := reset(string(first)); got != http.StatusNoContent {
		t.Fatalf("reset: %d, want 204", got)
	}
	charge(t, h.meter, "k")
	second := h.meter.Windows(time.Now())[hash][keyspend.Weekly]
	if got := reset(string(first)); got != http.StatusNoContent {
		t.Fatalf("the retried reset: %d, want 204", got)
	}
	if now := h.meter.Windows(time.Now())[hash][keyspend.Weekly]; !reflect.DeepEqual(now, second) {
		t.Fatalf("the retried reset changed the newer window: %+v, want %+v", now, second)
	}
	if got := reset("stale"); got != http.StatusConflict {
		t.Fatalf("a stale ID: %d, want 409", got)
	}
}

func TestRotationMovesTheSpendWindow(t *testing.T) {
	h := newMgmtHarness(t, `{"schema":1,"keys":{}}`, "old-key")
	if err := h.meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{"m": {Tariff: keyspend.Tariff{Rates: keyspend.Rates{Input: 1000}}}}}); err != nil {
		t.Fatal(err)
	}
	charge(t, h.meter, "old-key")
	before := h.meter.Windows(time.Now())[string(HashKey("old-key"))][keyspend.Weekly]
	if code, body := h.do(http.MethodPost, "/key-policies/keys/"+string(HashKey("old-key"))+"/rotate", `{"new_key":"new-key"}`); code != http.StatusOK {
		t.Fatalf("rotate: %d %v", code, body)
	}
	windows := h.meter.Windows(time.Now())
	if got := windows[string(HashKey("new-key"))][keyspend.Weekly]; !reflect.DeepEqual(got, before) || got.ID == "" {
		t.Fatalf("the new key's window %+v, want %+v", got, before)
	}
	if _, ok := windows[string(HashKey("old-key"))]; ok {
		t.Fatal("the old key still has a window")
	}
}

func toJSON(t *testing.T, v map[string]any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The design's failure handling: a new or changed weekly_limit is refused
// with 400 while CPA has no price book, because every call of the key would
// get 503; a PUT that keeps the stored limit is not.
func TestWeeklyLimitNeedsAPriceBook(t *testing.T) {
	stored := `{"schema":2,"keys":{"` + string(HashKey("k")) + `":{"models":{"mode":"all"},"weekly_limit":{"usd":5},"revision":1,"updated_at":"2026-12-03T10:00:00Z"}}}`
	h := newMgmtHarness(t, stored, "k", "other")
	put := func(id, policy string, revision int) (int, map[string]any) {
		return h.do(http.MethodPut, "/key-policies/"+id, `{"expected_revision":`+strconv.Itoa(revision)+`,"policy":`+policy+`}`)
	}
	if code, body := put(string(HashKey("other")), `{"models":{"mode":"all"},"weekly_limit":{"usd":10}}`, 0); code != http.StatusBadRequest || body["error"] != "price_book_missing" {
		t.Fatalf("a new limit without prices: %d %v, want 400 price_book_missing", code, body)
	}
	if code, body := put("default", `{"models":{"mode":"all"},"weekly_limit":{"usd":10}}`, 0); code != http.StatusBadRequest || body["error"] != "price_book_missing" {
		t.Fatalf("a default limit without prices: %d %v, want 400 price_book_missing", code, body)
	}
	if code, body := put(string(HashKey("k")), `{"models":{"mode":"all"},"weekly_limit":{"usd":6}}`, 1); code != http.StatusBadRequest || body["error"] != "price_book_missing" {
		t.Fatalf("a changed limit without prices: %d %v, want 400 price_book_missing", code, body)
	}
	if code, body := h.do(http.MethodPost, "/key-policies/keys", `{"key":"new-key","policy":{"models":{"mode":"all"},"weekly_limit":{"usd":10}}}`); code != http.StatusBadRequest || body["error"] != "price_book_missing" {
		t.Fatalf("a key created with a limit without prices: %d %v, want 400 price_book_missing", code, body)
	}
	if slices.Contains(h.keys.APIKeys(), "new-key") {
		t.Fatal("the refused key was created")
	}
	if code, body := put(string(HashKey("k")), `{"models":{"mode":"allowlist","allow":["gpt-6-luna"]},"weekly_limit":{"usd":5}}`, 1); code != http.StatusOK {
		t.Fatalf("an edit that keeps the stored limit: %d %v, want 200", code, body)
	}
	if code, body := put(string(HashKey("other")), `{"models":{"mode":"all"}}`, 0); code != http.StatusOK {
		t.Fatalf("a policy without a limit: %d %v, want 200", code, body)
	}
	if err := h.meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{"m": {}}}); err != nil {
		t.Fatal(err)
	}
	if code, body := put(string(HashKey("k")), `{"models":{"mode":"all"},"weekly_limit":{"usd":6}}`, 2); code != http.StatusOK {
		t.Fatalf("a changed limit with prices: %d %v, want 200", code, body)
	}
}

func TestUsageViewListsUnpricedModels(t *testing.T) {
	h := newMgmtHarness(t, `{"schema":1,"keys":{}}`, "k")
	if err := h.meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{"m": {Tariff: keyspend.Tariff{Rates: keyspend.Rates{Input: 1000}}}}}); err != nil {
		t.Fatal(err)
	}
	charge(t, h.meter, "k")
	h.meter.HandleUsage(t.Context(), coreusage.Record{APIKey: "k", Model: "fallback-model", Provider: "codex", RequestedAt: time.Now(),
		Detail: coreusage.Detail{InputTokens: 12, OutputTokens: 7, TotalTokens: 19}})
	code, body := h.do(http.MethodGet, "/key-policies/usage", "")
	if got := toJSON(t, body); code != http.StatusOK || !strings.Contains(got, `"unpriced_models":["fallback-model"]`) {
		t.Fatalf("usage: %d %s, want unpriced_models [fallback-model]", code, got)
	}
}

// A capped key whose spend can't be counted is unavailable, which the client
// usage endpoints answer with 503; an uncapped key is not.
func TestSpendUnavailableTellsAMissingMeterFromAnUncappedKey(t *testing.T) {
	e, _ := spendEnforcer(t)
	if e.SpendUnavailable("capped") || e.SpendUnavailable("free") {
		t.Fatal("unavailable with a meter and a price book")
	}
	noMeter := NewEnforcer(e.store, nil)
	if !noMeter.SpendUnavailable("capped") || noMeter.SpendUnavailable("free") || noMeter.SpendUnavailable("no-policy") {
		t.Fatal("without a meter: want only the capped key unavailable")
	}
	meter, err := keyspend.Open(filepath.Join(t.TempDir(), keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	if noBook := NewEnforcer(e.store, nil).WithMeter(meter); !noBook.SpendUnavailable("capped") || noBook.SpendUnavailable("free") {
		t.Fatal("without a price book: want only the capped key unavailable")
	}
}

// priceM pushes a book pricing m at $1,000/M input and $2,000/M output, so a
// charge costs 12×1000 + 7×2000 micro-dollars.
func priceM(t *testing.T, meter *keyspend.Meter) {
	t.Helper()
	if err := meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{
		"m": {Tariff: keyspend.Tariff{Rates: keyspend.Rates{Input: 1000, Output: 2000}}},
	}}); err != nil {
		t.Fatal(err)
	}
}

const chargeCost = keyspend.Micros(12*1000 + 7*2000)

func rotatePath(key string) string { return "/key-policies/keys/" + string(HashKey(key)) + "/rotate" }

// A key created again with a value that was rotated away is held to its own
// limit, and its calls don't spend the key the old value became (review r2, A1).
func TestReissuedKeyIsHeldToItsOwnLimit(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, "a")
	priceM(t, h.meter)
	if code, body := h.do(http.MethodPost, rotatePath("a"), `{"new_key":"b"}`); code != http.StatusOK {
		t.Fatalf("rotate: %d %v", code, body)
	}
	if code, body := h.do(http.MethodPost, "/key-policies/keys", `{"key":"a","policy":{"models":{"mode":"all"},"weekly_limit":{"usd":0.01}}}`); code != http.StatusOK {
		t.Fatalf("create: %d %v", code, body)
	}
	charge(t, h.meter, "a")
	if _, refusal := NewEnforcer(h.store, nil).WithMeter(h.meter).AdmitSpend("a", "claude", []string{"m"}); refusal == nil {
		t.Fatalf("the new a, over its $0.01 limit, was admitted (b spent %d)", h.meter.Windows(time.Now())[string(HashKey("b"))][keyspend.Weekly].Spent)
	}
	if got := h.meter.Windows(time.Now())[string(HashKey("b"))][keyspend.Weekly].Spent; got != 0 {
		t.Fatalf("the new a's call charged b %d", got)
	}
}

// A rotation that lands right after another rotation's key-list change finds
// the spend already on the key it rotates, so the active key keeps all of it
// and the key in between has none (review r2, A2).
func TestOverlappingRotationsKeepTheSpendOnTheActiveKey(t *testing.T) {
	h, hk := newHookHarness(t, "a")
	priceM(t, h.meter)
	charge(t, h.meter, "a")
	hk.afterUnlock = func() {
		if code, body := h.do(http.MethodPost, rotatePath("b"), `{"new_key":"c"}`); code != http.StatusOK {
			t.Errorf("rotate b to c: %d %v", code, body)
		}
	}
	if code, body := h.do(http.MethodPost, rotatePath("a"), `{"new_key":"b"}`); code != http.StatusOK {
		t.Fatalf("rotate a to b: %d %v", code, body)
	}
	charge(t, h.meter, "a") // a call a started before its rotation
	windows := h.meter.Windows(time.Now())
	if got := hk.APIKeys(); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("keys %v, want [c]", got)
	}
	if got := windows[string(HashKey("c"))][keyspend.Weekly].Spent; got != 2*chargeCost {
		t.Fatalf("c spent %d, want %d (b has %+v)", got, 2*chargeCost, windows[string(HashKey("b"))])
	}
	if w, has := windows[string(HashKey("b"))]; has {
		t.Fatalf("b, no longer a key, has %+v", w)
	}
}

// Without a meter a rotation, which can't move the key's spend, is refused
// before the key list changes, and so is a key creation (review r2, A4).
func TestKeyChangesWithoutAMeterAreRefusedFirst(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, "a")
	offline := &mgmtHarness{t: t, engine: gin.New(), store: h.store, keys: h.keys}
	(&ManagementAPI{Store: h.store, Keys: h.keys}).RegisterRoutes(offline.engine.Group("/v0/management"))
	if code, body := offline.do(http.MethodPost, rotatePath("a"), `{"new_key":"b"}`); code != http.StatusServiceUnavailable || body["error"] != "key_spend_unavailable" {
		t.Fatalf("rotate without a meter: %d %v, want 503 key_spend_unavailable", code, body)
	}
	if code, body := offline.do(http.MethodPost, "/key-policies/keys", `{"key":"n"}`); code != http.StatusServiceUnavailable || body["error"] != "key_spend_unavailable" {
		t.Fatalf("create without a meter: %d %v, want 503 key_spend_unavailable", code, body)
	}
	if got := h.keys.APIKeys(); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("keys %v, want [a]", got)
	}
}

// A key created with a weekly limit, its own or the default's, needs a book
// that prices something, whatever entry its hash had (review r2, A11). A
// book without models is refused like any other bad book.
func TestCreatingACappedKeyNeedsUsablePrices(t *testing.T) {
	create := func(h *mgmtHarness, body string) (int, map[string]any) {
		return h.do(http.MethodPost, "/key-policies/keys", body)
	}
	capped := `{"key":"a","policy":{"models":{"mode":"all"},"weekly_limit":{"usd":5}}}`
	t.Run("over an inert entry with the same limit", func(t *testing.T) {
		h := newMgmtHarness(t, emptyDocument)
		if _, err := h.store.Put(PolicyID{Hash: HashKey("a")}, cappedPolicy(5), 0); err != nil {
			t.Fatal(err)
		}
		if code, body := create(h, capped); code != http.StatusBadRequest || body["error"] != "price_book_missing" {
			t.Fatalf("create: %d %v, want 400 price_book_missing", code, body)
		}
		if got := h.keys.APIKeys(); len(got) != 0 {
			t.Fatalf("keys %v, want none", got)
		}
	})
	t.Run("on the default's limit", func(t *testing.T) {
		h := newMgmtHarness(t, `{"schema":2,"default":{"models":{"mode":"all"},"weekly_limit":{"usd":5},"revision":1,"updated_at":"2026-12-03T10:00:00Z"},"keys":{}}`)
		if code, body := create(h, `{"key":"a"}`); code != http.StatusBadRequest || body["error"] != "price_book_missing" {
			t.Fatalf("create: %d %v, want 400 price_book_missing", code, body)
		}
	})
	t.Run("after a book without models", func(t *testing.T) {
		h := newMgmtHarness(t, emptyDocument)
		if code, body := h.do(http.MethodPut, "/key-policies/prices", `{"version":"v","models":{}}`); code != http.StatusBadRequest || body["error"] != "invalid_price_book" {
			t.Fatalf("an empty book: %d %v, want 400 invalid_price_book", code, body)
		}
		if code, body := create(h, capped); code != http.StatusBadRequest || body["error"] != "price_book_missing" {
			t.Fatalf("create: %d %v, want 400 price_book_missing", code, body)
		}
	})
}
