package keypolicy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
)

// fakeKeys is an in-memory KeyList that can fail its next save.
type fakeKeys struct {
	mu       sync.Mutex
	keys     []string
	failSave bool
}

func (f *fakeKeys) APIKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.keys)
}

func (f *fakeKeys) ChangeAPIKeys(_ context.Context, change func([]string) ([]string, error)) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	next, err := change(slices.Clone(f.keys))
	if err != nil {
		return nil, err
	}
	if f.failSave {
		return nil, errors.New("disk full")
	}
	f.keys = next
	return slices.Clone(next), nil
}

func (f *fakeKeys) WithAPIKeys(fn func([]string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(slices.Clone(f.keys))
}

type mgmtHarness struct {
	t      *testing.T
	engine *gin.Engine
	store  *Store
	keys   *fakeKeys
	meter  *keyspend.Meter
}

func newMgmtHarness(t *testing.T, content string, keys ...string) *mgmtHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	meter, err := keyspend.Open(filepath.Join(t.TempDir(), keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	h := &mgmtHarness{t: t, engine: gin.New(), store: OpenStore(writePolicyFile(t, content)), keys: &fakeKeys{keys: keys}, meter: meter}
	api := &ManagementAPI{Store: h.store, Keys: h.keys, ModelIDs: func() []string { return []string{"gpt-6-luna"} }, Meter: meter}
	api.RegisterRoutes(h.engine.Group("/v0/management"))
	return h
}

func (h *mgmtHarness) do(method, path, body string) (int, map[string]any) {
	h.t.Helper()
	req := httptest.NewRequest(method, "/v0/management"+path, bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.engine.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			h.t.Fatalf("%s %s: body %q is not JSON", method, path, rec.Body.String())
		}
	}
	return rec.Code, out
}

const guestPolicyJSON = `{"models":{"mode":"allowlist","allow":["gpt-6-luna"]},"reserves":[{"window":"weekly","min_left_percent":20}]}`

func TestManagementCreateRotateDeleteKey(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, ownerKey)

	code, out := h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1","policy":`+guestPolicyJSON+`}`)
	if code != http.StatusOK || out["key_hash"] != string(HashKey("guest-1")) {
		t.Fatalf("create = %d %v", code, out)
	}
	if !slices.Equal(h.keys.APIKeys(), []string{ownerKey, "guest-1"}) {
		t.Fatalf("keys after create = %v", h.keys.APIKeys())
	}
	if _, ok, _ := h.store.Lookup(HashKey("guest-1")); !ok {
		t.Fatal("create did not store the policy")
	}
	if code, _ := h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1"}`); code != http.StatusConflict {
		t.Fatalf("creating an existing key = %d, want 409", code)
	}

	code, out = h.do(http.MethodPost, "/key-policies/keys/"+string(HashKey("guest-1"))+"/rotate", `{"new_key":"guest-2"}`)
	if code != http.StatusOK || out["key_hash"] != string(HashKey("guest-2")) || out["warning"] != nil {
		t.Fatalf("rotate = %d %v", code, out)
	}
	if !slices.Equal(h.keys.APIKeys(), []string{ownerKey, "guest-2"}) {
		t.Fatalf("keys after rotate = %v", h.keys.APIKeys())
	}
	if p, ok, _ := h.store.Lookup(HashKey("guest-2")); !ok || p.Models.Allow[0] != "gpt-6-luna" {
		t.Fatalf("rotate did not move the policy: %+v %v", p, ok)
	}
	if _, ok, _ := h.store.Lookup(HashKey("guest-1")); ok {
		t.Fatal("rotate left the old key's policy behind")
	}

	code, out = h.do(http.MethodDelete, "/key-policies/keys/"+string(HashKey("guest-2")), "")
	if code != http.StatusOK || out["warning"] != nil {
		t.Fatalf("delete = %d %v", code, out)
	}
	if !slices.Equal(h.keys.APIKeys(), []string{ownerKey}) {
		t.Fatalf("keys after delete = %v", h.keys.APIKeys())
	}
	if _, ok, _ := h.store.Lookup(HashKey("guest-2")); ok {
		t.Fatal("delete left the policy behind")
	}
	if code, _ := h.do(http.MethodDelete, "/key-policies/keys/"+string(HashKey("guest-2")), ""); code != http.StatusNotFound {
		t.Fatalf("deleting a missing key = %d, want 404", code)
	}
}

