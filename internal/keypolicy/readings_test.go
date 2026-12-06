package keypolicy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// lowAccount is a Claude account whose last response reported 85% of the week
// used (15% left, below a 20% reserve), observed a minute before testNow.
func lowAccount(id string) (*coreauth.Auth, time.Time) {
	reset := testNow.Add(42 * time.Hour)
	a := account("claude", testNow.Add(-time.Minute), claudeSignals("0.85", "0", reset, testNow.Add(time.Hour)))
	a.ID = id
	return a, reset
}

// restarted is the same account as CPA knows it right after a restart: no
// live quota snapshot.
func restarted(a *coreauth.Auth) *coreauth.Auth {
	return &coreauth.Auth{ID: a.ID, Provider: a.Provider}
}

func readSavedFile(t *testing.T, policyPath string) map[string]SavedReading {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(policyPath), ReadingsFile))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]SavedReading
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("readings file %s: %v", data, err)
	}
	return saved
}

// (a) A reading saved before a restart keeps the reserve key off the account
// in the gate, the refusal and the accounts view, before the account serves a
// request again.
func TestReadingsSurviveARestart(t *testing.T) {
	policyPath := writePolicyFile(t, emptyDocument)
	live, reset := lowAccount("claude-a")
	if err := OpenReadings(policyPath).Save([]*coreauth.Auth{live}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(filepath.Dir(policyPath), ReadingsFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("readings file: %v, mode %v; want mode 0600", err, info)
	}

	readings := OpenReadings(policyPath) // after the restart
	fresh := restarted(live)
	store := OpenStore(policyPath)
	if _, err := store.Put(PolicyID{Hash: HashKey(guestKey)}, guestPolicy, 0); err != nil {
		t.Fatal(err)
	}
	e := NewEnforcer(store, readings)
	e.now = func() time.Time { return testNow }
	gate, refusal := e.Admit(guestKey, "gpt-6-luna", nil, func([]string, string) []*coreauth.Auth { return []*coreauth.Auth{fresh} })
	if refusal != nil || gate == nil {
		t.Fatalf("Admit = %v, %+v; want a gate", gate, refusal)
	}
	if gate.AllowAccount(fresh) {
		t.Fatal("the gate allowed an account whose saved reading is below the reserve")
	}
	noAccount := &coreauth.Error{Code: "auth_not_found"}
	if got := gate.Refusal(noAccount, sdktranslator.FormatOpenAI, nil, "gpt-6-luna"); got == nil || got.Headers.Get("Retry-After") != "151200" {
		t.Fatalf("refusal = %+v, want 429 with Retry-After at the saved reset (151200)", got)
	}

	views := Explain(guestPolicy, []*coreauth.Auth{fresh}, readings, testNow)
	weekly := views[0].Windows[WindowWeekly]
	if views[0].Allowed || views[0].Reason != "below_reserve:weekly" || !weekly.Known || weekly.LeftPercent != 15 ||
		!weekly.ObservedAt.Equal(live.Quota.ObservedAt) || !weekly.ResetAt.Equal(reset) {
		t.Fatalf("view = %+v, want below_reserve with the saved 15%% reading observed at %s", views[0], live.Quota.ObservedAt)
	}
	if views := Explain(guestPolicy, []*coreauth.Auth{fresh}, nil, testNow); !views[0].Allowed {
		t.Fatal("without readings, a restarted account must read as unknown (allowed by default)")
	}
}

// (b) A newer live snapshot wins over the saved one.
func TestReadingsNewerLiveSnapshotWins(t *testing.T) {
	policyPath := writePolicyFile(t, emptyDocument)
	old, _ := lowAccount("claude-a")
	if err := OpenReadings(policyPath).Save([]*coreauth.Auth{old}); err != nil {
		t.Fatal(err)
	}
	readings := OpenReadings(policyPath)
	recovered := account("claude", testNow, claudeSignals("0.50", "0", testNow.Add(42*time.Hour), testNow.Add(time.Hour)))
	recovered.ID = old.ID
	quota := readings.Quota(recovered)
	if !quota.ObservedAt.Equal(testNow) || quota.Signals["Anthropic-Ratelimit-Unified-7d-Utilization"] != "0.50" {
		t.Fatalf("Quota = %+v, want the newer live snapshot", quota)
	}
	gate := &Gate{policy: guestPolicy, readings: readings, now: func() time.Time { return testNow }}
	if !gate.AllowAccount(recovered) {
		t.Fatal("an older saved reading overrode a newer live one at 50% left")
	}
	if err := readings.Save([]*coreauth.Auth{recovered}); err != nil {
		t.Fatal(err)
	}
	if got := readSavedFile(t, policyPath)[old.ID]; !got.ObservedAt.Equal(testNow) {
		t.Fatalf("saved = %+v, want the newer live snapshot", got)
	}
}

// (c) A saved reading from a different provider is ignored.
func TestReadingsIgnoreAnotherProvidersReading(t *testing.T) {
	policyPath := writePolicyFile(t, emptyDocument)
	claude, _ := lowAccount("shared-id")
	if err := OpenReadings(policyPath).Save([]*coreauth.Auth{claude}); err != nil {
		t.Fatal(err)
	}
	readings := OpenReadings(policyPath)
	codex := &coreauth.Auth{ID: claude.ID, Provider: "codex"}
	if quota := readings.Quota(codex); !quota.ObservedAt.IsZero() || len(quota.Signals) != 0 {
		t.Fatalf("Quota = %+v, want no snapshot: the saved one belongs to a claude account", quota)
	}
	if got := ReadWindow(codex.Provider, readings.Quota(codex), WindowWeekly, 20, testNow); got.Known || got.Reason != reasonNoData {
		t.Fatalf("reading = %+v, want no_data", got)
	}
	if quota := readings.Quota(restarted(claude)); !quota.ObservedAt.Equal(claude.Quota.ObservedAt) {
		t.Fatalf("Quota = %+v, want the saved claude snapshot for the claude account", quota)
	}
}

// (d) Save keeps the saved reading of a listed account that has no live
// snapshot yet and drops accounts that are no longer listed.
func TestReadingsSaveKeepsListedAndDropsUnlisted(t *testing.T) {
	policyPath := writePolicyFile(t, emptyDocument)
	a, _ := lowAccount("claude-a")
	b, _ := lowAccount("claude-b")
	if err := OpenReadings(policyPath).Save([]*coreauth.Auth{a, b}); err != nil {
		t.Fatal(err)
	}
	readings := OpenReadings(policyPath)
	c := account("codex", testNow, map[string]string{
		"X-Codex-Primary-Used-Percent":   "40",
		"X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At":       unix(testNow.Add(time.Hour)),
	})
	c.ID = "codex-c"
	gemini := account("gemini", testNow, map[string]string{"X-Other": "1"})
	gemini.ID = "gemini-d"
	if err := readings.Save([]*coreauth.Auth{restarted(a), c, gemini}); err != nil {
		t.Fatal(err)
	}
	saved := readSavedFile(t, policyPath)
	if len(saved) != 2 || !saved["claude-a"].ObservedAt.Equal(a.Quota.ObservedAt) ||
		saved["claude-a"].Signals["Anthropic-Ratelimit-Unified-7d-Utilization"] != "0.85" || !saved["codex-c"].ObservedAt.Equal(testNow) {
		t.Fatalf("saved = %+v, want claude-a's saved reading and codex-c's live one only", saved)
	}
	if quota := readings.Quota(restarted(b)); !quota.ObservedAt.IsZero() {
		t.Fatalf("Quota(claude-b) = %+v, want nothing: claude-b is no longer listed", quota)
	}
}

// (e) A missing or corrupt readings file starts empty with a warning, and the
// policy store still answers.
func TestReadingsMissingOrCorruptFileStartsEmpty(t *testing.T) {
	previous := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previous) })
	hook := logtest.NewGlobal()
	for name, content := range map[string]string{"missing": "", "corrupt": `{"claude-a":{"provider":`} {
		hook.Reset()
		policyPath := writePolicyFile(t, emptyDocument)
		readingsPath := filepath.Join(filepath.Dir(policyPath), ReadingsFile)
		if content != "" {
			if err := os.WriteFile(readingsPath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		readings := OpenReadings(policyPath)
		warned := false
		for _, entry := range hook.AllEntries() {
			file, _ := entry.Data["file"].(string)
			warned = warned || (entry.Level == log.WarnLevel && strings.Contains(file, ReadingsFile))
		}
		if readings == nil || !warned {
			t.Fatalf("%s: readings %v, warned %v; want empty readings and a warning", name, readings, warned)
		}
		live, _ := lowAccount("claude-a")
		if quota := readings.Quota(restarted(live)); !quota.ObservedAt.IsZero() {
			t.Fatalf("%s: Quota = %+v, want no saved snapshot", name, quota)
		}
		store := OpenStore(policyPath)
		if _, err := store.Put(PolicyID{Hash: HashKey(guestKey)}, guestPolicy, 0); err != nil {
			t.Fatalf("%s: store: %v", name, err)
		}
		e := NewEnforcer(store, readings)
		if refusal := e.AdmitRoute(guestKey, "/v1/responses"); refusal != nil {
			t.Fatalf("%s: AdmitRoute = %d, want no refusal", name, refusal.StatusCode)
		}
		if gate, refusal := e.Admit(guestKey, "gpt-6-luna", nil, nil); refusal != nil || gate == nil || !gate.AllowAccount(restarted(live)) {
			t.Fatalf("%s: Admit = %v, %+v; want a gate that treats the account as unknown", name, gate, refusal)
		}
		if err := readings.Save([]*coreauth.Auth{live}); err != nil {
			t.Fatalf("%s: Save: %v", name, err)
		}
		if saved := readSavedFile(t, policyPath); len(saved) != 1 {
			t.Fatalf("%s: saved = %+v, want claude-a", name, saved)
		}
	}
}

// (f) Run saves on its interval, and once more when its context ends.
func TestReadingsRunSavesOnIntervalAndAtStop(t *testing.T) {
	policyPath := writePolicyFile(t, emptyDocument)
	readings := OpenReadings(policyPath)
	a, _ := lowAccount("claude-a")
	var calls atomic.Int32
	secondCall := make(chan struct{})
	accounts := func() []*coreauth.Auth {
		if calls.Add(1) == 2 {
			close(secondCall)
		}
		return []*coreauth.Auth{a}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); readings.Run(ctx, accounts, time.Millisecond) }()
	<-secondCall // the first interval save has finished
	if saved := readSavedFile(t, policyPath); !saved["claude-a"].ObservedAt.Equal(a.Quota.ObservedAt) {
		t.Fatalf("after an interval: saved = %+v, want claude-a", saved)
	}
	cancel()
	<-done

	// The interval never fires here: only the final save can write.
	policyPath = writePolicyFile(t, emptyDocument)
	readings = OpenReadings(policyPath)
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	readings.Run(ctx, func() []*coreauth.Auth { return []*coreauth.Auth{a} }, time.Hour)
	if saved := readSavedFile(t, policyPath); !saved["claude-a"].ObservedAt.Equal(a.Quota.ObservedAt) {
		t.Fatalf("after the context ended: saved = %+v, want claude-a", saved)
	}
}

