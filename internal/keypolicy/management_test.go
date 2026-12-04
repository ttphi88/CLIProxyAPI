package keypolicy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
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

type mgmtHarness struct {
	t      *testing.T
	engine *gin.Engine
	store  *Store
	keys   *fakeKeys
}

func newMgmtHarness(t *testing.T, content string, keys ...string) *mgmtHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &mgmtHarness{t: t, engine: gin.New(), store: OpenStore(writePolicyFile(t, content)), keys: &fakeKeys{keys: keys}}
	api := &ManagementAPI{Store: h.store, Keys: h.keys, ModelIDs: func() []string { return []string{"gpt-6-luna"} }}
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

	if code, _ := h.do(http.MethodDelete, "/key-policies/"+ownerHash+"?expected_revision=0", ""); code != http.StatusConflict {
		t.Fatalf("delete with a stale revision = %d, want 409", code)
	}
	if code, _ := h.do(http.MethodDelete, "/key-policies/"+ownerHash+"?expected_revision=1", ""); code != http.StatusOK {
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
