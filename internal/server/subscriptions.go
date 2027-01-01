package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

type subscriptionNames struct {
	Name    string   `json:"name"`
	Short   string   `json:"short"`
	Aliases []string `json:"aliases"`
}

func (s *Server) apiSubscriptions(w http.ResponseWriter, r *http.Request) {
	d := s.keys.Data()
	view := s.plans.View()
	out := []map[string]any{}
	for _, sub := range d.Subscriptions {
		out = append(out, map[string]any{
			"id": sub.ID, "tool": sub.Tool, "current": d.CurrentSub(sub.Tool).ID == sub.ID,
			"plan": view.Accounts[sub.ID].Plan, "name": sub.Name, "short": sub.Short, "aliases": sub.Aliases,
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
	in.Name, in.Short = strings.TrimSpace(in.Name), strings.TrimSpace(in.Short)
	err := s.keys.Update(func(d *keystore.Data) error {
		sub := d.Sub(r.PathValue("id"))
		if sub == nil {
			return fmt.Errorf("unknown account")
		}
		if in.Name == "" || strings.ContainsAny(in.Name+in.Short, "\r\n\t") {
			return fmt.Errorf("enter a display name and use one line per field")
		}
		for _, other := range d.Subscriptions {
			if other.ID == sub.ID {
				continue
			}
			taken := func(value string) bool {
				return value != "" && (strings.EqualFold(value, other.ID) || strings.EqualFold(value, other.Short) || strings.EqualFold(value, other.Name))
			}
			if in.Name != sub.Name && taken(in.Name) || in.Short != sub.Short && taken(in.Short) {
				return fmt.Errorf("the display name or short name is already used by account %s", other.ID)
			}
		}
		sub.Name, sub.Short, sub.Aliases = in.Name, in.Short, in.Aliases
		return nil
	})
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	s.apiSubscriptions(w, r)
}
