package keypolicy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// KeyList changes access.api-keys through the management handler's lock and
// writer; management.(*Handler) implements it in a fork file. It exists so
// this package does not import the management package.
type KeyList interface {
	APIKeys() []string
	// ChangeAPIKeys runs change under the handler's lock, saves the returned
	// list and applies it before returning. An error from change aborts
	// without saving.
	ChangeAPIKeys(ctx context.Context, change func(keys []string) ([]string, error)) ([]string, error)
	// WithAPIKeys runs fn with the current keys under the same lock, so a
	// policy write that depends on whether a hash is a key can't interleave
	// with a key change.
	WithAPIKeys(fn func(keys []string))
}

// CreateKeyRequest is the body of POST /key-policies/keys. A nil Policy leaves
// the key on the default policy.
type CreateKeyRequest struct {
	Key    string  `json:"key"`
	Policy *Policy `json:"policy"`
}

// RotateKeyRequest is the body of POST /key-policies/keys/{hash}/rotate.
type RotateKeyRequest struct {
	NewKey string `json:"new_key"`
}

// KeyChangeResponse answers the key lifecycle routes.
type KeyChangeResponse struct {
	APIKeys []string `json:"api_keys"`
	KeyHash KeyHash  `json:"key_hash"`
	Entry   *Entry   `json:"entry,omitempty"`
	// Warning reports a policy entry left behind after the key change was
	// saved. The entry is inert while its hash is not a key.
	Warning string `json:"warning,omitempty"`
}

type putPolicyRequest struct {
	ExpectedRevision *uint64 `json:"expected_revision"`
	Policy           *Policy `json:"policy"`
}

type entryView struct {
	Entry
	Active bool `json:"active"`
}

type documentView struct {
	Schema   int                   `json:"schema"`
	Status   string                `json:"status"`
	Error    string                `json:"error,omitempty"`
	Default  *Entry                `json:"default"`
	Keys     map[KeyHash]entryView `json:"keys"`
	ModelIDs []string              `json:"model_ids"`
}

// ManagementAPI serves /v0/management/key-policies.
type ManagementAPI struct {
	Store    *Store
	Keys     KeyList
	Accounts func() []*coreauth.Auth
	ModelIDs func() []string
	Readings *Readings // saved quota readings for the accounts view; may be nil
	// Meter holds the weekly spend windows and the price book; nil answers
	// the spend routes with 503.
	Meter *keyspend.Meter
}

var (
	errKeyExists   = errors.New("the API key already exists")
	errKeyNotFound = errors.New("no current API key has this hash")
	errPolicyInUse = errors.New("this hash is a current API key; delete the key with DELETE /key-policies/keys/{hash} to remove its policy")
)

// RegisterRoutes adds the routes to the authenticated management group.
func (a *ManagementAPI) RegisterRoutes(group gin.IRoutes) {
	group.GET("/key-policies", a.getDocument)
	group.PUT("/key-policies", a.replaceDocument)
	group.PUT("/key-policies/:id", a.putPolicy)
	group.DELETE("/key-policies/:id", a.deletePolicy)
	group.GET("/key-policies/:id/accounts", a.accounts)
	group.POST("/key-policies/keys", a.createKey)
	group.POST("/key-policies/keys/:hash/rotate", a.rotateKey)
	group.DELETE("/key-policies/keys/:hash", a.deleteKey)
	group.GET("/key-policies/prices", a.getPrices)
	group.PUT("/key-policies/prices", a.putPrices)
	group.GET("/key-policies/usage", a.usage)
	group.POST("/key-policies/:id/usage/reset", a.resetUsage)
}

func (a *ManagementAPI) getDocument(c *gin.Context) {
	view := documentView{Schema: SchemaVersion, Status: "ok", Keys: map[KeyHash]entryView{}, ModelIDs: a.modelIDs()}
	doc, err := a.Store.Document()
	if err != nil {
		view.Status, view.Error = "broken", err.Error()
		c.JSON(http.StatusOK, view)
		return
	}
	view.Schema = storedSchema(doc)
	active := activeHashes(a.Keys.APIKeys())
	view.Default = doc.Default
	for hash, entry := range doc.Keys {
		view.Keys[hash] = entryView{Entry: entry, Active: active[hash]}
	}
	c.JSON(http.StatusOK, view)
}

