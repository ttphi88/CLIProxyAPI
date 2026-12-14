// Package keypolicy limits what each client API key may do: which models it may
// call and which shared accounts it may use, judged by how much of an account's
// weekly or five-hour quota window is left. Policies live in their own JSON file
// named by CPA_KEY_POLICY_FILE, keyed by the SHA-256 of the client key.
//
// Phi's fork: see README.md in this folder for the rules and the call sites.
package keypolicy

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

// SchemaVersion is the newest version of the stored document this CPA reads.
// Adding or renaming a field of Policy, Entry or Document requires a bump (see
// TestSchemaFieldsPinned). Schema 2 adds weekly_limit; a document without one
// is still written as schema 1 (storedSchema), so a CPA rolled back can read it.
const SchemaVersion = 2

// DefaultPolicyID names the policy that applies to keys without their own entry.
const DefaultPolicyID = "default"

// EnvFile names the environment variable that holds the policy file path.
const EnvFile = "CPA_KEY_POLICY_FILE"

const maxNoteLength = 500

// KeyHash is the lowercase hex SHA-256 of a client API key.
type KeyHash string

// HashKey returns the policy key for a client API key: the spend meter's
// hash, so policies and spend windows can't drift apart.
func HashKey(apiKey string) KeyHash {
	return KeyHash(keyspend.HashKey(apiKey))
}

