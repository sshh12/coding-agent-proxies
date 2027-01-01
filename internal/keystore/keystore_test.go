package keystore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCreateImportResolve(t *testing.T) {
	dir := t.TempDir()
	ks, err := Open(filepath.Join(dir, "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	d := ks.Data()
	if len(d.Clients) != 1 || !strings.HasPrefix(d.Clients[0].Token, "cap_") || d.AdminToken == "" {
		t.Fatalf("fresh store missing tokens: %+v", d)
	}
	env := filepath.Join(dir, "k.env")
	os.WriteFile(env, []byte("# c\nOPENAI_API_KEY=\"sk-proj-aaaaaaaaaaaaaaaaaaaa\"\nexport ANTHROPIC_API_KEY=sk-ant-bbbbbbbbbbbbbbbbbbbbbb\nOTHER=1\n"), 0o600)
	added, err := ks.ImportEnv(env)
	if err != nil || len(added) != 2 {
		t.Fatalf("import: %v %v", added, err)
	}
	if again, _ := ks.ImportEnv(env); len(again) != 0 {
		t.Fatalf("re-import should dedupe, got %v", again)
	}
	d = ks.Data()
	if ks := d.KeysFor(Anthropic); len(ks) != 1 || ks[0].Secret != "sk-ant-bbbbbbbbbbbbbbbbbbbbbb" || ks[0].Budget != "main" {
		t.Fatalf("imported key: %+v", ks)
	}

	if c := d.ClientByToken(d.Clients[0].Token); c == nil || d.ClientByToken("cap_wrong") != nil {
		t.Error("client token match")
	}
}

func TestValidationRejectsBadEdits(t *testing.T) {
	ks, _ := Open(filepath.Join(t.TempDir(), "keys.json"))
	err := ks.Update(func(d *Data) error {
		d.Keys = append(d.Keys, Key{ID: "x", Provider: Anthropic, Secret: "sk-ant-x", Budget: "nope"})
		return nil
	})
	if err == nil {
		t.Fatal("unknown budget accepted")
	}
	err = ks.Update(func(d *Data) error {
		d.Keys = append(d.Keys, Key{ID: "x", Provider: Anthropic, Secret: "has space"})
		return nil
	})
	if err == nil {
		t.Fatal("bad secret accepted")
	}
}

func TestMigrateAccountAliases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	const old = `{"version":2,"budgets":[{"id":"main","name":"Main"}],"current":{"claude":"work"},
		"subscriptions":[
			{"id":"work","tool":"claude","name":"Office","short":"Lab","dir":"a","aliases":["lab"]},
			{"id":"codex","tool":"codex","name":"Personal","short":"Codex","dir":"b"},
			{"id":"side","tool":"claude","name":"Side account","short":"Spare","dir":"c"}
		]}`
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ks, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		d := ks.Data()
		for id, want := range map[string]string{"work": "lab,work", "codex": "codex", "side": "Spare,side"} {
			if sub := d.Sub(id); sub == nil || strings.Join(sub.Aliases, ",") != want {
				t.Fatalf("migrated %s: %+v", id, sub)
			}
		}
		if b, err := os.ReadFile(path); err != nil || strings.Contains(string(b), `"short"`) || strings.Contains(string(b), `"current"`) {
			t.Fatal("old field left on disk")
		}
	}
}

func TestHandEditReloadAndBrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	ks, _ := Open(path)
	good := ks.Data()
	time.Sleep(1100 * time.Millisecond)
	os.WriteFile(path, []byte("{not json"), 0o600)
	time.Sleep(1100 * time.Millisecond)
	if d := ks.Data(); d.AdminToken != good.AdminToken || ks.LoadError() == nil {
		t.Fatal("broken edit should keep last good config and report an error")
	}
}

func TestMaskAndFingerprint(t *testing.T) {
	if m := Mask("sk-ant-api03-abcdefghijklmnopqrstuvwxyz0QAA"); m != "sk-ant-…0QAA" {
		t.Fatal(m)
	}
	if Fingerprint("a") == Fingerprint("b") || len(Fingerprint("a")) != 8 {
		t.Fatal("fingerprint")
	}
}