func TestManagementRotateKeyWithoutPolicyClearsAnInertEntry(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, ownerKey)
	// An inert entry for the new key's hash, left by an earlier crash.
	if _, err := h.store.Put(PolicyID{Hash: HashKey("new-owner")}, guestPolicy, 0); err != nil {
		t.Fatal(err)
	}
	code, out := h.do(http.MethodPost, "/key-policies/keys/"+string(HashKey(ownerKey))+"/rotate", `{"new_key":"new-owner"}`)
	if code != http.StatusOK || out["entry"] != nil {
		t.Fatalf("rotate = %d %v", code, out)
	}
	if _, ok, _ := h.store.Lookup(HashKey("new-owner")); ok {
		t.Fatal("the rotated key must keep the old key's state: no policy")
	}
}

func TestManagementFailedKeySaveKeepsTheKeyListUnchanged(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, ownerKey)
	h.keys.failSave = true
	if code, _ := h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1","policy":`+guestPolicyJSON+`}`); code != http.StatusInternalServerError {
		t.Fatalf("create with a failing save = %d, want 500", code)
	}
	if !slices.Equal(h.keys.APIKeys(), []string{ownerKey}) {
		t.Fatalf("keys = %v, want unchanged", h.keys.APIKeys())
	}
}

func TestManagementPutAndDeletePolicy(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, ownerKey)
	ownerHash := string(HashKey(ownerKey))
	put := func(id, body string) (int, map[string]any) { return h.do(http.MethodPut, "/key-policies/"+id, body) }

	if code, _ := put(string(HashKey("not-a-key")), `{"expected_revision":0,"policy":`+guestPolicyJSON+`}`); code != http.StatusNotFound {
		t.Fatalf("policy for a hash that is not a key = %d, want 404", code)
	}
	if code, _ := put(ownerHash, `{"expected_revision":0,"policy":{"models":{"mode":"allowlist","allow":["*"]}}}`); code != http.StatusBadRequest {
		t.Fatalf("invalid policy = %d, want 400", code)
	}
	if code, _ := put(ownerHash, `{"expected_revision":0,"policy":`+guestPolicyJSON+`,"extra":1}`); code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d, want 400", code)
	}
	if code, out := put(ownerHash, `{"expected_revision":0,"policy":`+guestPolicyJSON+`}`); code != http.StatusOK || out["revision"] != float64(1) {
		t.Fatalf("create = %d %v", code, out)
	}
	code, out := put(ownerHash, `{"expected_revision":0,"policy":`+guestPolicyJSON+`}`)
	if current, _ := out["current"].(map[string]any); code != http.StatusConflict || current["revision"] != float64(1) {
		t.Fatalf("stale revision = %d %v, want 409 with the current entry", code, out)
	}
	if code, _ := put("default", `{"expected_revision":0,"policy":{"models":{"mode":"all"}}}`); code != http.StatusOK {
		t.Fatalf("default = %d", code)
	}

	code, out = h.do(http.MethodGet, "/key-policies", "")
	keys, _ := out["keys"].(map[string]any)
	entry, _ := keys[ownerHash].(map[string]any)
	if code != http.StatusOK || out["status"] != "ok" || entry["active"] != true || out["default"] == nil {
		t.Fatalf("GET = %d %v", code, out)
	}
	if ids, _ := out["model_ids"].([]any); len(ids) != 1 || ids[0] != "gpt-6-luna" {
		t.Fatalf("model_ids = %v", out["model_ids"])
	}

	// The owner is a client key, so its entry stays (C14); an inert entry goes.
	if code, out := h.do(http.MethodDelete, "/key-policies/"+ownerHash+"?expected_revision=1", ""); code != http.StatusConflict || errorCode(out) != "policy_in_use" {
		t.Fatalf("delete of a client key's policy = %d %v, want 409 policy_in_use", code, out)
	}
	inert := string(HashKey("not-a-key"))
	written, err := h.store.Put(PolicyID{Hash: HashKey("not-a-key")}, guestPolicy, 0)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := h.do(http.MethodDelete, "/key-policies/"+inert+"?expected_revision=0", ""); code != http.StatusConflict || errorCode(out) == "policy_in_use" {
		t.Fatalf("delete with a stale revision = %d %v, want 409 for the revision", code, out)
	}
	if code, _ := h.do(http.MethodDelete, "/key-policies/"+inert+"?expected_revision="+strconv.FormatUint(written.Revision, 10), ""); code != http.StatusOK {
		t.Fatalf("delete = %d", code)
	}
	if code, _ := h.do(http.MethodGet, "/key-policies/"+ownerHash+"/accounts", ""); code != http.StatusOK {
		t.Fatalf("accounts = %d", code)
	}
}

