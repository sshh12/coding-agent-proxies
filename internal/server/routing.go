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

// RoutingPreview is accepted only by the admin preview endpoint. A preview
// uses the same balances as 'apx limit', before any credit reserve.
type RoutingPreview struct {
	Explain    bool                `json:"explain,omitempty"`
	Rules      string              `json:"rules"`
	BudgetLeft map[string]*float64 `json:"budget_left,omitempty"`
}

func (p RoutingPreview) validateBalances(d *keystore.Data) error {
	for id, left := range p.BudgetLeft {
		b := d.Budget(id)
		switch {
		case b == nil:
			return fmt.Errorf("unknown budget %q. See apx limit", id)
		case b.MonthlyUSD == nil:
			return fmt.Errorf("budget %q is unlimited and has no remaining balance", id)
		case left == nil || *left < 0 || *left > *b.MonthlyUSD:
			return fmt.Errorf("balance for %q must be between 0 and %g USD", id, *b.MonthlyUSD)
		}
	}
	return nil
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
	Trace                []string            `json:"trace,omitempty"`
	Account              string              `json:"account"`
	Name                 string              `json:"name"`
	SubscriptionLastHere string              `json:"subscription_last_here,omitempty"`
	Project              string              `json:"project,omitempty"`
	Session              string              `json:"session,omitempty"`
	Spent                string              `json:"spent,omitempty"`
	Other                string              `json:"other,omitempty"`
	OtherUsed            float64             `json:"other_used,omitempty"`
	Payments             []string            `json:"payments"`
	Skipped              []string            `json:"skipped,omitempty"`
	BudgetLeft           map[string]*float64 `json:"assumed_budget_left,omitempty"`
}

// A POST previews a draft without writing it. A launcher only uses GET.
func (s *Server) apiAuto(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d := s.keys.Data()
	var out AutoInfo
	if r.Method == http.MethodPost {
		var edit RoutingPreview
		if err := readJSON(r, &edit); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		compile := routing.Parse
		if edit.Explain {
			compile = routing.Explain
		}
		policy, err := compile(edit.Rules, d.RoutingBudgets())
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if err := edit.validateBalances(&d); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		out.BudgetLeft = edit.BudgetLeft
		d.Policy = policy
	}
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
	spec.Mode = q.Get("mode")
	if spec.Mode == "" {
		spec.Mode = "interactive"
	}
	valid := spec.Mode == "interactive" || spec.Tool == keystore.ToolClaude && (spec.Mode == "print" || spec.Mode == "sdk") || spec.Tool == keystore.ToolCodex && spec.Mode == "exec"
	if !valid || spec.Fast && spec.Tool != keystore.ToolClaude {
		writeJSON(w, 400, map[string]string{"error": "invalid mode for this tool. Claude supports interactive, print and sdk. Codex supports interactive and exec. Fast requires Claude."})
		return
	}
	spec.AssumeExhausted = r.Method == http.MethodPost && q.Get("exhausted") == "1"
	spec.AssumeBudgetLeft = out.BudgetLeft
	spec.App = spec.Tool == keystore.ToolClaude && spec.Mode == "interactive"
	if run, ok := s.plans.Run(q.Get("run")); ok && run.Sub == spec.Account {
		out.Session, spec.Model, spec.Fast = run.Session, run.Model, run.Fast
	}
	if spec.Account == "" {
		id, err := s.db.LastAccount(r.Context(), string(keystore.ProviderOf(spec.Tool)), q.Get("cwd"))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "couldn't read project history"})
			return
		}
		spec.SubscriptionLastHere, out.SubscriptionLastHere = id, id
		if q.Get("resume") == "1" {
			// The CLI looks up --continue/--last in one login's own history.
			if sub := d.Sub(id); sub != nil && sub.Tool == spec.Tool {
				spec.Account = id
			}
		}
	}
	selection := s.proxy.Select(r.Context(), &d, spec, nil)
	if selection.PolicyError != nil {
		writeJSON(w, 400, map[string]string{"error": selection.Why})
		return
	}
	if selection.Trace != nil {
		out.Trace = selection.Trace
		if spec.Account != "" {
			out.Trace = append([]string{"start bypassed: pinned subscription " + spec.Account}, out.Trace...)
		}
	}
	if selection.Sub == nil {
		if out.Trace != nil {
			out.Skipped = []string{selection.Why}
			writeJSON(w, 200, out)
			return
		}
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
	at       time.Time
	rates    map[string]float64
	sessions map[string]int
}

func (s *Server) routingForecasts(ctx context.Context, d *keystore.Data, q proxy.Session, now time.Time) map[string]routing.Forecast {
	f := &s.forecasts
	f.Lock()
	defer f.Unlock()
	budgets, windows := s.limits.Budgets(now), s.weekly(d, now)
	if now.Sub(f.at) > 30*time.Second {
		rates := map[string]float64{}
		sessions := map[string]int{}
		rows, err := s.db.Rollup(ctx, store.Filter{From: now.AddDate(0, 0, -7)})
		if err != nil {
			return nil
		}
		for _, v := range s.budgetViews(d, budgets, rows, now) {
			rates["budget:"+v.ID] = v.Pace.PerHour
			sessions["budget:"+v.ID] = v.Pace.Sessions
		}
		for _, w := range windows {
			id := "sub:" + w.sub.ID + ":" + w.ID
			pace := s.limitWindow(ctx, w, rows, now).Pace
			rates[id] = pace.PerHour
			sessions[id] = pace.Sessions
		}
		f.at, f.rates, f.sessions = now, rates, sessions
	}
	out := map[string]routing.Forecast{}
	put := func(id, metric string, left *float64) {
		v := out[id]
		v.ActiveSessions = max(v.ActiveSessions, f.sessions[metric])
		if rate := f.rates[metric]; rate > 0 && left != nil {
			h := max(0, *left) / rate
			if v.Hours == nil || h < *v.Hours {
				v.Hours = &h
			}
		}
		out[id] = v
	}
	for _, b := range budgets {
		id := "budget:" + b.ID
		put(id, id, b.WithBalance(q.AssumeBudgetLeft[b.ID]).SpendableUSD())
	}
	for _, w := range windows {
		if w.active && w.Applies(q.Model) {
			id := "sub:" + w.sub.ID
			put(id, id+":"+w.ID, ptr(100-w.Percent(now)))
		}
	}
	return out
}