// A version 1 file: the default profile's keys stay in use, on one budget with the old
// limit. Everything else is kept, but can't start billing by itself.
func TestUpgradeFromProfiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	old := `{"version": 1, "default_profile": "default", "admin_token": "capadm_0123456789abcdef",
		"keys": [
			{"id": "ant-old", "provider": "anthropic", "secret": "sk-ant-old"},
			{"id": "ant-now", "provider": "anthropic", "secret": "sk-ant-now"},
			{"id": "oai-now", "provider": "openai", "secret": "sk-proj-now"}],
		"profiles": {"default": {"anthropic": "ant-now", "openai": "oai-now"}, "work": {"anthropic": "ant-old"}},
		"projects": [{"path": "C:/x", "profile": "work"}],
		"clients": [{"name": "local", "token": "cap_0123456789abcdef"}],
		"limits": {"monthly_usd": 500}}`
	os.WriteFile(path, []byte(old), 0o600)
	for range 2 { // the second time it is already upgraded
		ks, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		d := ks.Data()
		if len(d.Budgets) != 1 || *d.Budgets[0].MonthlyUSD != 500 || len(d.Keys) != 3 || d.AdminToken != "capadm_0123456789abcdef" {
			t.Fatalf("upgraded: %+v", d)
		}
		if a, o := d.KeysFor(Anthropic), d.KeysFor(OpenAI); len(a) != 1 || a[0].ID != "ant-now" || len(o) != 1 || o[0].ID != "oai-now" {
			t.Fatalf("keys in use: %+v %+v", a, o)
		}
		if k := d.Key("ant-old"); !k.Off || k.Secret != "sk-ant-old" || k.Budget != "main" {
			t.Fatalf("unused key: %+v", k)
		}
	}
	if b, _ := os.ReadFile(path + ".v1"); string(b) != old {
		t.Fatal("the old file wasn't kept")
	}
}

// What a key spent stays in its budget when the key is replaced or deleted, and a new key
// can't be mistaken for a deleted one.
func TestBudgetOf(t *testing.T) {
	ks, _ := Open(filepath.Join(t.TempDir(), "keys.json"))
	two := 200.0
	err := ks.Update(func(d *Data) error {
		id, err := d.AddBudget("Side project", &two)
		d.Keys = []Key{{ID: "a", Provider: OpenAI, Secret: "sk-1"}, {ID: "b", Provider: OpenAI, Secret: "sk-2", Budget: id}}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ks.Update(func(d *Data) error { d.Keys = d.Keys[:1]; return nil }); err != nil {
		t.Fatal(err)
	}
	d := ks.Data()
	check := func(want map[string]string) {
		t.Helper()
		for secret, want := range want {
			if got := d.BudgetOf(Fingerprint(secret)); got != want {
				t.Errorf("BudgetOf(%s) = %s, want %s", secret, got, want)
			}
		}
	}
	check(map[string]string{"sk-1": "main", "sk-2": "side-project", "never-seen": "main"})
	if id := d.UniqueKeyID("b"); id == "b" {
		t.Error("the id of a deleted key was given out again")
	}
	if _, err := d.AddBudget("side PROJECT", nil); err == nil {
		t.Error("two budgets with one name")
	}
}

func TestMigrateRouting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	original := `{"version":2,"budgets":[{"id":"main","name":"Main"}],"routing":{"no_api_credits":true,"no_usage_credits":true},"current":{"claude":"work"}}`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ks, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		d := ks.Data()
		if d.Policy == nil || d.Version != 3 || strings.Contains(d.Rules, "  api_") || strings.Contains(d.Rules, "  usage_credits") {
			t.Fatal("spending opt-out lost", d.Rules)
		}
		b, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(b), `"current"`) || strings.Contains(string(b), `"routing"`) {
			t.Fatal("obsolete fields persisted")
		}
	}
	if err := os.WriteFile(path, []byte(`{"version":3,"budgets":[{"id":"main"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("missing routing rules must not silently enable spending")
	}
}