func TestManagementRepairsABrokenStore(t *testing.T) {
	h := newMgmtHarness(t, "", ownerKey)
	code, out := h.do(http.MethodGet, "/key-policies", "")
	if code != http.StatusOK || out["status"] != "broken" || !strings.Contains(out["error"].(string), "key-policies.json") {
		t.Fatalf("GET on a broken store = %d %v", code, out)
	}
	if code, _ := h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("key create on a broken store = %d, want 503", code)
	}
	if code, _ := h.do(http.MethodPut, "/key-policies", `{"schema":1,"keys":{}}`); code != http.StatusOK {
		t.Fatalf("repair = %d", code)
	}
	if code, out := h.do(http.MethodGet, "/key-policies", ""); out["status"] != "ok" {
		t.Fatalf("GET after repair = %d %v", code, out)
	}
	if code, _ := h.do(http.MethodPut, "/key-policies", `{"schema":1,"keys":{}}`); code != http.StatusConflict {
		t.Fatalf("replace while healthy = %d, want 409", code)
	}
}

// trimsTo reports whether some entry of keys authenticates as key: the access
// provider trims entries and drops duplicates before it compares.
func trimsTo(keys []string, key string) bool {
	return slices.ContainsFunc(keys, func(k string) bool { return strings.TrimSpace(k) == key })
}

// TestManagementKeyChangesMatchKeysAsTheyAuthenticate: with "guest-1" listed
// twice, or once with a trailing space, rotate and delete must not leave
// guest-1 able to authenticate without its policy (review r1, F2).
func TestManagementKeyChangesMatchKeysAsTheyAuthenticate(t *testing.T) {
	hash := string(HashKey("guest-1"))
	for _, list := range [][]string{{ownerKey, "guest-1", "guest-1"}, {ownerKey, "guest-1", "guest-1 "}} {
		for _, action := range []string{"rotate", "delete"} {
			t.Run(action+" "+strings.Join(list, "|"), func(t *testing.T) {
				h := newMgmtHarness(t, emptyDocument, list...)
				if code, out := h.do(http.MethodPut, "/key-policies/"+hash, `{"expected_revision":0,"policy":`+guestPolicyJSON+`}`); code != http.StatusOK {
					t.Fatalf("policy for the listed key = %d %v", code, out)
				}
				var code int
				var out map[string]any
				if action == "rotate" {
					code, out = h.do(http.MethodPost, "/key-policies/keys/"+hash+"/rotate", `{"new_key":"guest-2"}`)
				} else {
					code, out = h.do(http.MethodDelete, "/key-policies/keys/"+hash, "")
				}
				keys := h.keys.APIKeys()
				_, hasPolicy, _ := h.store.Lookup(HashKey("guest-1"))
				if trimsTo(keys, "guest-1") && !hasPolicy {
					t.Fatalf("%s -> %d %v keys=%q: guest-1 still authenticates and has no policy", action, code, out, keys)
				}
				if code == http.StatusOK && trimsTo(keys, "guest-1") {
					t.Fatalf("%s answered 200 but guest-1 still authenticates: keys=%q", action, keys)
				}
				if action == "rotate" && code == http.StatusOK {
					if p, ok, _ := h.store.Lookup(HashKey("guest-2")); !ok || p.Models.Mode != ModelsAllowlist {
						t.Fatalf("the new key did not get the policy: %+v %v", p, ok)
					}
				}
			})
		}
	}
	h := newMgmtHarness(t, emptyDocument, ownerKey, " guest-1")
	if code, _ := h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1"}`); code != http.StatusConflict {
		t.Fatalf("creating a key listed as %q = %d, want 409", " guest-1", code)
	}
	if code, _ := h.do(http.MethodPut, "/key-policies/"+hash, `{"expected_revision":0,"policy":`+guestPolicyJSON+`}`); code != http.StatusOK {
		t.Fatalf("policy for a key listed with a space = %d, want 200 (it authenticates)", code)
	}
}

// hookKeys is a KeyList that runs a hook after it releases its lock, as the
// management handler does before it reloads the config.
type hookKeys struct {
	mu          sync.Mutex
	keys        []string
	afterUnlock func()
	afterRead   func()
}