func (a *ManagementAPI) replaceDocument(c *gin.Context) {
	data, err := c.GetRawData()
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_body", "failed to read body")
		return
	}
	doc, err := DecodeDocument(data)
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_document", err.Error())
		return
	}
	if err := a.Store.Replace(doc); err != nil {
		a.writeStoreError(c, err)
		return
	}
	log.Info("key policy: store repaired with a whole document")
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (a *ManagementAPI) putPolicy(c *gin.Context) {
	id, ok := a.policyID(c, c.Param("id"))
	if !ok {
		return
	}
	body, ok := decodeStrict[putPolicyRequest](c)
	if !ok {
		return
	}
	if body.ExpectedRevision == nil || body.Policy == nil {
		writeError(c, http.StatusBadRequest, "invalid_body", "expected_revision and policy are required")
		return
	}
	if err := body.Policy.Validate(); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_policy", err.Error())
		return
	}
	if a.refuseLimitWithoutPrices(c, a.keptLimit(id), body.Policy.WeeklyLimit) {
		return
	}
	var entry Entry
	var err error
	if id.IsDefault {
		entry, err = a.Store.Put(id, *body.Policy, *body.ExpectedRevision)
	} else {
		// The key check and the write share the key-list lock, so a rotation
		// can't copy the old policy in between and drop this edit.
		err = errKeyNotFound
		a.Keys.WithAPIKeys(func(keys []string) {
			if activeHashes(keys)[id.Hash] {
				entry, err = a.Store.Put(id, *body.Policy, *body.ExpectedRevision)
			}
		})
	}
	if errors.Is(err, errKeyNotFound) {
		writeError(c, http.StatusNotFound, "key_not_found", err.Error())
		return
	}
	if err != nil {
		a.writeStoreErrorFor(c, id, err)
		return
	}
	log.WithField("policy", id.String()).WithField("revision", entry.Revision).Info("key policy: saved")
	c.JSON(http.StatusOK, entry)
}

func (a *ManagementAPI) deletePolicy(c *gin.Context) {
	id, ok := a.policyID(c, c.Param("id"))
	if !ok {
		return
	}
	expected, err := strconv.ParseUint(c.Query("expected_revision"), 10, 64)
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_query", "expected_revision is required")
		return
	}
	if id.IsDefault {
		err = a.Store.Delete(id, expected)
	} else {
		// The key check and the delete share the key-list lock, so a key
		// created or rotated onto this hash can't land in between and lose
		// its policy.
		a.Keys.WithAPIKeys(func(keys []string) {
			if activeHashes(keys)[id.Hash] {
				err = errPolicyInUse
				return
			}
			err = a.Store.Delete(id, expected)
		})
	}
	if errors.Is(err, errPolicyInUse) {
		writeError(c, http.StatusConflict, "policy_in_use", err.Error())
		return
	}
	if err != nil {
		a.writeStoreErrorFor(c, id, err)
		return
	}
	log.WithField("policy", id.String()).Info("key policy: deleted")
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (a *ManagementAPI) accounts(c *gin.Context) {
	id, ok := a.policyID(c, c.Param("id"))
	if !ok {
		return
	}
	doc, err := a.Store.Document()
	if err != nil {
		a.writeStoreError(c, err)
		return
	}
	var policy Policy
	if entry, found := doc.entry(id); found {
		policy = entry.Policy
	} else if !id.IsDefault && doc.Default != nil {
		policy = doc.Default.Policy
	}
	var auths []*coreauth.Auth
	if a.Accounts != nil {
		auths = a.Accounts()
	}
	c.JSON(http.StatusOK, gin.H{"accounts": Explain(policy, auths, a.Readings, time.Now())})
}

