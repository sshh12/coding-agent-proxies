package server

import (
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/settings"
)

// Accounts of one program each have their own settings, and a conversation that moves gets the
// settings of the account it moves to. The dashboard shows whether they differ and copies one
// account's to any number of others.

type settingsTool struct {
	Tool     string            `json:"tool"`
	Accounts []settingsAccount `json:"accounts"`
	Same     bool              `json:"same"`
}

type settingsAccount struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Current bool   `json:"current"`
	Error   string `json:"error,omitempty"` // its settings can't be read

	// Only when another account's settings would be copied here.
	Changes []settings.Change `json:"changes,omitempty"`
	Servers []string          `json:"servers,omitempty"` // MCP servers to add there by hand
	Plugins []string          `json:"plugins,omitempty"` // plugins to install there by hand
}

// settingsOf reads the settings of every account of a program.
func settingsOf(d *keystore.Data, tool string) (accts []settingsAccount, sets []*settings.Set) {
	cur := d.CurrentSub(tool)
	for _, sub := range d.Subs(tool) {
		a := settingsAccount{ID: sub.ID, Name: sub.Name, Current: cur != nil && cur.ID == sub.ID}
		set, err := settings.Load(tool, sub.Dir)
		if err != nil {
			a.Error = err.Error()
		}
		accts, sets = append(accts, a), append(sets, set)
	}
	return accts, sets
}

// apiSettings is GET /api/settings: programs with several accounts and whether their settings
// are the same. With ?from=ID it says what copying that account's settings would change.
func (s *Server) apiSettings(w http.ResponseWriter, r *http.Request) {
	d := s.keys.Data()
	if from := r.URL.Query().Get("from"); from != "" {
		sub := d.Sub(from)
		if sub == nil {
			writeJSON(w, 404, map[string]string{"error": "no such account"})
			return
		}
		accts, sets := settingsOf(&d, sub.Tool)
		i := slices.IndexFunc(accts, func(a settingsAccount) bool { return a.ID == from })
		if accts[i].Error != "" {
			writeJSON(w, 409, map[string]string{"error": accts[i].Error})
			return
		}
		to := []settingsAccount{}
		for j, a := range accts {
			if j == i {
				continue
			}
			if a.Error == "" {
				a.Changes = sets[i].Diff(sets[j])
				a.Servers, a.Plugins = sets[i].Missing(sets[j])
			}
			to = append(to, a)
		}
		writeJSON(w, 200, map[string]any{"from": from, "to": to})
		return
	}
	tools := []settingsTool{}
	for _, tool := range []string{keystore.ToolClaude, keystore.ToolCodex} {
		if len(d.Subs(tool)) < 2 {
			continue
		}
		accts, sets := settingsOf(&d, tool)
		t := settingsTool{Tool: tool, Accounts: accts, Same: true}
		for i := range accts {
			t.Same = t.Same && accts[i].Error == "" && sets[i].Key() == sets[0].Key()
		}
		tools = append(tools, t)
	}
	writeJSON(w, 200, map[string]any{"tools": tools})
}

// apiSettingsCopy is POST /api/settings: copy one account's settings to others.
func (s *Server) apiSettingsCopy(w http.ResponseWriter, r *http.Request) {
	var in struct {
		From string   `json:"from"`
		To   []string `json:"to"`
	}
	if err := readJSON(r, &in); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	d := s.keys.Data()
	from := d.Sub(in.From)
	if from == nil || len(in.To) == 0 {
		writeJSON(w, 400, map[string]string{"error": "choose an account to copy from and at least one to copy to"})
		return
	}
	src, err := settings.Load(from.Tool, from.Dir)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	var subs []*keystore.Subscription
	for _, id := range in.To { // all of them make sense before the first one changes
		to := d.Sub(id)
		if to == nil || to.Tool != from.Tool || to.ID == from.ID {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("settings can't be copied from %s to %q", from.Name, id)})
			return
		}
		subs = append(subs, to)
	}
	type done struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Saved string `json:"saved"` // the folder with what was replaced, "" when nothing was
		Error string `json:"error,omitempty"`
	}
	out := []done{}
	for _, to := range subs {
		o := done{ID: to.ID, Name: to.Name}
		dst, err := settings.Load(to.Tool, to.Dir)
		if err == nil {
			o.Saved, err = src.Copy(dst, time.Now())
		}
		if err != nil {
			o.Error = err.Error()
			log.Printf("settings: from %s to %s: %v", from.ID, to.ID, err)
		} else {
			log.Printf("settings: copied from %s to %s", from.ID, to.ID)
		}
		out = append(out, o)
	}
	writeJSON(w, 200, map[string]any{"accounts": out})
}
