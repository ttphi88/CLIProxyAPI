package keypolicy

import (
	"math"
	"strconv"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// freshFor is how long a reading above the reserve, or one taken from a
// rejected response, still counts. A reading at or below the reserve stays
// true until its window resets, because usage only grows inside a window.
const freshFor = 15 * time.Minute

// Reasons a reading is unknown.
const (
	reasonUnsupported = "unsupported_provider"
	reasonNoData      = "no_data"
	reasonResetPassed = "reset_passed"
	reasonStale       = "stale"
	reasonRejected    = "rejected_reading_expired"
)

// Reading is what CPA last observed about one quota window of one account.
type Reading struct {
	Known       bool      `json:"known"`
	LeftPercent float64   `json:"left_percent"`
	ResetAt     time.Time `json:"reset_at"`
	ObservedAt  time.Time `json:"observed_at"`
	Reason      string    `json:"reason,omitempty"`
}

// rawWindow is one window as parsed from the signals, before aging.
type rawWindow struct {
	left     float64
	resetAt  time.Time
	rejected bool
}

// ReadWindow reads the window from an account's quota snapshot, the one CPA
// keeps in Auth.Quota or the saved one (Readings.Quota). It never calls a
// provider. minLeft is the reserve the reading is judged against, because
// readings at or below it age differently from readings above it.
func ReadWindow(provider string, quota coreauth.QuotaState, w Window, minLeft int, now time.Time) Reading {
	observed := quota.ObservedAt
	var raw rawWindow
	var ok bool
	switch normalizedProvider(provider) {
	case "claude":
		raw, ok = claudeWindow(quota.Signals, w)
	case "codex":
		raw, ok = codexWindow(quota.Signals, w, observed)
	default:
		return Reading{Reason: reasonUnsupported}
	}
	if !ok || observed.IsZero() {
		return Reading{Reason: reasonNoData}
	}
	reading := Reading{LeftPercent: raw.left, ResetAt: raw.resetAt, ObservedAt: observed}
	switch {
	case !raw.resetAt.IsZero() && !raw.resetAt.After(now):
		reading.Reason = reasonResetPassed
	case raw.rejected && now.Sub(observed) > freshFor:
		reading.Reason = reasonRejected
	case raw.rejected:
		reading.Known = true
	case raw.left <= float64(minLeft) && !raw.resetAt.IsZero():
		reading.Known = true
	case now.Sub(observed) > freshFor:
		reading.Reason = reasonStale
	default:
		reading.Known = true
	}
	return reading
}

// claudeWindow reads Anthropic-Ratelimit-Unified-{7d,5h}-{Utilization,Reset,Status}.
func claudeWindow(signals map[string]string, w Window) (rawWindow, bool) {
	prefix := "Anthropic-Ratelimit-Unified-7d-"
	if w == WindowFiveHour {
		prefix = "Anthropic-Ratelimit-Unified-5h-"
	}
	utilization, ok := parseFloat(signals[prefix+"Utilization"])
	if !ok {
		return rawWindow{}, false
	}
	raw := rawWindow{left: clampPercent(100 * (1 - utilization))}
	if reset, okReset := parseInt(signals[prefix+"Reset"]); okReset && reset > 0 {
		raw.resetAt = time.Unix(reset, 0).UTC()
	}
	raw.rejected = strings.EqualFold(strings.TrimSpace(signals[prefix+"Status"]), "rejected") ||
		strings.EqualFold(strings.TrimSpace(signals["Anthropic-Ratelimit-Unified-Status"]), "rejected")
	return raw, true
}

// codexWindow reads the X-Codex-Primary-* or -Secondary-* set whose
// Window-Minutes is 10080 (weekly) or 300 (five hours).
func codexWindow(signals map[string]string, w Window, observed time.Time) (rawWindow, bool) {
	minutes := int64(10080)
	if w == WindowFiveHour {
		minutes = 300
	}
	for _, set := range []string{"X-Codex-Primary-", "X-Codex-Secondary-"} {
		if got, ok := parseInt(signals[set+"Window-Minutes"]); !ok || got != minutes {
			continue
		}
		used, ok := parseFloat(signals[set+"Used-Percent"])
		if !ok {
			return rawWindow{}, false
		}
		raw := rawWindow{left: clampPercent(100 - used)}
		if at, okAt := parseInt(signals[set+"Reset-At"]); okAt && at > 0 {
			raw.resetAt = time.Unix(at, 0).UTC()
		} else if after, okAfter := parseInt(signals[set+"Reset-After-Seconds"]); okAfter && after >= 0 && !observed.IsZero() {
			raw.resetAt = observed.Add(time.Duration(after) * time.Second).UTC()
		}
		raw.rejected = strings.EqualFold(strings.TrimSpace(signals["X-Codex-Limit-Reached"]), "true") ||
			strings.EqualFold(strings.TrimSpace(signals["X-Codex-Allowed"]), "false")
		return raw, true
	}
	return rawWindow{}, false
}

func normalizedProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

func parseFloat(raw string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func parseInt(raw string) (int64, bool) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return v, err == nil
}

// clampPercent keeps v within 0..100 and rounds it to six decimals, so a
// reading computed from a fraction (Claude's 0.70 utilization) compares
// exactly with the integer reserve instead of landing a hair above it.
func clampPercent(v float64) float64 {
	return math.Max(0, math.Min(100, math.Round(v*1e6)/1e6))
}
