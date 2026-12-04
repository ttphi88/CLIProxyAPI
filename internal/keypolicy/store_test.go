package keypolicy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
)

const emptyDocument = `{"schema":1,"keys":{}}`

func writePolicyFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key-policies.json")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

var guestPolicy = Policy{
	Note:     "guest",
	Models:   ModelRule{Mode: ModelsAllowlist, Allow: []string{"gpt-6-luna"}},
	Reserves: []Reserve{{Window: WindowWeekly, MinLeftPercent: 20}},
}

func TestStoreBrokenFailsClosed(t *testing.T) {
	for name, content := range map[string]string{
		"missing file":   "",
		"corrupt json":   `{"schema":1,"keys":`,
		"newer schema":   `{"schema":2,"keys":{}}`,
		"unknown field":  `{"schema":1,"keys":{},"extra":true}`,
		"invalid policy": `{"schema":1,"keys":{"` + string(HashKey("k")) + `":{"models":{"mode":"allowlist"},"revision":1,"updated_at":"2026-12-03T10:00:00Z"}}}`,
		"bad hash":       `{"schema":1,"keys":{"ABC":{"models":{"mode":"all"},"revision":1,"updated_at":"2026-12-03T10:00:00Z"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			store := OpenStore(writePolicyFile(t, content))
			if _, _, err := store.Lookup(HashKey("anyone")); !errors.Is(err, ErrStoreBroken) {
				t.Fatalf("Lookup on a broken store = %v, want ErrStoreBroken", err)
			}
			if _, err := store.Put(PolicyID{IsDefault: true}, guestPolicy, 0); !errors.Is(err, ErrStoreBroken) {
				t.Fatalf("Put on a broken store = %v, want ErrStoreBroken", err)
			}
		})
	}
}

func TestStoreLookupFallsBackToDefault(t *testing.T) {
	store := OpenStore(writePolicyFile(t, emptyDocument))
	own, other := HashKey("own"), HashKey("other")
	if _, ok, err := store.Lookup(own); ok || err != nil {
		t.Fatalf("empty store Lookup = ok %v, err %v; want no policy", ok, err)
	}
	if _, err := store.Put(PolicyID{Hash: own}, guestPolicy, 0); err != nil {
		t.Fatal(err)
	}
	def := Policy{Models: ModelRule{Mode: ModelsAllowlist, Allow: []string{"cheap"}}}
	if _, err := store.Put(PolicyID{IsDefault: true}, def, 0); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := store.Lookup(own); !ok || got.Note != "guest" {
		t.Fatalf("own key got %+v, want its own entry", got)
	}
	if got, ok, _ := store.Lookup(other); !ok || got.Models.Allow[0] != "cheap" {
		t.Fatalf("other key got %+v, want the default", got)
	}
}

func TestStoreRevisionsAndPersistence(t *testing.T) {
	path := writePolicyFile(t, emptyDocument)
	store := OpenStore(path)
	id := PolicyID{Hash: HashKey("k")}

	first, err := store.Put(id, guestPolicy, 0)
	if err != nil || first.Revision != 1 {
		t.Fatalf("create = %+v, %v; want revision 1", first, err)
	}
	if _, err := store.Put(id, guestPolicy, 0); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("second create with expected 0 = %v, want ErrRevisionMismatch", err)
	}
	changed := guestPolicy
	changed.Note = "changed"
	second, err := store.Put(id, changed, 1)
	if err != nil || second.Revision != 2 {
		t.Fatalf("update = %+v, %v; want revision 2", second, err)
	}
	prev, err := os.ReadFile(path + ".prev")
	if err != nil || !strings.Contains(string(prev), `"guest"`) || strings.Contains(string(prev), `"changed"`) {
		t.Fatalf(".prev = %q, %v; want the bytes before the last save", prev, err)
	}

	reopened := OpenStore(path)
	if got, ok, err := reopened.Lookup(id.Hash); err != nil || !ok || got.Note != "changed" {
		t.Fatalf("after reopen Lookup = %+v %v %v, want the saved entry", got, ok, err)
	}
	if err := reopened.Delete(id, 1); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("delete with a stale revision = %v, want ErrRevisionMismatch", err)
	}
	if err := reopened.Delete(id, 2); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Delete(id, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
	if _, ok, _ := OpenStore(path).Lookup(id.Hash); ok {
		t.Fatal("deleted entry came back after reopen")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 2 {
		t.Fatalf("folder holds %d files, want the policy file and .prev only (no temp files left)", len(entries))
	}
}

func TestStoreReplaceOnlyWhileBroken(t *testing.T) {
	path := writePolicyFile(t, "")
	store := OpenStore(path)
	doc, err := DecodeDocument([]byte(`{"schema":1,"keys":{"` + string(HashKey("k")) + `":{"models":{"mode":"all"},"revision":3,"updated_at":"2026-12-03T10:00:00Z"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Replace(doc); err != nil {
		t.Fatalf("Replace while broken = %v", err)
	}
	if _, ok, err := store.Lookup(HashKey("k")); !ok || err != nil {
		t.Fatalf("after repair Lookup = %v %v, want the entry", ok, err)
	}
	if err := store.Replace(doc); !errors.Is(err, ErrStoreNotBroken) {
		t.Fatalf("Replace while healthy = %v, want ErrStoreNotBroken", err)
	}
	if _, ok, _ := OpenStore(path).Lookup(HashKey("k")); !ok {
		t.Fatal("repaired document was not saved")
	}
}

func TestStorePutRefusesInvalidPolicy(t *testing.T) {
	store := OpenStore(writePolicyFile(t, emptyDocument))
	if _, err := store.Put(PolicyID{IsDefault: true}, Policy{Models: ModelRule{Mode: ModelsAllowlist, Allow: []string{"*"}}}, 0); err == nil {
		t.Fatal("Put accepted a lone * allowlist")
	}
}

// TestDecodeDocumentRefusesTrailingContent: a concatenated or partly
// overwritten file must not load as its first document (review r1, F14).
func TestDecodeDocumentRefusesTrailingContent(t *testing.T) {
	for _, tail := range []string{"\ntruncated data", emptyDocument, "}", `"x"`} {
		if _, err := DecodeDocument([]byte(emptyDocument + tail)); err == nil {
			t.Errorf("document followed by %q decoded without error", tail)
		}
		if _, err := OpenStore(writePolicyFile(t, emptyDocument+tail)).Document(); !errors.Is(err, ErrStoreBroken) {
			t.Errorf("file with %q after the document: store not broken (%v)", tail, err)
		}
	}
	if _, err := DecodeDocument([]byte(emptyDocument + "\n\t \n")); err != nil {
		t.Fatalf("trailing whitespace refused: %v", err)
	}
}

// TestRevisionsNeverRepeatAfterDeleteAndRecreate: every revision the store
// hands out, for any entry including the default, comes from one counter, so
// a deleted and recreated entry never gets a revision an editor may still
// hold (review r1, F7).
func TestRevisionsNeverRepeatAfterDeleteAndRecreate(t *testing.T) {
	path := writePolicyFile(t, emptyDocument)
	store := OpenStore(path)
	id := PolicyID{Hash: HashKey("guest-1")}
	mustPut := func(store *Store, id PolicyID, expected, want uint64) Entry {
		t.Helper()
		entry, err := store.Put(id, guestPolicy, expected)
		if err != nil || entry.Revision != want {
			t.Fatalf("Put(%s, expected %d) = revision %d, %v; want revision %d", id, expected, entry.Revision, err, want)
		}
		return entry
	}
	mustPut(store, id, 0, 1)
	mustPut(store, id, 1, 2)
	if err := store.Delete(id, 2); err != nil {
		t.Fatal(err)
	}
	mustPut(store, id, 0, 3)
	for _, stale := range []uint64{1, 2} {
		if _, err := store.Put(id, guestPolicy, stale); !errors.Is(err, ErrRevisionMismatch) {
			t.Fatalf("stale save with revision %d after delete and recreate: err=%v, want ErrRevisionMismatch", stale, err)
		}
	}
	// The default shares the counter.
	mustPut(store, PolicyID{IsDefault: true}, 0, 4)
	if err := store.Delete(PolicyID{IsDefault: true}, 4); err != nil {
		t.Fatal(err)
	}
	mustPut(store, PolicyID{IsDefault: true}, 0, 5)
	// The counter survives a restart.
	reopened := OpenStore(path)
	if err := reopened.Delete(id, 3); err != nil {
		t.Fatal(err)
	}
	mustPut(reopened, id, 0, 6)
}

// TestLegacyFileStartsTheCounterAtItsHighestRevision: a schema-1 file written
// before the counter existed loads with the counter at its highest revision.
func TestLegacyFileStartsTheCounterAtItsHighestRevision(t *testing.T) {
	legacy := `{"schema":1,"default":{"models":{"mode":"all"},"revision":7,"updated_at":"2026-12-03T10:00:00Z"},"keys":{"` +
		string(HashKey("guest-1")) + `":{"models":{"mode":"all"},"revision":5,"updated_at":"2026-12-03T10:00:00Z"}}}`
	store := OpenStore(writePolicyFile(t, legacy))
	if entry, err := store.Put(PolicyID{Hash: HashKey("guest-2")}, guestPolicy, 0); err != nil || entry.Revision != 8 {
		t.Fatalf("first Put on a legacy file = revision %d, %v; want 8, above the file's highest revision 7", entry.Revision, err)
	}
	if err := store.Delete(PolicyID{Hash: HashKey("guest-1")}, 5); err != nil {
		t.Fatal(err)
	}
	if entry, err := store.Put(PolicyID{Hash: HashKey("guest-1")}, guestPolicy, 0); err != nil || entry.Revision != 9 {
		t.Fatalf("recreate = revision %d, %v; want 9", entry.Revision, err)
	}
}

// TestReplaceNeverMovesTheCounterBack: the repair route keeps the counter at
// or above every revision it knows of: the new document's counter and
// entries, and the counter and entries of the broken file it replaces and of
// its .prev copy, as far as they can be read.
func TestReplaceNeverMovesTheCounterBack(t *testing.T) {
	entryAt := func(rev string) string {
		return `{"models":{"mode":"all"},"revision":` + rev + `,"updated_at":"2026-12-03T10:00:00Z"}`
	}
	cases := []struct {
		name, file, prev, doc string
		want                  uint64
	}{
		{"counter below an entry of the new document", "", "",
			`{"schema":1,"last_revision":2,"keys":{"` + string(HashKey("a")) + `":` + entryAt("4") + `}}`, 5},
		{"counter of the broken file", `{"schema":2,"last_revision":9,"keys":{}}`, "",
			`{"schema":1,"keys":{"` + string(HashKey("a")) + `":` + entryAt("1") + `}}`, 10},
		{"entry of the broken file", `{"schema":2,"keys":{"` + string(HashKey("b")) + `":` + entryAt("11") + `}}`, "",
			`{"schema":1,"keys":{}}`, 12},
		{"counter of the .prev copy", "", `{"schema":1,"last_revision":13,"keys":{}}`,
			`{"schema":1,"keys":{}}`, 14},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writePolicyFile(t, tc.file)
			if tc.prev != "" {
				if err := os.WriteFile(path+".prev", []byte(tc.prev), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			store := OpenStore(path)
			var doc Document
			if err := json.Unmarshal([]byte(tc.doc), &doc); err != nil {
				t.Fatal(err)
			}
			if err := store.Replace(doc); err != nil {
				t.Fatalf("Replace = %v", err)
			}
			if entry, err := store.Put(PolicyID{Hash: HashKey("new")}, guestPolicy, 0); err != nil || entry.Revision != tc.want {
				t.Fatalf("first Put after repair = revision %d, %v; want %d", entry.Revision, err, tc.want)
			}
		})
	}
}