func (a *ManagementAPI) createKey(c *gin.Context) {
	body, ok := decodeStrict[CreateKeyRequest](c)
	if !ok {
		return
	}
	key := strings.TrimSpace(body.Key)
	if !validKey(key) {
		writeError(c, http.StatusBadRequest, "invalid_key", "key must be non-empty without spaces or control characters")
		return
	}
	if body.Policy != nil {
		if err := body.Policy.Validate(); err != nil {
			writeError(c, http.StatusBadRequest, "invalid_policy", err.Error())
			return
		}
	}
	hash := HashKey(key)
	if !a.meterOrUnavailable(c) || a.refuseLimitWithoutPrices(c, nil, a.newKeyLimit(body.Policy)) {
		return
	}
	var entry *Entry
	var issueErr error
	keys, err := a.Keys.ChangeAPIKeys(c.Request.Context(), func(keys []string) ([]string, error) {
		if listsKey(keys, key) {
			return nil, errKeyExists
		}
		// The policy is written before the key list, so the key is never
		// active without it. Without a policy the key follows the default:
		// an inert entry left under its hash is removed, as rotate does.
		if body.Policy != nil {
			written, errPut := a.putForHash(hash, *body.Policy)
			if errPut != nil {
				return nil, errPut
			}
			entry = written
		} else if errDel := a.deleteForHash(hash); errDel != nil {
			return nil, errDel
		}
		// A value rotated away earlier gets its own spend windows again. Last
		// and under the key-list lock, so it orders with every rotation; an
		// unsaved key list leaves a hash that is no key on its own windows,
		// which nothing charges.
		issueErr = a.Meter.Issue(string(hash))
		return append(keys, key), nil
	})
	if err != nil {
		a.writeKeyChangeError(c, err)
		return
	}
	resp := KeyChangeResponse{APIKeys: keys, KeyHash: hash, Entry: entry}
	if issueErr != nil {
		log.WithField("key_hash", hash).WithError(issueErr).Error("key policy: key created but its spend ownership was not saved")
		resp.Warning = "the key was created, but saving its spend ownership failed: " + issueErr.Error()
	}
	log.WithField("key_hash", hash).Info("key policy: key created")
	c.JSON(http.StatusOK, resp)
}

func (a *ManagementAPI) rotateKey(c *gin.Context) {
	oldHash, ok := a.keyHash(c)
	if !ok {
		return
	}
	body, ok := decodeStrict[RotateKeyRequest](c)
	if !ok {
		return
	}
	newKey := strings.TrimSpace(body.NewKey)
	if !validKey(newKey) {
		writeError(c, http.StatusBadRequest, "invalid_key", "new_key must be non-empty without spaces or control characters")
		return
	}
	newHash := HashKey(newKey)
	// The spend moves with the key or the rotation doesn't happen.
	if !a.meterOrUnavailable(c) {
		return
	}
	var entry *Entry
	var oldEntry *Entry
	moved := false
	var moveErr error
	keys, err := a.Keys.ChangeAPIKeys(c.Request.Context(), func(keys []string) ([]string, error) {
		if !activeHashes(keys)[oldHash] {
			return nil, errKeyNotFound
		}
		if listsKey(keys, newKey) {
			return nil, errKeyExists
		}
		doc, errDoc := a.Store.Document()
		if errDoc != nil {
			return nil, errDoc
		}
		// The new key gets exactly the old key's policy, or none, before it is
		// saved; an inert entry left under the new hash is replaced or removed.
		if current, found := doc.Keys[oldHash]; found {
			oldEntry = &current
			written, errPut := a.putForHash(newHash, current.Policy)
			if errPut != nil {
				return nil, errPut
			}
			entry = written
		} else if errDel := a.deleteForHash(newHash); errDel != nil {
			return nil, errDel
		}
		// Every entry that authenticates as the old key goes: the first is
		// replaced by the new key, duplicates are dropped.
		next := make([]string, 0, len(keys))
		for _, k := range keys {
			if keyHashOf(k) != oldHash {
				next = append(next, k)
			} else if !slices.Contains(next, newKey) {
				next = append(next, newKey)
			}
		}
		// The spend moves last and under the key-list lock, so rotations
		// reach the meter in the order they reach the key list.
		moved, moveErr = true, a.Meter.Move(string(oldHash), string(newHash))
		return next, nil
	})
	if err != nil {
		if moved {
			a.undoMove(oldHash, newHash)
		}
		a.writeKeyChangeError(c, err)
		return
	}
	resp := KeyChangeResponse{APIKeys: keys, KeyHash: newHash, Entry: entry}
	if oldEntry != nil && oldHash != newHash {
		resp.Warning = a.removeOrphan(oldHash)
	}
	if moveErr != nil {
		log.WithField("old_key_hash", oldHash).WithField("key_hash", newHash).WithError(moveErr).Error("key policy: key rotated but its spend window was not saved")
		resp.Warning = strings.TrimSpace(resp.Warning + " the key was rotated, but saving its spend window failed: " + moveErr.Error())
	}
	log.WithField("old_key_hash", oldHash).WithField("key_hash", newHash).Info("key policy: key rotated")
	c.JSON(http.StatusOK, resp)
}

