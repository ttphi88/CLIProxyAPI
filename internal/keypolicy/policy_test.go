package keypolicy

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestHashKeyIsHexSHA256(t *testing.T) {
	// FIPS 180-2 test vector for "abc".
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := HashKey("abc"); string(got) != want {
		t.Fatalf("HashKey(abc) = %s, want %s", got, want)
	}
}

func TestParsePolicyID(t *testing.T) {
	hash := string(HashKey("k"))
	for _, tc := range []struct {
		raw     string
		want    PolicyID
		wantErr bool
	}{
		{raw: "default", want: PolicyID{IsDefault: true}},
		{raw: hash, want: PolicyID{Hash: KeyHash(hash)}},
		{raw: strings.ToUpper(hash), wantErr: true},
		{raw: hash[:63], wantErr: true},
		{raw: "Default", wantErr: true},
		{raw: "", wantErr: true},
	} {
		got, err := ParsePolicyID(tc.raw)
		if (err != nil) != tc.wantErr || (err == nil && got != tc.want) {
			t.Errorf("ParsePolicyID(%q) = %+v, %v; want %+v, error %v", tc.raw, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestPolicyValidate(t *testing.T) {
	allow := func(models ...string) ModelRule { return ModelRule{Mode: ModelsAllowlist, Allow: models} }
	for _, tc := range []struct {
		name   string
		policy Policy
		ok     bool
	}{
		{"all", Policy{Models: ModelRule{Mode: ModelsAll}}, true},
		{"allowlist with pattern", Policy{Models: allow("claude-sonnet-*", "gpt-6-luna")}, true},
		{"reserves on both windows", Policy{Models: allow("m"), Reserves: []Reserve{{WindowWeekly, 20}, {WindowFiveHour, 10}}, UnknownQuota: UnknownDeny}, true},
		{"missing mode", Policy{}, false},
		{"all with a list", Policy{Models: ModelRule{Mode: ModelsAll, Allow: []string{"m"}}}, false},
		{"empty allowlist", Policy{Models: allow()}, false},
		{"lone star", Policy{Models: allow("*")}, false},
		{"auto", Policy{Models: allow("auto")}, false},
		{"bad pattern", Policy{Models: allow("gpt-[")}, false},
		{"padded name", Policy{Models: allow(" m")}, false},
		{"unknown window", Policy{Models: allow("m"), Reserves: []Reserve{{"daily", 20}}}, false},
		{"duplicate window", Policy{Models: allow("m"), Reserves: []Reserve{{WindowWeekly, 20}, {WindowWeekly, 30}}}, false},
		{"reserve 0", Policy{Models: allow("m"), Reserves: []Reserve{{WindowWeekly, 0}}}, false},
		{"reserve 100", Policy{Models: allow("m"), Reserves: []Reserve{{WindowWeekly, 100}}}, false},
		{"unknown quota value", Policy{Models: allow("m"), UnknownQuota: "maybe"}, false},
		{"long note", Policy{Models: allow("m"), Note: strings.Repeat("x", 501)}, false},
	} {
		if err := tc.policy.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func TestPolicyAllowsModel(t *testing.T) {
	p := Policy{Models: ModelRule{Mode: ModelsAllowlist, Allow: []string{"claude-sonnet-*", "gpt-6-luna", "session-phi/claude-opus-5-5"}}}
	for model, want := range map[string]bool{
		"gpt-6-luna":                    true,
		"gpt-6-luna(high)":              true, // thinking suffix ignored
		"claude-sonnet-5-5":             true,
		"claude-opus-5-5":               false,
		"session-phi/claude-sonnet-5-5": false, // "*" never crosses "/"
		"session-phi/claude-opus-5-5":   true,  // a prefixed route listed itself
		"gpt-6-luna-mini":               false,
		"":                              false,
		"auto":                          false,
	} {
		if got := p.AllowsModel(model); got != want {
			t.Errorf("AllowsModel(%q) = %v, want %v", model, got, want)
		}
	}
	if !(Policy{Models: ModelRule{Mode: ModelsAll}}).AllowsModel("anything/at-all") {
		t.Error(`mode "all" must allow every model`)
	}
	if (Policy{}).AllowsModel("m") {
		t.Error("a policy without a mode must allow nothing")
	}
}

// TestSchemaFieldsPinned fails when a stored field is added, removed or
// renamed without bumping SchemaVersion, because an older CPA or CPAMP would
// refuse or misread the file. Document's last_revision joined schema 1
// without a bump because no policy file existed before it (review r1, F7).
func TestSchemaFieldsPinned(t *testing.T) {
	if SchemaVersion != 2 {
		t.Fatalf("SchemaVersion changed to %d: update the pinned field lists below for the new schema", SchemaVersion)
	}
	for typ, want := range map[reflect.Type][]string{
		reflect.TypeOf(Document{}):    {"default", "keys", "last_revision", "schema"},
		reflect.TypeOf(Entry{}):       {"Policy", "revision", "updated_at"},
		reflect.TypeOf(Policy{}):      {"models", "note", "reserves", "unknown_quota", "weekly_limit"},
		reflect.TypeOf(WeeklyLimit{}): {"usd"},
		reflect.TypeOf(ModelRule{}):   {"allow", "mode"},
		reflect.TypeOf(Reserve{}):     {"min_left_percent", "window"},
	} {
		var got []string
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" {
				name = field.Name
			}
			got = append(got, name)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s fields = %v, want %v: bump SchemaVersion when the stored shape changes", typ.Name(), got, want)
		}
	}
}

// TestAllowlistNeverMatchesAutoOrEveryModel: "auto" resolves to the registry's
// first model only after the model check, and a pattern that matches any name
// is the refused lone "*" in disguise (review r1, F5).
func TestAllowlistNeverMatchesAutoOrEveryModel(t *testing.T) {
	for _, pattern := range []string{"a*", "**", "?uto", "[a-z]*"} {
		p := Policy{Models: ModelRule{Mode: ModelsAllowlist, Allow: []string{pattern}}}
		if err := p.Validate(); err == nil {
			t.Errorf("pattern %q passed validation, though it matches auto or every model", pattern)
		}
		for _, model := range []string{"auto", "auto(high)"} {
			if p.AllowsModel(model) {
				t.Errorf("pattern %q allows %q", pattern, model)
			}
		}
	}
	narrow := Policy{Models: ModelRule{Mode: ModelsAllowlist, Allow: []string{"claude-sonnet-*", "gpt-6.2-sol"}}}
	if err := narrow.Validate(); err != nil {
		t.Fatalf("narrow patterns refused: %v", err)
	}
	if !narrow.AllowsModel("claude-sonnet-5") || !narrow.AllowsModel("gpt-6.2-sol(high)") || narrow.AllowsModel("auto") {
		t.Fatal("narrow patterns do not match as listed")
	}
}
