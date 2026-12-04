package keypolicy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
