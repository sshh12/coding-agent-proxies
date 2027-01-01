package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

type subscriptionNames struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases"`
}

func (s *Server) apiSubscriptions(w http.ResponseWriter, r *http.Request) {
	d := s.keys.Data()
	view := s.plans.View()
	out := []map[string]any{}
	for _, sub := range d.Subscriptions {
		out = append(out, map[string]any{
			"id": sub.ID, "tool": sub.Tool, "current": d.CurrentSub(sub.Tool).ID == sub.ID,
			"plan": view.Accounts[sub.ID].Plan, "name": sub.Name, "aliases": sub.Aliases,
		})
	}
	writeJSON(w, 200, out)
}

// Preserve the id, login directory and all existing references to this account.
func (s *Server) apiEditSubscription(w http.ResponseWriter, r *http.Request) {
	var in subscriptionNames
	if err := readJSON(r, &in); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	err := s.keys.Update(func(d *keystore.Data) error {
		sub := d.Sub(r.PathValue("id"))
		if sub == nil {
			return fmt.Errorf("unknown account")
		}
		if in.Name == "" || strings.ContainsAny(in.Name, "\r\n\t") {
			return fmt.Errorf("enter a display name on one line")
		}
		for _, other := range d.Subscriptions {
			if other.ID != sub.ID && in.Name != sub.Name && strings.EqualFold(in.Name, other.Name) {
				return fmt.Errorf("the display name is already used by account %s", other.ID)
			}
		}
		sub.Name, sub.Aliases = in.Name, in.Aliases
		return nil
	})
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	s.apiSubscriptions(w, r)
}
