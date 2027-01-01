package keystore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/routing"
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

func TestPolicyInstallAndIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	raw := []byte(`{"version":3,"budgets":[{"id":"main","name":"Work","monthly_usd":100}],"routing_rules":"prior policy"}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("overwrote unrecognized policy")
	}
	prev, names, err := RoutingSource(path)
	if err != nil || prev != "prior policy" || len(names) != 1 || names[0].Name != "Work" || names[0].ID != "main" {
		t.Fatal(prev, err)
	}
	if InstallPolicy(path, "stale", routing.Default) == nil || InstallPolicy(path, prev, "invalid") == nil {
		t.Fatal("saved invalid policy")
	}
	if b, _ := os.ReadFile(path); string(b) != string(raw) {
		t.Fatal("modified after failed apply")
	}
	if err := InstallPolicy(path, prev, routing.Default); err != nil {
		t.Fatal(err)
	}
	ks, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a := ks.Data()
	*a.Budgets[0].MonthlyUSD = 0
	b := ks.Data()
	if a.Policy != b.Policy || *b.Budgets[0].MonthlyUSD != 100 || b.Budgets[0].Name != "Work" {
		t.Fatal("invalid snapshot")
	}
}

func TestBudgetNameReferenceProtectsPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	previous, names, err := RoutingSource(path)
	if err != nil || previous != routing.Default || len(names) != 1 {
		t.Fatal(err, names)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("reading the starter policy wrote a config")
	}
	const prefix = "SHARED = budget_id(\"Main\")\n"
	if err := InstallPolicy(path, previous, prefix+previous); err != nil {
		t.Fatal(err)
	}
	ks, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ks.Update(func(d *Data) error { d.Budgets[0].Name = "Renamed"; return nil }); err == nil || !strings.Contains(err.Error(), "unknown budget name") {
		t.Fatal(err)
	}
	if err := ks.Update(func(d *Data) error { d.Budgets = append(d.Budgets, Budget{ID: "second", Name: "MAIN"}); return nil }); err == nil || !strings.Contains(err.Error(), "ambiguous budget name") {
		t.Fatal(err)
	}
	active, names, err := RoutingSource(path)
	if err != nil || active != prefix+previous || len(names) != 1 || names[0].Name != "Main" {
		t.Fatal(err, names)
	}
}