// A saved reading dated in the future (the clock stepped back across a
// restart, or a hand edit) counts as absent: it neither overrides a newer
// live reading nor stands in for a missing one, and Save drops it (review r1, F1).
func TestReadingsFutureSavedReadingCountsAsAbsent(t *testing.T) {
	now := time.Now().UTC()
	reset := now.Add(40 * time.Hour)
	policyPath := writePolicyFile(t, emptyDocument)
	future := account("claude", now.Add(10*time.Minute), claudeSignals("0.50", "0", reset, now.Add(time.Hour)))
	future.ID = "claude-a"
	if err := OpenReadings(policyPath).Save([]*coreauth.Auth{future}); err != nil {
		t.Fatal(err)
	}
	readings := OpenReadings(policyPath)
	if quota := readings.Quota(restarted(future)); !quota.ObservedAt.IsZero() {
		t.Fatalf("Quota without a live snapshot = %+v, want none: the saved reading is dated 10 minutes ahead", quota)
	}
	live := account("claude", now, claudeSignals("0.95", "0", reset, now.Add(time.Hour)))
	live.ID = future.ID
	for i := 0; i < 2; i++ {
		if err := readings.Save([]*coreauth.Auth{live}); err != nil {
			t.Fatal(err)
		}
	}
	if r := ReadWindow("claude", readings.Quota(live), WindowWeekly, 20, now); !r.Known || r.LeftPercent != 5 {
		t.Fatalf("the reserve rule sees %+v; the newer live reading says 5%% left", r)
	}
	if saved := readSavedFile(t, policyPath)[live.ID]; !saved.ObservedAt.Equal(now) {
		t.Fatalf("saved = %+v, want the live reading observed at %s", saved, now)
	}
}

// The zero value of Readings holds nothing and never panics (review r1, F3).
func TestReadingsZeroValueIsEmpty(t *testing.T) {
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("zero-value Readings panicked: %v", p)
		}
	}()
	var readings Readings
	live, _ := lowAccount("claude-a")
	if quota := readings.Quota(live); !quota.ObservedAt.Equal(live.Quota.ObservedAt) {
		t.Fatalf("Quota = %+v, want the live snapshot", quota)
	}
	if err := readings.Save(nil); err != nil {
		t.Fatalf("Save(nil) = %v, want nil: nothing to write", err)
	}
}
