package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/proxy"
	"github.com/sshh12/coding-agent-proxies/internal/routing"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

type ruleEdit struct {
	Rules    string  `json:"rules"`
	Previous *string `json:"previous,omitempty"`
}

func (s *Server) apiRouting(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var edit ruleEdit
		if err := readJSON(r, &edit); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		err := s.keys.Update(func(d *keystore.Data) error {
			if edit.Previous != nil && *edit.Previous != d.Rules {
				return fmt.Errorf("rules changed elsewhere. Reload before saving")
			}
			d.Rules = edit.Rules
			return nil
		})
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
	}
	writeJSON(w, 200, map[string]string{"rules": s.keys.Data().Rules})
}

// AutoInfo is the launcher and preview view. Never serialize the underlying
// selection, which references the actual provider keys.
type AutoInfo struct {
	Account        string   `json:"account"`
	Name           string   `json:"name"`
	ProjectAccount string   `json:"project_account,omitempty"`
	Project        string   `json:"project,omitempty"`
	Session        string   `json:"session,omitempty"`
	Spent          string   `json:"spent,omitempty"`
	Other          string   `json:"other,omitempty"`
	OtherUsed      float64  `json:"other_used,omitempty"`
	Payments       []string `json:"payments"`
	Skipped        []string `json:"skipped,omitempty"`
}

// A POST previews a draft without writing it. A launcher only uses GET.
func (s *Server) apiAuto(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d := s.keys.Data()
	if r.Method == http.MethodPost {
		var edit ruleEdit
		if err := readJSON(r, &edit); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		policy, err := routing.Parse(edit.Rules)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		d.Policy = policy
	}
	var out AutoInfo
	out.Project = store.ProjectName(q.Get("cwd"))
	spec := proxy.Session{Project: out.Project, Tool: q.Get("tool"), Account: q.Get("sub"), Model: q.Get("model"), Fast: q.Get("fast") == "1"}
	if spec.Account != "" {
		sub := d.Sub(spec.Account)
		if sub == nil || spec.Tool != "" && sub.Tool != spec.Tool {
			writeJSON(w, 404, map[string]string{"error": "no such account"})
			return
		}
		spec.Tool = sub.Tool
	} else if spec.Tool != keystore.ToolClaude && spec.Tool != keystore.ToolCodex {
		writeJSON(w, 400, map[string]string{"error": "choose claude or codex"})
		return
	}
	if spec.Tool != keystore.ToolClaude && (spec.Fast || q.Get("once") == "1") {
		writeJSON(w, 400, map[string]string{"error": "--fast and --print only apply to Claude"})
		return
	}
	spec.AssumeExhausted = r.Method == http.MethodPost && q.Get("exhausted") == "1"
	spec.App = spec.Tool == keystore.ToolClaude && q.Get("once") != "1"
	if run, ok := s.plans.Run(q.Get("run")); ok && run.Sub == spec.Account {
		out.Session, spec.Model, spec.Fast = run.Session, run.Model, run.Fast
	}
	if spec.Account == "" && len(d.Subs(spec.Tool)) > 1 {
		id, err := s.db.LastAccount(r.Context(), string(keystore.ProviderOf(spec.Tool)), q.Get("cwd"))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "couldn't read project history"})
			return
		}
		spec.ProjectAccount, out.ProjectAccount = id, id
		if q.Get("resume") == "1" {
			// The CLI looks up --continue/--last in one login's own history.
			if sub := d.Sub(id); sub != nil && sub.Tool == spec.Tool {
				spec.Account = id
			}
		}
	}
	selection := s.proxy.Select(r.Context(), &d, spec, nil)
	if selection.Sub == nil {
		writeJSON(w, 409, map[string]string{"error": selection.Why})
		return
	}
	out.Account, out.Name, out.Spent = selection.Sub.ID, selection.Sub.Name, selection.Spent
	if selection.Other != nil {
		out.Other, out.OtherUsed = selection.Other.ID, selection.OtherUsed
	}
	for _, p := range selection.Payments {
		if !slices.Contains(out.Payments, p.Label) {
			out.Payments = append(out.Payments, p.Label)
		}
	}
	out.Skipped = selection.Skipped
	if selection.Why != "" {
		out.Skipped = append(out.Skipped, selection.Why)
	}
	writeJSON(w, 200, out)
}

// Forecast queries are optional. Reuse the charts' rates for 30 seconds
// across concurrent requests. Limits and eligibility are always checked live.
type forecastCache struct {
	sync.Mutex
	at    time.Time
	rates map[string]float64
}

func (s *Server) runways(ctx context.Context, d *keystore.Data, model string, now time.Time) map[string]*float64 {
	f := &s.forecasts
	f.Lock()
	defer f.Unlock()
	budgets, windows := s.limits.Budgets(now), s.weekly(d, now)
	if now.Sub(f.at) > 30*time.Second {
		rates := map[string]float64{}
		rows, err := s.db.Rollup(ctx, store.Filter{From: now.AddDate(0, 0, -7), ManagedOnly: true})
		if err != nil {
			return nil
		}
		for _, v := range s.budgetViews(d, budgets, rows, now) {
			rates["budget:"+v.ID] = v.Pace.PerHour
		}
		for _, w := range windows {
			rates["sub:"+w.sub.ID+":"+w.ID] = s.limitWindow(ctx, w, nil, now).Pace.PerHour
		}
		f.at, f.rates = now, rates
	}
	out := map[string]*float64{}
	put := func(id string, remaining, rate float64) {
		if rate <= 0 {
			return
		}
		seconds := max(0, remaining) / rate * 3600
		if out[id] == nil || seconds < *out[id] {
			out[id] = &seconds
		}
	}
	for _, b := range budgets {
		if b.RemainingUSD == nil {
			continue
		}
		left := *b.RemainingUSD
		if b.Credit != nil {
			left -= b.Credit.ReserveUSD
		}
		put("budget:"+b.ID, left, f.rates["budget:"+b.ID])
	}
	for _, w := range windows {
		if w.active && w.Applies(model) {
			id := "sub:" + w.sub.ID
			put(id, 100-w.Percent(now), f.rates[id+":"+w.ID])
		}
	}
	return out
}
