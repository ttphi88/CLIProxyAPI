package keyspend

import (
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

func TestHeaderFamily(t *testing.T) {
	for name, want := range map[string]Family{
		"anthropic-ratelimit-unified-7d-utilization": FamilyClaude,
		"Anthropic-Ratelimit-Unified-Status":         FamilyClaude,
		"X-Codex-Primary-Used-Percent":               FamilyCodex,
		"x-codex-secondary-reset-at":                 FamilyCodex,
		"x-codex-bengalfox-primary-used-percent":     FamilyCodex,
		"x-codex-active-limit":                       FamilyCodex,
		"x-codex-limit-reached":                      FamilyCodex,
		"x-codex-credits-balance":                    FamilyCodex,
		"x-codex-turn-state":                         FamilyNone,
		"anthropic-ratelimit-requests-remaining":     FamilyNone,
		"retry-after":                                FamilyNone,
	} {
		if got := HeaderFamily(name); got != want {
			t.Errorf("HeaderFamily(%q) = %q, want %q", name, got, want)
		}
	}
}

// A window from t0 with $1.30 of a $2 cap, read a day later.
func sampleStanding() Standing {
	return Standing{Limit: Limit{Kind: Weekly, Cap: 2_000_000},
		Window: Window{ID: "w", StartedAt: t0, Spent: 1_300_000}, Now: t0.Add(24 * time.Hour)}
}

func TestHeadersUseTheWeeklySlot(t *testing.T) {
	reset := "1797840000" // t0 + 7 days
	codex := Headers(ClientCodex, []Standing{sampleStanding()})
	if codex.Get("X-Codex-Secondary-Used-Percent") != "65" || codex.Get("X-Codex-Secondary-Window-Minutes") != "10080" ||
		codex.Get("X-Codex-Secondary-Reset-At") != reset {
		t.Fatalf("Codex headers %v", codex)
	}
	for name := range codex {
		if strings.Contains(strings.ToLower(name), "primary") {
			t.Fatalf("Codex headers fill the primary slot: %v", codex)
		}
	}
	claude := Headers(ClientClaude, []Standing{sampleStanding()})
	if claude.Get("Anthropic-Ratelimit-Unified-7d-Utilization") != "0.65" || claude.Get("Anthropic-Ratelimit-Unified-7d-Reset") != reset ||
		claude.Get("Anthropic-Ratelimit-Unified-7d-Status") != "allowed" || claude.Get("Anthropic-Ratelimit-Unified-Representative-Claim") != "seven_day" {
		t.Fatalf("Claude headers %v", claude)
	}
	if Headers(ClientGeneric, []Standing{sampleStanding()}) != nil {
		t.Fatal("the generic client got limit headers")
	}
}

func TestCodexRefusalIsUsageLimitReached(t *testing.T) {
	s := sampleStanding()
	s.Spent = s.Cap
	status, body, h := RefusalResponse(ClientCodex, &Refusal{Reason: Exhausted, Standing: s})
	root := ojson.ParseBytes(body)
	if status != 429 || root.Get("error.type").String() != "usage_limit_reached" || root.Get("error.resets_at").Int() != 1797840000 ||
		root.Get("error.limit_window_minutes").Int() != 10080 || root.Get("error.resets_in_seconds").Int() != 6*86400 || h.Get("Retry-After") != "518400" {
		t.Fatalf("refusal %d %s %v", status, body, h)
	}
	status, body, _ = RefusalResponse(ClientClaude, &Refusal{Reason: Exhausted, Standing: s})
	if root = ojson.ParseBytes(body); status != 429 || root.Get("type").String() != "error" || root.Get("error.type").String() != "rate_limit_error" {
		t.Fatalf("Claude refusal %d %s", status, body)
	}
}