func (f *hookKeys) APIKeys() []string {
	f.mu.Lock()
	keys := slices.Clone(f.keys)
	f.mu.Unlock()
	f.runAfterRead()
	return keys
}

func (f *hookKeys) WithAPIKeys(fn func([]string)) {
	f.mu.Lock()
	fn(slices.Clone(f.keys))
	f.mu.Unlock()
	f.runAfterRead()
}

func (f *hookKeys) runAfterRead() {
	f.mu.Lock()
	hook := f.afterRead
	f.afterRead = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (f *hookKeys) ChangeAPIKeys(_ context.Context, change func([]string) ([]string, error)) ([]string, error) {
	f.mu.Lock()
	next, err := change(slices.Clone(f.keys))
	if err != nil {
		f.mu.Unlock()
		return nil, err
	}
	f.keys = next
	hook := f.afterUnlock
	f.afterUnlock = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return slices.Clone(next), nil
}

func newHookHarness(t *testing.T, keys ...string) (*mgmtHarness, *hookKeys) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	hk := &hookKeys{keys: keys}
	meter, err := keyspend.Open(filepath.Join(t.TempDir(), keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	h := &mgmtHarness{t: t, engine: gin.New(), store: OpenStore(writePolicyFile(t, emptyDocument)), meter: meter}
	api := &ManagementAPI{Store: h.store, Keys: hk, Meter: meter}
	api.RegisterRoutes(h.engine.Group("/v0/management"))
	return h, hk
}

// TestManagementCleanupKeepsTheEntryOfAKeyCreatedMeanwhile: a create of the
// same key that lands between a delete or rotate saving the key list and its
// policy cleanup must keep its policy (review r1, F3).
func TestManagementCleanupKeepsTheEntryOfAKeyCreatedMeanwhile(t *testing.T) {
	for _, action := range []string{"delete", "rotate"} {
		t.Run(action, func(t *testing.T) {
			h, hk := newHookHarness(t, ownerKey)
			if code, out := h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1","policy":`+guestPolicyJSON+`}`); code != http.StatusOK {
				t.Fatalf("create = %d %v", code, out)
			}
			var recreate int
			hk.afterUnlock = func() {
				recreate, _ = h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1","policy":`+guestPolicyJSON+`}`)
			}
			var code int
			if action == "delete" {
				code, _ = h.do(http.MethodDelete, "/key-policies/keys/"+string(HashKey("guest-1")), "")
			} else {
				code, _ = h.do(http.MethodPost, "/key-policies/keys/"+string(HashKey("guest-1"))+"/rotate", `{"new_key":"guest-2"}`)
			}
			keys := hk.APIKeys()
			_, hasPolicy, _ := h.store.Lookup(HashKey("guest-1"))
			if recreate != http.StatusOK || code != http.StatusOK {
				t.Fatalf("%s = %d, re-create = %d; want both 200", action, code, recreate)
			}
			if trimsTo(keys, "guest-1") && !hasPolicy {
				t.Fatalf("keys=%q: the re-created guest-1 is active without its policy", keys)
			}
		})
	}
}

// TestManagementPolicyEditDuringRotationIsNotLost: a PUT that checked the key
// before a rotation copied its policy must not answer 200 for an edit that
// the rotation then drops (review r1, F8).
func TestManagementPolicyEditDuringRotationIsNotLost(t *testing.T) {
	h, hk := newHookHarness(t, ownerKey)
	if code, out := h.do(http.MethodPost, "/key-policies/keys", `{"key":"old-1","policy":{"models":{"mode":"all"}}}`); code != http.StatusOK {
		t.Fatalf("create = %d %v", code, out)
	}
	copied, release, rotated := make(chan struct{}), make(chan struct{}), make(chan int, 1)
	hk.afterRead = func() {
		// The PUT has read the key list: a rotation copies the old policy now.
		hk.afterUnlock = func() {
			close(copied)
			<-release
		}
		go func() {
			code, _ := h.do(http.MethodPost, "/key-policies/keys/"+string(HashKey("old-1"))+"/rotate", `{"new_key":"new-1"}`)
			rotated <- code
		}()
		<-copied
	}
	put, out := h.do(http.MethodPut, "/key-policies/"+string(HashKey("old-1")), `{"expected_revision":1,"policy":{"models":{"mode":"allowlist","allow":["gpt-6-luna"]}}}`)
	close(release)
	if code := <-rotated; code != http.StatusOK {
		t.Fatalf("rotate = %d", code)
	}
	p, ok, _ := h.store.Lookup(HashKey("new-1"))
	if put == http.StatusOK && (!ok || p.Models.Mode != ModelsAllowlist) {
		t.Fatalf("PUT answered 200 %v, but the live key new-1 has %+v (found %v): the edit was lost", out, p.Models, ok)
	}
}

// TestManagementRefusesTrailingContentInBodies (review r1, F14).
func TestManagementRefusesTrailingContentInBodies(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, ownerKey)
	body := `{"expected_revision":0,"policy":` + guestPolicyJSON + `}` + "\ntruncated data"
	if code, _ := h.do(http.MethodPut, "/key-policies/"+string(HashKey(ownerKey)), body); code != http.StatusBadRequest {
		t.Fatalf("PUT with trailing content = %d, want 400", code)
	}
	if _, ok, _ := h.store.Lookup(HashKey(ownerKey)); ok {
		t.Fatal("the policy from a body with trailing content was stored")
	}
}