func (h KeyHash) valid() bool {
	if len(h) != sha256.Size*2 {
		return false
	}
	for _, r := range h {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// PolicyID names either one key's entry or the default policy.
type PolicyID struct {
	Hash      KeyHash
	IsDefault bool
}

func (id PolicyID) String() string {
	if id.IsDefault {
		return DefaultPolicyID
	}
	return string(id.Hash)
}

// ParsePolicyID accepts "default" or a 64-character lowercase hex key hash.
func ParsePolicyID(raw string) (PolicyID, error) {
	if raw == DefaultPolicyID {
		return PolicyID{IsDefault: true}, nil
	}
	hash := KeyHash(raw)
	if !hash.valid() {
		return PolicyID{}, fmt.Errorf("policy id must be %q or a 64-character lowercase hex SHA-256 of the key", DefaultPolicyID)
	}
	return PolicyID{Hash: hash}, nil
}

// ModelMode says whether a key may call every model or only listed ones.
type ModelMode string

const (
	ModelsAll       ModelMode = "all"
	ModelsAllowlist ModelMode = "allowlist"
)

// ModelRule lists the models a key may call.
type ModelRule struct {
	Mode  ModelMode `json:"mode"`
	Allow []string  `json:"allow,omitempty"` // empty for all, required for allowlist
}

// Window names an account quota window.
type Window string

const (
	WindowWeekly   Window = "weekly"
	WindowFiveHour Window = "five_hour"
)

// UnknownQuota says what to do with an account whose window reading is unknown.
type UnknownQuota string

const (
	UnknownAllow UnknownQuota = "allow"
	UnknownDeny  UnknownQuota = "deny"
)

// Reserve keeps a key off accounts whose window has MinLeftPercent or less left.
type Reserve struct {
	Window         Window `json:"window"`
	MinLeftPercent int    `json:"min_left_percent"` // 1..99
}

// Policy is what an operator sets for one key or as the default.
type Policy struct {
	Note         string       `json:"note,omitempty"`
	Models       ModelRule    `json:"models"`
	Reserves     []Reserve    `json:"reserves,omitempty"`
	UnknownQuota UnknownQuota `json:"unknown_quota,omitempty"`
	WeeklyLimit  *WeeklyLimit `json:"weekly_limit,omitempty"` // schema 2
}

// Entry is a stored policy with its revision.
type Entry struct {
	Policy
	Revision  uint64    `json:"revision"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Document is the whole policy file.
type Document struct {
	Schema  int               `json:"schema"`
	Default *Entry            `json:"default,omitempty"`
	Keys    map[KeyHash]Entry `json:"keys"`
	// LastRevision is the last revision the store handed out. Every entry's
	// revision, the default's too, comes from it and it only grows, so an
	// entry deleted and created again never gets a revision an editor may
	// still hold. A file written before it existed loads with it at its
	// highest entry revision.
	LastRevision uint64 `json:"last_revision"`
}

// Validate refuses a policy that would be ambiguous or unsafe to enforce.
func (p Policy) Validate() error {
	if len(p.Note) > maxNoteLength {
		return fmt.Errorf("note is longer than %d characters", maxNoteLength)
	}
	switch p.Models.Mode {
	case ModelsAll:
		if len(p.Models.Allow) > 0 {
			return errors.New(`models.allow must be empty when models.mode is "all"`)
		}
	case ModelsAllowlist:
		if len(p.Models.Allow) == 0 {
			return errors.New(`models.allow needs at least one model when models.mode is "allowlist"`)
		}
		for _, pattern := range p.Models.Allow {
			if pattern == "" || strings.TrimSpace(pattern) != pattern {
				return fmt.Errorf("models.allow entry %q must be non-empty without surrounding spaces", pattern)
			}
			if _, errMatch := path.Match(pattern, ""); errMatch != nil {
				return fmt.Errorf("models.allow entry %q is not a valid pattern: %w", pattern, errMatch)
			}
			if matchesAuto, _ := path.Match(pattern, "auto"); matchesAuto || strings.EqualFold(pattern, "auto") {
				return fmt.Errorf(`models.allow entry %q matches "auto", which resolves to whichever model the registry lists first`, pattern)
			}
			if catchAll, _ := path.Match(pattern, catchAllProbe); catchAll {
				return fmt.Errorf(`models.allow entry %q matches any model name; use models.mode "all" to allow every model`, pattern)
			}
		}
	default:
		return fmt.Errorf(`models.mode must be "all" or "allowlist", got %q`, p.Models.Mode)
	}
	seen := make(map[Window]bool, len(p.Reserves))
	for _, r := range p.Reserves {
		if r.Window != WindowWeekly && r.Window != WindowFiveHour {
			return fmt.Errorf(`reserves.window must be "weekly" or "five_hour", got %q`, r.Window)
		}
		if seen[r.Window] {
			return fmt.Errorf("reserves lists the %s window twice", r.Window)
		}
		seen[r.Window] = true
		if r.MinLeftPercent < 1 || r.MinLeftPercent > 99 {
			return fmt.Errorf("reserves.min_left_percent must be 1..99, got %d", r.MinLeftPercent)
		}
	}
	switch p.UnknownQuota {
	case "", UnknownAllow, UnknownDeny:
	default:
		return fmt.Errorf(`unknown_quota must be "allow" or "deny", got %q`, p.UnknownQuota)
	}
	return p.WeeklyLimit.validate()
}

// AllowsModel reports whether the policy allows the model name the client sent.
// A thinking suffix such as "(high)" is ignored. Patterns use path.Match, whose
// "*" never crosses "/", so a prefixed route must be listed itself. An
// allowlist never allows "auto", which resolves to a model after the check.
func (p Policy) AllowsModel(requested string) bool {
	if p.Models.Mode == ModelsAll {
		return true
	}
	if p.Models.Mode != ModelsAllowlist {
		return false
	}
	name := strings.TrimSpace(requested)
	if parsed := thinking.ParseSuffix(name); parsed.ModelName != "" {
		name = strings.TrimSpace(parsed.ModelName)
	}
	if name == "" || strings.EqualFold(name, "auto") {
		return false
	}
	for _, pattern := range p.Models.Allow {
		if ok, _ := path.Match(pattern, name); ok {
			return true
		}
	}
	return false
}

func (p Policy) denyUnknown() bool { return p.UnknownQuota == UnknownDeny }

// catchAllProbe is a name no narrow pattern matches; a pattern that matches
// it allows (nearly) every model, like the refused lone "*".
const catchAllProbe = "zz-any-model-0"