func (a *ManagementAPI) deleteKey(c *gin.Context) {
	hash, ok := a.keyHash(c)
	if !ok {
		return
	}
	if _, err := a.Store.Document(); err != nil {
		a.writeStoreError(c, err)
		return
	}
	keys, err := a.Keys.ChangeAPIKeys(c.Request.Context(), func(keys []string) ([]string, error) {
		if !activeHashes(keys)[hash] {
			return nil, errKeyNotFound
		}
		// Every entry that authenticates as the key goes, duplicates too.
		return slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return keyHashOf(k) == hash }), nil
	})
	if err != nil {
		a.writeKeyChangeError(c, err)
		return
	}
	// The key goes first, then its policy: a crash in between leaves only an
	// inert entry whose hash is not a key.
	resp := KeyChangeResponse{APIKeys: keys, KeyHash: hash, Warning: a.removeOrphan(hash)}
	log.WithField("key_hash", hash).Info("key policy: key deleted")
	c.JSON(http.StatusOK, resp)
}

// undoMove gives the spend back to the old key after the key list it moved
// with was not saved. It runs under the key-list lock and only while the old
// key is still a key and the new one isn't, so it can't undo a later change.
func (a *ManagementAPI) undoMove(oldHash, newHash KeyHash) {
	var err error
	a.Keys.WithAPIKeys(func(keys []string) {
		if active := activeHashes(keys); active[oldHash] && !active[newHash] {
			err = a.Meter.Move(string(newHash), string(oldHash))
		}
	})
	if err != nil {
		log.WithField("key_hash", oldHash).WithError(err).Error("key policy: the rotation failed and giving the spend back was not saved")
	}
}

// putForHash writes policy as the key's own entry, overwriting an inert one.
func (a *ManagementAPI) putForHash(hash KeyHash, policy Policy) (*Entry, error) {
	doc, err := a.Store.Document()
	if err != nil {
		return nil, err
	}
	written, err := a.Store.Put(PolicyID{Hash: hash}, policy, doc.Keys[hash].Revision)
	if err != nil {
		return nil, err
	}
	return &written, nil
}

// deleteForHash removes the hash's own entry if it has one.
func (a *ManagementAPI) deleteForHash(hash KeyHash) error {
	for attempt := 0; attempt < 3; attempt++ {
		doc, err := a.Store.Document()
		if err != nil {
			return err
		}
		current, found := doc.Keys[hash]
		if !found {
			return nil
		}
		err = a.Store.Delete(PolicyID{Hash: hash}, current.Revision)
		if !errors.Is(err, ErrRevisionMismatch) && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return ErrRevisionMismatch
}

// removeOrphan deletes the policy of a hash that is no longer a key. It runs
// under the key-list lock and keeps the entry when the hash became a key again
// meanwhile (a create of the same key). A failure leaves an inert entry, which
// is logged and returned as a warning.
func (a *ManagementAPI) removeOrphan(hash KeyHash) string {
	var err error
	a.Keys.WithAPIKeys(func(keys []string) {
		if !activeHashes(keys)[hash] {
			err = a.deleteForHash(hash)
		}
	})
	if err != nil {
		log.WithField("key_hash", hash).WithError(err).Error("key policy: key changed but its old policy entry was kept")
		return fmt.Sprintf("the key change was saved, but the policy entry for %s was kept: %v", hash, err)
	}
	return ""
}

func (a *ManagementAPI) modelIDs() []string {
	if a.ModelIDs == nil {
		return []string{}
	}
	ids := a.ModelIDs()
	if ids == nil {
		return []string{}
	}
	return ids
}

func (a *ManagementAPI) policyID(c *gin.Context, raw string) (PolicyID, bool) {
	id, err := ParsePolicyID(raw)
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_policy_id", err.Error())
		return PolicyID{}, false
	}
	return id, true
}