// TestManagementRecreatedKeyNeverReusesARevision: a key deleted and created
// again, or rotated back onto an earlier hash, gets a revision no earlier
// entry had, so an editor still holding an old revision gets 409 (review r1,
// F7).
func TestManagementRecreatedKeyNeverReusesARevision(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, ownerKey)
	guest := string(HashKey("guest-1"))
	revisionOf := func(out map[string]any) float64 {
		entry, _ := out["entry"].(map[string]any)
		if entry == nil {
			entry = out
		}
		rev, _ := entry["revision"].(float64)
		return rev
	}
	seen := map[float64]bool{}
	record := func(what string, rev float64) {
		t.Helper()
		if rev == 0 || seen[rev] {
			t.Fatalf("%s got revision %v, seen before: %v", what, rev, seen)
		}
		seen[rev] = true
	}

	code, out := h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1","policy":`+guestPolicyJSON+`}`)
	if code != http.StatusOK {
		t.Fatalf("create = %d %v", code, out)
	}
	record("create", revisionOf(out))
	code, out = h.do(http.MethodPut, "/key-policies/"+guest, `{"expected_revision":1,"policy":{"models":{"mode":"all"}}}`)
	if code != http.StatusOK {
		t.Fatalf("edit = %d %v", code, out)
	}
	record("edit", revisionOf(out))
	if code, out := h.do(http.MethodDelete, "/key-policies/keys/"+guest, ""); code != http.StatusOK {
		t.Fatalf("delete key = %d %v", code, out)
	}
	code, out = h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1","policy":`+guestPolicyJSON+`}`)
	if code != http.StatusOK {
		t.Fatalf("re-create = %d %v", code, out)
	}
	record("re-create", revisionOf(out))
	for rev := range seen {
		if rev == revisionOf(out) {
			continue
		}
		body := `{"expected_revision":` + strconv.FormatFloat(rev, 'f', 0, 64) + `,"policy":{"models":{"mode":"all"}}}`
		if code, _ := h.do(http.MethodPut, "/key-policies/"+guest, body); code != http.StatusConflict {
			t.Fatalf("stale save with revision %v after delete and re-create = %d, want 409", rev, code)
		}
	}
	// Rotating away and back lands on the earlier hash with a new revision.
	code, out = h.do(http.MethodPost, "/key-policies/keys/"+guest+"/rotate", `{"new_key":"guest-2"}`)
	if code != http.StatusOK {
		t.Fatalf("rotate = %d %v", code, out)
	}
	record("rotate", revisionOf(out))
	code, out = h.do(http.MethodPost, "/key-policies/keys/"+string(HashKey("guest-2"))+"/rotate", `{"new_key":"guest-1"}`)
	if code != http.StatusOK {
		t.Fatalf("rotate back = %d %v", code, out)
	}
	record("rotate back", revisionOf(out))
}

// errorCode returns the code of a management error body, {"error":"<code>","message":"..."}.
func errorCode(out map[string]any) string {
	code, _ := out["error"].(string)
	return code
}

