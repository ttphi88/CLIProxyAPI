package keypolicy

// Phi's fork: weekly spend limits per client key. The meter (internal/keyspend)
// counts every key's spend; this file turns a policy's weekly_limit into the
// meter's limits and its decisions into refusals.

import (
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
)

// maxWeeklyLimitUSD bounds a limit so its micro-dollars fit comfortably in an int64.
const maxWeeklyLimitUSD = 1_000_000

// WeeklyLimit caps a key's spend in its 7-day window, in USD.
type WeeklyLimit struct {
	USD float64 `json:"usd"`
}

func (l *WeeklyLimit) validate() error {
	if l == nil {
		return nil
	}
	if math.IsNaN(l.USD) || math.IsInf(l.USD, 0) || l.USD <= 0 || l.USD > maxWeeklyLimitUSD {
		return fmt.Errorf("weekly_limit.usd must be above 0 and at most %d", maxWeeklyLimitUSD)
	}
	if keyspend.MicrosFromUSD(l.USD) < 1 {
		return errors.New("weekly_limit.usd must be at least 0.000001")
	}
	return nil
}

// storedSchema is 2 when any entry has a weekly_limit and 1 otherwise, so a file
// without limits stays readable by a CPA rolled back to schema 1.
func storedSchema(doc Document) int {
	if doc.Default != nil && doc.Default.WeeklyLimit != nil {
		return 2
	}
	for _, entry := range doc.Keys {
		if entry.WeeklyLimit != nil {
			return 2
		}
	}
	return 1
}

func spendLimits(p Policy) []keyspend.Limit {
	if p.WeeklyLimit == nil {
		return nil
	}
	return []keyspend.Limit{{Kind: keyspend.Weekly, Cap: keyspend.MicrosFromUSD(p.WeeklyLimit.USD)}}
}

// WithMeter gives the enforcer the spend meter; nil refuses every key with a
// weekly limit (503), because its spend can't be counted.
func (e *Enforcer) WithMeter(meter *keyspend.Meter) *Enforcer {
	if e != nil {
		e.meter = meter
	}
	return e
}

// Meter is the enforcer's spend meter, nil when it could not be opened.
func (e *Enforcer) Meter() *keyspend.Meter {
	if e == nil {
		return nil
	}
	return e.meter
}

// AdmitSpend runs after routing with the billing models of the call. It
// refuses a key with a weekly limit that has reached it, or that calls a model
// without a price, in the entry protocol's shape.
func (e *Enforcer) AdmitSpend(apiKey, entryProtocol string, billingModels []string) *interfaces.ErrorMessage {
	policy, ok, refusal := e.policyFor(apiKey)
	if refusal != nil || !ok {
		return refusal
	}
	limits := spendLimits(policy)
	if len(limits) == 0 {
		return nil
	}
	decision := e.meter.Admit(string(HashKey(apiKey)), limits, billingModels, e.now())
	if decision.Refusal == nil {
		return nil
	}
	status, body, headers := keyspend.RefusalResponse(keyspend.ClientFor(entryProtocol), decision.Refusal)
	// The Responses WebSocket builds its error event's headers from Addon.
	addon := headers.Clone()
	addon.Del("Content-Type")
	return &interfaces.ErrorMessage{
		StatusCode:     status,
		Error:          &refusalError{status: status, body: body},
		DirectResponse: true,
		Body:           body,
		Headers:        headers,
		Addon:          addon,
	}
}

// SpendUnavailable reports a key with a weekly limit whose spend CPA can't
// count (keyspend.Meter.CanCount, the check admission makes): its calls get
// 503. A key without a limit is never unavailable.
func (e *Enforcer) SpendUnavailable(apiKey string) bool {
	return e.HasWeeklyLimit(apiKey) && !e.meter.CanCount()
}

// HasWeeklyLimit reports whether the key's policy sets a weekly limit.
func (e *Enforcer) HasWeeklyLimit(apiKey string) bool {
	policy, ok, refusal := e.policyFor(apiKey)
	return refusal == nil && ok && policy.WeeklyLimit != nil
}

// SpendStandings returns the key's position in each limited window, nil for a
// key without a weekly limit.
func (e *Enforcer) SpendStandings(apiKey string) []keyspend.Standing {
	policy, ok, refusal := e.policyFor(apiKey)
	if refusal != nil || !ok {
		return nil
	}
	limits := spendLimits(policy)
	if len(limits) == 0 || e.meter == nil {
		return nil
	}
	return e.meter.Standings(string(HashKey(apiKey)), limits, e.now())
}

// SpendHeaders are the key's limit headers in the entry protocol's shape, nil
// for a key without a weekly limit or a protocol without a shape.
func (e *Enforcer) SpendHeaders(apiKey, entryProtocol string) http.Header {
	standings := e.SpendStandings(apiKey)
	if len(standings) == 0 {
		return nil
	}
	return keyspend.Headers(keyspend.ClientFor(entryProtocol), standings)
}
