package keypolicy

import (
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// AccountView says whether a key may use one account now, and why not.
type AccountView struct {
	AuthID   string             `json:"auth_id"`
	Label    string             `json:"label"`
	Provider string             `json:"provider"`
	Allowed  bool               `json:"allowed"`
	Windows  map[Window]Reading `json:"windows"`
	Reason   string             `json:"reason,omitempty"` // "below_reserve:weekly", "unknown_quota_denied:five_hour"
}

// Explain judges every account against the policy with the same rule as Gate.
// Account labels and IDs are for the operator; never show this to guests.
// readings may be nil; then only live snapshots count.
func Explain(policy Policy, auths []*coreauth.Auth, readings *Readings, now time.Time) []AccountView {
	minLeft := make(map[Window]int, len(policy.Reserves))
	for _, r := range policy.Reserves {
		minLeft[r.Window] = r.MinLeftPercent
	}
	views := make([]AccountView, 0, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		quota := readings.Quota(auth)
		_, reason := judge(policy, auth.Provider, quota, now)
		view := AccountView{AuthID: auth.ID, Label: auth.Label, Provider: auth.Provider, Allowed: reason == "", Reason: reason, Windows: map[Window]Reading{}}
		for _, w := range []Window{WindowWeekly, WindowFiveHour} {
			view.Windows[w] = ReadWindow(auth.Provider, quota, w, minLeft[w], now)
		}
		views = append(views, view)
	}
	return views
}
