package keypolicy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// ReadingsFile is the file, next to the policy file, that keeps each
// account's last quota reading across restarts.
const ReadingsFile = "quota-readings.json"

// futureSlack is how far ahead of the clock a saved reading may be dated and
// still count. A reading dated later (the clock stepped back across a
// restart, or a hand edit) would otherwise override every live reading and
// never go stale.
const futureSlack = time.Minute

// Readings keeps the last quota snapshot of each Claude and Codex account, so
// the reserve rule still knows an account's quota after a restart, before the
// account serves a request. CPA's own Auth.Quota stays in memory only and is
// never changed here.
type Readings struct {
	path  string
	mu    sync.Mutex                              // serializes Save
	saved atomic.Pointer[map[string]SavedReading] // auth ID -> snapshot; read under selection locks
}

// SavedReading is one account's quota snapshot, as CPA observed it.
type SavedReading struct {
	Provider   string            `json:"provider"`
	ObservedAt time.Time         `json:"observed_at"`
	Signals    map[string]string `json:"signals"`
}

// OpenReadings reads quota-readings.json from the policy file's folder. A
// missing or corrupt file starts empty with a warning; the reserve rule then
// treats accounts as unknown until they serve a request, as before.
func OpenReadings(policyPath string) *Readings {
	r := &Readings{path: filepath.Join(filepath.Dir(policyPath), ReadingsFile)}
	saved := map[string]SavedReading{}
	data, err := os.ReadFile(r.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		log.WithField("file", r.path).Warn("key policy: no saved quota readings; accounts read as unknown until they serve a request")
	case err != nil:
		log.WithField("file", r.path).WithError(err).Warn("key policy: could not read saved quota readings; starting without them")
	default:
		if errDecode := json.Unmarshal(data, &saved); errDecode != nil {
			log.WithField("file", r.path).WithError(errDecode).Warn("key policy: saved quota readings are corrupt; starting without them")
			saved = nil
		}
	}
	if saved == nil {
		saved = map[string]SavedReading{}
	}
	r.saved.Store(&saved)
	return r
}

// Quota returns the account's quota snapshot for the reserve rule: the newer
// of the live snapshot and the saved one. A saved reading of another provider
// is ignored. A nil Readings returns the live snapshot. It runs under the
// selection locks: no I/O, no blocking.
func (r *Readings) Quota(auth *coreauth.Auth) coreauth.QuotaState {
	if auth == nil {
		return coreauth.QuotaState{}
	}
	quota := auth.Quota
	if r == nil {
		return quota
	}
	saved, found := r.load()[auth.ID]
	if found && savedWins(auth, saved) {
		quota.ObservedAt = saved.ObservedAt
		quota.Signals = saved.Signals
	}
	return quota
}

// load returns the saved readings; the zero value of Readings has none.
func (r *Readings) load() map[string]SavedReading {
	if saved := r.saved.Load(); saved != nil {
		return *saved
	}
	return nil
}

// savedWins reports whether the saved reading is the account's newer snapshot.
// A reading dated more than futureSlack ahead of the clock counts as absent.
func savedWins(auth *coreauth.Auth, saved SavedReading) bool {
	return !saved.ObservedAt.IsZero() && normalizedProvider(saved.Provider) == normalizedProvider(auth.Provider) &&
		saved.ObservedAt.After(auth.Quota.ObservedAt) && !saved.ObservedAt.After(time.Now().Add(futureSlack))
}

// Save merges the listed accounts' live snapshots into the saved readings: each
// listed Claude or Codex account keeps its newer live or saved snapshot, and
// accounts no longer listed are dropped. It writes the file only when that
// changes it, atomically and with mode 0600.
func (r *Readings) Save(auths []*coreauth.Auth) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current := r.load()
	next := make(map[string]SavedReading, len(auths))
	for _, auth := range auths {
		if auth == nil || auth.ID == "" {
			continue
		}
		switch normalizedProvider(auth.Provider) {
		case "claude", "codex":
		default:
			continue
		}
		if saved, found := current[auth.ID]; found && savedWins(auth, saved) {
			next[auth.ID] = saved
		} else if !auth.Quota.ObservedAt.IsZero() {
			next[auth.ID] = SavedReading{Provider: auth.Provider, ObservedAt: auth.Quota.ObservedAt, Signals: maps.Clone(auth.Quota.Signals)}
		}
	}
	if sameReadings(current, next) {
		return nil
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("encode quota readings: %w", err)
	}
	if err := writeFileSynced(r.path, append(data, '\n')); err != nil {
		return fmt.Errorf("save quota readings: %w", err)
	}
	r.saved.Store(&next)
	return nil
}

func sameReadings(a, b map[string]SavedReading) bool {
	return maps.EqualFunc(a, b, func(x, y SavedReading) bool {
		return x.Provider == y.Provider && x.ObservedAt.Equal(y.ObservedAt) && maps.Equal(x.Signals, y.Signals)
	})
}

// Run saves the readings of the accounts every interval, and once more when
// ctx ends, so a clean stop keeps the latest readings.
func (r *Readings) Run(ctx context.Context, accounts func() []*coreauth.Auth, every time.Duration) {
	if r == nil || accounts == nil {
		return
	}
	save := func() {
		if err := r.Save(accounts()); err != nil {
			log.WithField("file", r.path).WithError(err).Warn("key policy: could not save quota readings")
		}
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			save()
			return
		case <-ticker.C:
			save()
		}
	}
}
