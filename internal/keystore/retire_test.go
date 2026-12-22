package keystore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReplacingOrDeletingASecretRetiresIt(t *testing.T) {
	ks, _ := Open(filepath.Join(t.TempDir(), "keys.json"))
	old, repl := "sk-ant-api03-old-aaaaaaaaaaaaaaaaaaaaAAAA", "sk-ant-api03-new-bbbbbbbbbbbbbbbbbbbbBBBB"
	_ = ks.Update(func(d *Data) error {
		d.Keys = append(d.Keys, Key{ID: "main", Provider: Anthropic, Label: "main", Secret: old, CreatedAt: time.Now()})
		return nil
	})
	// replace the secret under the same id
	if err := ks.Update(func(d *Data) error { d.Key("main").Secret = repl; return nil }); err != nil {
		t.Fatal(err)
	}
	d := ks.Data()
	if len(d.Retired) != 1 || d.Retired[0].FP != Fingerprint(old) || d.Retired[0].Label != "main" || !strings.HasSuffix(d.Retired[0].Hint, "AAAA") {
		t.Fatalf("retired: %+v", d.Retired)
	}
	if strings.Contains(mustRead(t, ks.Path()), "old-aaaa") {
		t.Fatal("retired secret must not be stored")
	}
	if info, ok := d.Lookup(Fingerprint(old)); !ok || info.Active || info.Label != "main" {
		t.Fatalf("lookup old: %+v %v", info, ok)
	}
	if info, ok := d.Lookup(Fingerprint(repl)); !ok || !info.Active {
		t.Fatalf("lookup new: %+v %v", info, ok)
	}
	// delete the key: the replacement is retired too
	_ = ks.Update(func(d *Data) error { d.Keys = nil; return nil })
	if d = ks.Data(); len(d.Retired) != 2 {
		t.Fatalf("delete should retire: %+v", d.Retired)
	}
	// re-adding a retired secret makes it active again
	_ = ks.Update(func(d *Data) error {
		d.Keys = []Key{{ID: "back", Provider: Anthropic, Secret: old}}
		return nil
	})
	if d = ks.Data(); len(d.Retired) != 1 || d.Retired[0].FP != Fingerprint(repl) {
		t.Fatalf("re-added secret still retired: %+v", d.Retired)
	}
}

func TestHandEditedSecretIsRetired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	ks, _ := Open(path)
	_ = ks.Update(func(d *Data) error {
		d.Keys = []Key{{ID: "k", Provider: OpenAI, Label: "proj", Secret: "sk-proj-first-cccccccccccccccc1111"}}
		return nil
	})
	time.Sleep(1100 * time.Millisecond)
	b := strings.Replace(mustRead(t, path), "sk-proj-first-cccccccccccccccc1111", "sk-proj-second-dddddddddddddddd2222", 1)
	os.WriteFile(path, []byte(b), 0o600)
	time.Sleep(1100 * time.Millisecond)
	d := ks.Data()
	if len(d.Retired) != 1 || d.Retired[0].Label != "proj" || !strings.HasSuffix(d.Retired[0].Hint, "1111") {
		t.Fatalf("hand edit not retired: %+v", d.Retired)
	}
	if !strings.Contains(mustRead(t, path), `"retired_keys"`) {
		t.Fatal("retirement should be persisted")
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
