package keyspend

// Wire shapes: the one place that knows how Claude and Codex show a limit.
// Claude reads anthropic-ratelimit-unified-* headers and a rate_limit_error
// 429; Codex reads x-codex-{primary,secondary}-* headers, codex.rate_limits
// WebSocket events and a usage_limit_reached 429, which it never retries. The
// weekly window takes Codex's secondary slot, as on Codex accounts.

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

// Client is the shape a route's callers read.
type Client int

const (
	ClientGeneric Client = iota
	ClientClaude
	ClientCodex
)

// Family names a group of account limit headers. For a key with a limit, the
// key's headers replace every family the account sends.
type Family string

const (
	FamilyNone   Family = ""
	FamilyClaude Family = "claude"
	FamilyCodex  Family = "codex"
)

// planType is what the Codex usage endpoint reports for a key.
const planType = "team"

// ClientFor maps a handler's entry protocol to the shape its callers read.
func ClientFor(entryProtocol string) Client {
	switch entryProtocol {
	case "claude":
		return ClientClaude
	case "openai", "openai-response", "codex":
		return ClientCodex
	}
	return ClientGeneric
}

// HeaderFamily reports which limit family a header belongs to: Claude's
// unified rate-limit headers, or Codex's window, credit and limit headers
// (x-codex-primary-*, x-codex-<limit>-secondary-*, x-codex-active-limit, ...).
// Other x-codex-* headers, such as turn state, belong to none.
func HeaderFamily(name string) Family {
	lower := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(lower, "anthropic-ratelimit-unified-") {
		return FamilyClaude
	}
	if rest, ok := strings.CutPrefix(lower, "x-codex-"); ok {
		rest = "-" + rest
		for _, marker := range []string{"-primary-", "-secondary-", "-credits-", "limit"} {
			if strings.Contains(rest, marker) {
				return FamilyCodex
			}
		}
	}
	return FamilyNone
}

func unix(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}

