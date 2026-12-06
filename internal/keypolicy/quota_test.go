package keypolicy

import (
	"math"
	"strconv"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

var testNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func account(provider string, observed time.Time, signals map[string]string) *coreauth.Auth {
	return &coreauth.Auth{ID: provider + "-acct", Provider: provider, Quota: coreauth.QuotaState{ObservedAt: observed, Signals: signals}}
}

// readAccount reads a window from the account's live snapshot at testNow.
func readAccount(a *coreauth.Auth, w Window, minLeft int) Reading {
	return ReadWindow(a.Provider, a.Quota, w, minLeft, testNow)
}

func unix(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func claudeSignals(util7d, util5h string, reset7d, reset5h time.Time) map[string]string {
	return map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": util7d,
		"Anthropic-Ratelimit-Unified-7d-Reset":       unix(reset7d),
		"Anthropic-Ratelimit-Unified-7d-Status":      "allowed",
		"Anthropic-Ratelimit-Unified-5h-Utilization": util5h,
		"Anthropic-Ratelimit-Unified-5h-Reset":       unix(reset5h),
		"Anthropic-Ratelimit-Unified-5h-Status":      "allowed",
	}
}

func TestReadWindowClaude(t *testing.T) {
	reset7d := testNow.Add(40 * time.Hour)
	reset5h := testNow.Add(2 * time.Hour)
	acct := account("claude", testNow.Add(-time.Minute), claudeSignals("0.85", "0.30", reset7d, reset5h))

	weekly := ReadWindow(acct.Provider, acct.Quota, WindowWeekly, 20, testNow)
	// 100 * (1 - 0.85) = 15 percent left.
	if !weekly.Known || math.Abs(weekly.LeftPercent-15) > 1e-9 || !weekly.ResetAt.Equal(reset7d) {
		t.Fatalf("weekly = %+v, want known 15%% left resetting at %s", weekly, reset7d)
	}
	fiveHour := ReadWindow(acct.Provider, acct.Quota, WindowFiveHour, 20, testNow)
	if !fiveHour.Known || math.Abs(fiveHour.LeftPercent-70) > 1e-9 || !fiveHour.ResetAt.Equal(reset5h) {
		t.Fatalf("five-hour = %+v, want known 70%% left resetting at %s", fiveHour, reset5h)
	}
}

func TestReadWindowCodexPicksTheSetByWindowMinutes(t *testing.T) {
	observed := testNow.Add(-2 * time.Minute)
	weeklyReset := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	acct := account("codex", observed, map[string]string{
		// Primary is the five-hour window here, secondary the weekly one.
		"X-Codex-Primary-Used-Percent":          "40",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "3600",
		"X-Codex-Secondary-Used-Percent":        "85",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-At":            unix(weeklyReset),
		"X-Codex-Secondary-Reset-After-Seconds": "1",
	})
	weekly := ReadWindow(acct.Provider, acct.Quota, WindowWeekly, 20, testNow)
	if !weekly.Known || weekly.LeftPercent != 15 || !weekly.ResetAt.Equal(weeklyReset) {
		t.Fatalf("weekly = %+v, want 15%% left resetting at %s (Reset-At wins over Reset-After-Seconds)", weekly, weeklyReset)
	}
	fiveHour := ReadWindow(acct.Provider, acct.Quota, WindowFiveHour, 20, testNow)
	wantReset := observed.Add(time.Hour)
	if !fiveHour.Known || fiveHour.LeftPercent != 60 || !fiveHour.ResetAt.Equal(wantReset) {
		t.Fatalf("five-hour = %+v, want 60%% left resetting at observed+1h = %s", fiveHour, wantReset)
	}
}

func TestReadWindowAging(t *testing.T) {
	future := testNow.Add(30 * time.Hour)
	for _, tc := range []struct {
		name       string
		acct       *coreauth.Auth
		minLeft    int
		wantKnown  bool
		wantReason string
	}{
		{"above reserve, fresh", account("claude", testNow.Add(-14*time.Minute), claudeSignals("0.50", "0", future, future)), 20, true, ""},
		{"above reserve, 16 minutes old", account("claude", testNow.Add(-16*time.Minute), claudeSignals("0.50", "0", future, future)), 20, false, reasonStale},
		{"at reserve, a day old, reset ahead", account("claude", testNow.Add(-24*time.Hour), claudeSignals("0.80", "0", future, future)), 20, true, ""},
		{"below reserve, reset passed", account("claude", testNow.Add(-24*time.Hour), claudeSignals("0.95", "0", testNow.Add(-time.Second), future)), 20, false, reasonResetPassed},
		{"no signals", account("claude", testNow, nil), 20, false, reasonNoData},
		{"never observed", account("claude", time.Time{}, claudeSignals("0.5", "0", future, future)), 20, false, reasonNoData},
		{"api-key upstream", account("openai-compatibility", testNow, claudeSignals("0.95", "0", future, future)), 20, false, reasonUnsupported},
		{"codex without a weekly set", account("codex", testNow, map[string]string{"X-Codex-Primary-Used-Percent": "99", "X-Codex-Primary-Window-Minutes": "300"}), 20, false, reasonNoData},
	} {
		got := ReadWindow(tc.acct.Provider, tc.acct.Quota, WindowWeekly, tc.minLeft, testNow)
		if got.Known != tc.wantKnown || got.Reason != tc.wantReason {
			t.Errorf("%s: ReadWindow = %+v, want known=%v reason=%q", tc.name, got, tc.wantKnown, tc.wantReason)
		}
	}
}

func TestReadWindowRejectedReadingCountsFifteenMinutes(t *testing.T) {
	future := testNow.Add(21 * time.Hour)
	signals := claudeSignals("1.0", "0", future, future)
	signals["Anthropic-Ratelimit-Unified-7d-Status"] = "rejected"
	if got := readAccount(account("claude", testNow.Add(-10*time.Minute), signals), WindowWeekly, 20); !got.Known || got.LeftPercent != 0 {
		t.Fatalf("10-minute-old rejected reading = %+v, want known with 0%% left", got)
	}
	got := readAccount(account("claude", testNow.Add(-16*time.Minute), signals), WindowWeekly, 20)
	if got.Known || got.Reason != reasonRejected {
		t.Fatalf("16-minute-old rejected reading = %+v, want unknown (%s), not trusted until the reset 21 hours away", got, reasonRejected)
	}
	codex := map[string]string{"X-Codex-Primary-Used-Percent": "100", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Reset-At": unix(future), "X-Codex-Limit-Reached": "true"}
	if got := readAccount(account("codex", testNow.Add(-16*time.Minute), codex), WindowWeekly, 20); got.Known {
		t.Fatalf("16-minute-old codex limit-reached reading = %+v, want unknown", got)
	}
}

// TestReadingAtExactlyTheReserveBlocks: Claude reports utilization, so 0.70
// is exactly 30% left and must count as "at the reserve" for a 30% reserve,
// fresh or older than 15 minutes, until the window resets (review r1, F10).
func TestReadingAtExactlyTheReserveBlocks(t *testing.T) {
	reset := testNow.Add(time.Hour)
	policy := Policy{Models: ModelRule{Mode: ModelsAll}, Reserves: []Reserve{{Window: WindowWeekly, MinLeftPercent: 30}}}
	codex := func(observed time.Time) *coreauth.Auth {
		return account("codex", observed, map[string]string{
			"X-Codex-Primary-Used-Percent":   "70",
			"X-Codex-Primary-Window-Minutes": "10080",
			"X-Codex-Primary-Reset-At":       unix(reset),
		})
	}
	for name, acct := range map[string]*coreauth.Auth{
		"claude fresh":          account("claude", testNow.Add(-time.Minute), claudeSignals("0.70", "0.10", reset, reset)),
		"claude 16 minutes old": account("claude", testNow.Add(-16*time.Minute), claudeSignals("0.70", "0.10", reset, reset)),
		"codex fresh":           codex(testNow.Add(-time.Minute)),
		"codex 16 minutes old":  codex(testNow.Add(-16 * time.Minute)),
	} {
		reading := ReadWindow(acct.Provider, acct.Quota, WindowWeekly, 30, testNow)
		if !reading.Known || reading.LeftPercent != 30 {
			t.Errorf("%s: reading %+v, want known with exactly 30%% left", name, reading)
		}
		if _, reason := judge(policy, acct.Provider, acct.Quota, testNow); reason != "below_reserve:weekly" {
			t.Errorf("%s: judge reason %q, want below_reserve:weekly", name, reason)
		}
	}
}