// TestManagementRefusesToDeleteThePolicyOfAClientKey: DELETE
// /key-policies/{hash} keeps the entry of a hash that is a client key, listed
// as it authenticates (trimmed), and answers 409 policy_in_use. The default
// and the entries of hashes that are not keys still go (C14).
func TestManagementRefusesToDeleteThePolicyOfAClientKey(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, ownerKey, " guest-1")
	guest := HashKey("guest-1")
	entry, err := h.store.Put(PolicyID{Hash: guest}, guestPolicy, 0)
	if err != nil {
		t.Fatal(err)
	}
	code, out := h.do(http.MethodDelete, "/key-policies/"+string(guest)+"?expected_revision="+strconv.FormatUint(entry.Revision, 10), "")
	if code != http.StatusConflict || errorCode(out) != "policy_in_use" {
		t.Fatalf("delete of guest-1's policy = %d %v, want 409 policy_in_use", code, out)
	}
	if _, ok, _ := h.store.Lookup(guest); !ok {
		t.Fatal("guest-1 lost its policy")
	}
	def, err := h.store.Put(PolicyID{IsDefault: true}, guestPolicy, 0)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := h.do(http.MethodDelete, "/key-policies/default?expected_revision="+strconv.FormatUint(def.Revision, 10), ""); code != http.StatusOK {
		t.Fatalf("delete of the default = %d %v, want 200", code, out)
	}
	// Removing the key with its policy stays the job of the key route.
	if code, out := h.do(http.MethodDelete, "/key-policies/keys/"+string(guest), ""); code != http.StatusOK || out["warning"] != nil {
		t.Fatalf("delete key = %d %v", code, out)
	}
	if _, ok, _ := h.store.Lookup(guest); ok {
		t.Fatal("deleting the key left its policy")
	}
}

// TestManagementPolicyDeleteChecksTheKeyUnderTheKeyListLock: a key added
// after the policy delete read the key list but before it deleted the entry
// would be left without it; the check and the delete share the key-list lock
// (C14).
func TestManagementPolicyDeleteChecksTheKeyUnderTheKeyListLock(t *testing.T) {
	h, hk := newHookHarness(t, ownerKey)
	guest := HashKey("guest-1")
	entry, err := h.store.Put(PolicyID{Hash: guest}, guestPolicy, 0)
	if err != nil {
		t.Fatal(err)
	}
	var addedWithEntry bool
	hk.afterRead = func() {
		// The key comes back through a route that doesn't touch policies.
		if _, errAdd := hk.ChangeAPIKeys(context.Background(), func(keys []string) ([]string, error) { return append(keys, "guest-1"), nil }); errAdd != nil {
			t.Error(errAdd)
		}
		_, addedWithEntry, _ = h.store.Lookup(guest)
	}
	code, out := h.do(http.MethodDelete, "/key-policies/"+string(guest)+"?expected_revision="+strconv.FormatUint(entry.Revision, 10), "")
	if hk.afterRead != nil {
		t.Fatal("the policy delete never read the key list")
	}
	if _, ok, _ := h.store.Lookup(guest); addedWithEntry && !ok {
		t.Fatalf("delete = %d %v: guest-1 became a key while its entry existed, then lost it", code, out)
	}
}

// TestManagementCreateKeyWithoutPolicyClearsAnInertEntry: a key created
// without a policy follows the default, even when an inert entry was left
// under its hash; a create with a policy writes it over that entry (C15).
func TestManagementCreateKeyWithoutPolicyClearsAnInertEntry(t *testing.T) {
	h := newMgmtHarness(t, emptyDocument, ownerKey)
	for _, key := range []string{"guest-1", "guest-2"} {
		if _, err := h.store.Put(PolicyID{Hash: HashKey(key)}, guestPolicy, 0); err != nil {
			t.Fatal(err)
		}
	}
	code, out := h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-1"}`)
	if code != http.StatusOK || out["entry"] != nil {
		t.Fatalf("create without a policy = %d %v, want 200 with a null entry", code, out)
	}
	if p, ok, _ := h.store.Lookup(HashKey("guest-1")); ok {
		t.Fatalf("guest-1 got the inert entry's policy %+v; it must follow the default (none here)", p)
	}
	code, out = h.do(http.MethodPost, "/key-policies/keys", `{"key":"guest-2","policy":{"models":{"mode":"all"}}}`)
	if code != http.StatusOK || out["entry"] == nil {
		t.Fatalf("create with a policy = %d %v", code, out)
	}
	if p, ok, _ := h.store.Lookup(HashKey("guest-2")); !ok || p.Models.Mode != ModelsAll || len(p.Reserves) != 0 {
		t.Fatalf("guest-2 = %+v %v, want the policy sent with the create", p, ok)
	}
}