func formatFloat(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func claudeStatus(s Standing) string {
	switch {
	case s.Exhausted():
		return "rejected"
	case s.UsedFraction() >= 0.8:
		return "allowed_warning"
	}
	return "allowed"
}

// Headers are the key's limit headers in the client's shape; nil for the generic client.
func Headers(c Client, w *Standing) http.Header {
	if w == nil {
		return nil
	}
	h := http.Header{}
	switch c {
	case ClientClaude:
		status, reset := claudeStatus(*w), unix(w.ResetsAt())
		h.Set("Anthropic-Ratelimit-Unified-Status", status)
		h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", formatFloat(round(w.UsedFraction(), 4)))
		h.Set("Anthropic-Ratelimit-Unified-7d-Reset", reset)
		h.Set("Anthropic-Ratelimit-Unified-7d-Status", status)
		h.Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day")
		h.Set("Anthropic-Ratelimit-Unified-Reset", reset)
	case ClientCodex:
		CodexWindowHeaders(h, "Secondary", 100*w.UsedFraction(), w.Kind.Length(), w.ResetsAt())
	default:
		return nil
	}
	return h
}

// CodexWindowHeaders sets one Codex limit window in slot "Primary" or "Secondary".
func CodexWindowHeaders(h http.Header, slot string, usedPercent float64, length time.Duration, resetsAt time.Time) {
	h.Set("X-Codex-"+slot+"-Used-Percent", formatFloat(round(usedPercent, 2)))
	h.Set("X-Codex-"+slot+"-Window-Minutes", strconv.Itoa(int(length.Minutes())))
	h.Set("X-Codex-"+slot+"-Reset-At", unix(resetsAt))
}

type claudeError struct {
	Type  string           `json:"type"`
	Error claudeErrorInner `json:"error"`
}

type claudeErrorInner struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type codexLimitError struct {
	Error codexLimitErrorInner `json:"error"`
}

type codexLimitErrorInner struct {
	Type               string `json:"type"`
	Message            string `json:"message"`
	ResetsAt           int64  `json:"resets_at"`
	ResetsInSeconds    int64  `json:"resets_in_seconds"`
	LimitWindowMinutes int64  `json:"limit_window_minutes"`
}

// cpaError is CPA's own refusal shape, the one key policies use.
type cpaError struct {
	Error cpaErrorInner `json:"error"`
}

type cpaErrorInner struct {
	Type      string `json:"type"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// RefusalResponse is the refusal in the client's shape: 429 at the cap with
// Retry-After at the window's reset, 403 for a model without a price, 503
// while the meter or the price book is missing.
func RefusalResponse(c Client, r *Refusal) (status int, body []byte, h http.Header) {
	h = http.Header{"Content-Type": []string{"application/json"}}
	var payload any
	switch r.Reason {
	case Exhausted:
		s := r.Standing
		resetsAt := s.ResetsAt()
		wait := int64(math.Ceil(resetsAt.Sub(s.Now).Seconds()))
		wait = max(wait, 1)
		message := fmt.Sprintf("This API key has reached its weekly usage limit of $%.2f. It resets at %s.",
			s.Cap.USD(), resetsAt.UTC().Format(time.RFC3339))
		status = http.StatusTooManyRequests
		for key, values := range Headers(c, &s) {
			h[key] = values
		}
		h.Set("Retry-After", strconv.FormatInt(wait, 10))
		switch c {
		case ClientClaude:
			payload = claudeError{Type: "error", Error: claudeErrorInner{Type: "rate_limit_error", Message: message}}
		case ClientCodex:
			payload = codexLimitError{Error: codexLimitErrorInner{Type: "usage_limit_reached", Message: message,
				ResetsAt: resetsAt.Unix(), ResetsInSeconds: wait, LimitWindowMinutes: int64(s.Kind.Length().Minutes())}}
		default:
			payload = cpaError{Error: cpaErrorInner{Type: "rate_limit_error", Code: "key_weekly_limit_reached", Message: message, Retryable: true}}
		}
	case Unpriced:
		message := fmt.Sprintf("model %q has no price, and this API key has a weekly usage limit; the operator must price it on the Model Price Management page", r.Model)
		status = http.StatusForbidden
		if c == ClientClaude {
			payload = claudeError{Type: "error", Error: claudeErrorInner{Type: "permission_error", Message: message}}
		} else {
			payload = cpaError{Error: cpaErrorInner{Type: "permission_error", Code: "model_not_priced", Message: message}}
		}
	default:
		message := "this API key has a weekly usage limit, and CPA has no price book or no usage file to enforce it; the operator must fix it"
		status = http.StatusServiceUnavailable
		if c == ClientClaude {
			payload = claudeError{Type: "error", Error: claudeErrorInner{Type: "api_error", Message: message}}
		} else {
			payload = cpaError{Error: cpaErrorInner{Type: "server_error", Code: "key_spend_unavailable", Message: message, Retryable: true}}
		}
	}
	body, _ = json.Marshal(payload)
	return status, body, h
}

type claudeWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    string  `json:"resets_at"`
}

type claudeUsage struct {
	FiveHour *claudeWindow `json:"five_hour"`
	SevenDay *claudeWindow `json:"seven_day"`
}

// ClaudeUsage is GET /api/oauth/usage: utilization is a percent here, unlike
// the 0-to-1 header. The five-hour window is null in this release.
func ClaudeUsage(w *Standing) []byte {
	var out claudeUsage
	if w != nil {
		out.SevenDay = &claudeWindow{Utilization: round(100*w.UsedFraction(), 2), ResetsAt: w.ResetsAt().UTC().Format(time.RFC3339)}
	}
	body, _ := json.Marshal(out)
	return body
}

type codexWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

type codexRateLimit struct {
	Allowed         bool         `json:"allowed"`
	LimitReached    bool         `json:"limit_reached"`
	PrimaryWindow   *codexWindow `json:"primary_window"`
	SecondaryWindow *codexWindow `json:"secondary_window"`
}

type codexUsage struct {
	PlanType  string         `json:"plan_type"`
	RateLimit codexRateLimit `json:"rate_limit"`
}

func codexWindowOf(w Standing) *codexWindow {
	return &codexWindow{
		UsedPercent:        round(100*w.UsedFraction(), 2),
		LimitWindowSeconds: int64(w.Kind.Length().Seconds()),
		ResetAfterSeconds:  max(int64(math.Ceil(w.ResetsAt().Sub(w.Now).Seconds())), 0),
		ResetAt:            w.ResetsAt().Unix(),
	}
}

// CodexUsage is GET /backend-api/wham/usage with the weekly window in the
// secondary slot and no primary window.
func CodexUsage(w *Standing) []byte {
	out := codexUsage{PlanType: planType, RateLimit: codexRateLimit{Allowed: true}}
	if w != nil {
		out.RateLimit.SecondaryWindow = codexWindowOf(*w)
		out.RateLimit.Allowed, out.RateLimit.LimitReached = !w.Exhausted(), w.Exhausted()
	}
	body, _ := json.Marshal(out)
	return body
}

type codexEventWindow struct {
	UsedPercent       float64 `json:"used_percent"`
	WindowMinutes     int64   `json:"window_minutes"`
	ResetAfterSeconds int64   `json:"reset_after_seconds"`
	ResetAt           int64   `json:"reset_at"`
}

type codexEventLimits struct {
	Allowed      bool              `json:"allowed"`
	LimitReached bool              `json:"limit_reached"`
	Primary      *codexEventWindow `json:"primary"`
	Secondary    *codexEventWindow `json:"secondary"`
}

type codexEvent struct {
	Type       string           `json:"type"`
	PlanType   string           `json:"plan_type"`
	RateLimits codexEventLimits `json:"rate_limits"`
}

// CodexRateLimitsEvent is the Responses WebSocket codex.rate_limits event with
// the key's weekly window in the secondary slot; nil without a weekly limit.
func CodexRateLimitsEvent(w *Standing) []byte {
	if w == nil {
		return nil
	}
	cw := codexWindowOf(*w)
	event := codexEvent{Type: "codex.rate_limits", PlanType: planType, RateLimits: codexEventLimits{
		Allowed: !w.Exhausted(), LimitReached: w.Exhausted(),
		Secondary: &codexEventWindow{UsedPercent: cw.UsedPercent, WindowMinutes: int64(w.Kind.Length().Minutes()),
			ResetAfterSeconds: cw.ResetAfterSeconds, ResetAt: cw.ResetAt},
	}}
	body, _ := json.Marshal(event)
	return body
}
