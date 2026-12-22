package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

// One account's settings go to any selection of the others.
func TestCopySettingsBetweenManyAccounts(t *testing.T) {
	e := setupAuto(t)
	dirs := map[string]string{}
	write := func(id, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dirs[id], "settings.json"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		for _, id := range []string{"third", "fourth"} {
			d.Subscriptions = append(d.Subscriptions, keystore.Subscription{ID: id, Tool: keystore.ToolClaude, Name: "My " + id, Dir: t.TempDir()})
		}
		for _, s := range d.Subscriptions {
			dirs[s.ID] = s.Dir
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	write("alt", `{"model":"opus"}`)
	write("claude", `{"model":"opus","permissions":{"defaultMode":"auto"}}`)
	write("third", `{"permissions":{"defaultMode":"auto"},"model":"opus"}`)

	var all struct{ Tools []settingsTool }
	state := func() settingsTool {
		t.Helper()
		if code := e.admin(t, "GET", "/api/settings", "", &all); code != 200 || len(all.Tools) != 1 || all.Tools[0].Tool != "claude" || len(all.Tools[0].Accounts) != 4 {
			t.Fatalf("%d %+v", code, all) // Codex has one account: nothing to copy
		}
		return all.Tools[0]
	}
	if s := state(); s.Same || !s.Accounts[0].Current || s.Accounts[1].Current {
		t.Errorf("%+v", s)
	}
	var diff struct{ To []settingsAccount }
	e.admin(t, "GET", "/api/settings?from=claude", "", &diff)
	if len(diff.To) != 3 || diff.To[0].ID != "alt" || len(diff.To[0].Changes) != 1 || diff.To[0].Changes[0].New != "auto" || len(diff.To[1].Changes) != 0 || len(diff.To[2].Changes) != 2 {
		t.Fatalf("%+v", diff)
	}

	for body, want := range map[string]int{
		`{"from":"claude","to":[]}`:                400,
		`{"from":"nope","to":["alt"]}`:             400,
		`{"from":"claude","to":["alt","codex"]}`:   400, // another program: nothing is copied at all
		`{"from":"claude","to":["claude"]}`:        400,
		`{"from":"claude","to":["alt"],"dir":"x"}`: 400,
	} {
		if code := e.admin(t, "POST", "/api/settings", body, nil); code != want {
			t.Errorf("%s: %d", body, code)
		}
	}
	for _, tok := range []string{e.clientTok, e.srv.viewTok} { // sessions and the widget can't change settings
		resp := e.do(t, "POST", "/api/settings", map[string]string{"Authorization": "Bearer " + tok}, `{"from":"claude","to":["alt"]}`)
		if resp.Body.Close(); resp.StatusCode != 401 {
			t.Errorf("without the dashboard's token: %d", resp.StatusCode)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dirs["alt"], "settings.json")); strings.Contains(string(b), "auto") {
		t.Fatal("a refused copy changed something")
	}

	var out struct {
		Accounts []struct{ ID, Saved, Error string }
	}
	if code := e.admin(t, "POST", "/api/settings", `{"from":"claude","to":["alt","fourth"]}`, &out); code != 200 || len(out.Accounts) != 2 {
		t.Fatalf("%d %+v", code, out)
	}
	if a := out.Accounts; a[0].Error+a[1].Error+a[1].Saved != "" || !strings.HasPrefix(a[0].Saved, dirs["alt"]) {
		t.Errorf("%+v", a)
	}
	if !state().Same {
		t.Error("still different")
	}

	write("third", `{"model":`) // someone is editing it, or made a mistake
	if s := state(); s.Same || !strings.Contains(s.Accounts[2].Error+s.Accounts[3].Error, "mistake") {
		t.Errorf("%+v", s)
	}
	if code := e.admin(t, "GET", "/api/settings?from=third", "", nil); code != 409 {
		t.Errorf("copy from a broken file: %d", code)
	}
	e.admin(t, "POST", "/api/settings", `{"from":"claude","to":["third"]}`, &out)
	if out.Accounts[0].Error == "" {
		t.Error("a broken file was overwritten")
	}
}