func (a *ManagementAPI) keyHash(c *gin.Context) (KeyHash, bool) {
	hash := KeyHash(c.Param("hash"))
	if !hash.valid() {
		writeError(c, http.StatusBadRequest, "invalid_key_hash", "key hash must be a 64-character lowercase hex SHA-256")
		return "", false
	}
	return hash, true
}

func (a *ManagementAPI) writeStoreErrorFor(c *gin.Context, id PolicyID, err error) {
	if errors.Is(err, ErrRevisionMismatch) {
		var current *Entry
		if doc, errDoc := a.Store.Document(); errDoc == nil {
			if entry, found := doc.entry(id); found {
				current = &entry
			}
		}
		c.JSON(http.StatusConflict, gin.H{"error": "revision_mismatch", "message": "someone else saved this policy first", "current": current})
		return
	}
	a.writeStoreError(c, err)
}

func (a *ManagementAPI) writeStoreError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ErrRevisionMismatch):
		writeError(c, http.StatusConflict, "revision_mismatch", err.Error())
	case errors.Is(err, ErrNotFound):
		writeError(c, http.StatusNotFound, "policy_not_found", err.Error())
	case errors.Is(err, ErrStoreBroken):
		writeError(c, http.StatusServiceUnavailable, "key_policy_unavailable", err.Error())
	case errors.Is(err, ErrStoreNotBroken):
		writeError(c, http.StatusConflict, "store_not_broken", err.Error())
	default:
		log.WithError(err).Error("key policy: store write failed")
		writeError(c, http.StatusInternalServerError, "key_policy_write_failed", err.Error())
	}
}

func (a *ManagementAPI) writeKeyChangeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errKeyExists):
		writeError(c, http.StatusConflict, "key_exists", err.Error())
	case errors.Is(err, errKeyNotFound):
		writeError(c, http.StatusNotFound, "key_not_found", err.Error())
	default:
		a.writeStoreError(c, err)
	}
}

// decodeStrict refuses unknown fields, so an older CPA answers 400 instead of
// silently dropping a field a newer client set.
func decodeStrict[T any](c *gin.Context) (T, bool) {
	var out T
	data, err := c.GetRawData()
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_body", "failed to read body")
		return out, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_body", err.Error())
		return out, false
	}
	if err := requireEnd(decoder); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_body", err.Error())
		return out, false
	}
	return out, true
}

func validKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// keyHashOf hashes a key-list entry the way the access provider compares it:
// trimmed. A blank entry authenticates nothing and has no hash.
func keyHashOf(entry string) KeyHash {
	key := strings.TrimSpace(entry)
	if key == "" {
		return ""
	}
	return HashKey(key)
}

// activeHashes returns the hashes of the keys that authenticate.
func activeHashes(keys []string) map[KeyHash]bool {
	out := make(map[KeyHash]bool, len(keys))
	for _, entry := range keys {
		if hash := keyHashOf(entry); hash != "" {
			out[hash] = true
		}
	}
	return out
}

// listsKey reports whether some entry authenticates as key.
func listsKey(keys []string, key string) bool {
	return activeHashes(keys)[HashKey(key)]
}

func writeError(c *gin.Context, status int, code, message string) {
	c.JSON(status, gin.H{"error": code, "message": message})
}
