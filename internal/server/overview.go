package server

import (
	"cmp"
	"slices"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/limits"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

// spans are the periods of the Usage tab around now, and the time they cover together.
func (s *Server) spans(now time.Time) (out map[string]periodView, first, last time.Time) {
	cal := s.cfg.Calendar
	out = map[string]periodView{}
	for name, p := range map[string]report.Period{"today": report.Day, "week": report.Week, "month": report.Month, "quarter": report.Quarter} {
		from := cal.Start(now, p)
		to := cal.Next(from, p)
		out[name] = periodView{Label: cal.Label(from, p), From: from, To: to}
		if first.IsZero() || from.Before(first) {
			first = from
		}
		if to.After(last) {
			last = to
		}
	}
	return out, first, last
}

func within(rows []store.Record, from, to time.Time) []store.Record {
	var out []store.Record
	for i := range rows {
		if t := rows[i].TS; !t.Before(from) && t.Before(to) {
			out = append(out, rows[i])
		}
	}
	return out
}

// accountView is one row of the accounts table: a subscription, an API budget, or the keys
// that aren't saved here.
type accountView struct {
	ID      string                   `json:"id"`
	Kind    string                   `json:"kind"` // plan | budget | other
	Tool    string                   `json:"tool"`
	Name    string                   `json:"name"`
	Periods map[string]report.Totals `json:"periods"`
	Credits *creditsView             `json:"usage_credits"` // the plan's paid extra usage this month
}

type creditsView struct {
	Used  float64  `json:"used_usd"`
	Limit *float64 `json:"limit_usd"`
}

func (s *Server) accountViews(d *keystore.Data, rows []store.Record, spans map[string]periodView) []*accountView {
	var out []*accountView
	byID := map[string]*accountView{}
	add := func(id, kind, tool, name string) *accountView {
		a := &accountView{ID: id, Kind: kind, Tool: tool, Name: name, Periods: map[string]report.Totals{}}
		for p := range spans {
			a.Periods[p] = report.Totals{}
		}
		byID[id] = a
		out = append(out, a)
		return a
	}
	view := s.plans.View()
	for _, sub := range d.Subscriptions {
		a := add(sub.ID, "plan", sub.Tool, sub.Name)
		if p := view.Accounts[sub.ID].Paid; p.Known && (p.Enabled || p.Used > 0) {
			a.Credits = &creditsView{Used: p.Used}
			if p.HasLimit {
				a.Credits.Limit = ptr(p.Limit)
			}
		}
	}
	for _, b := range d.Budgets {
		if slices.ContainsFunc(d.Keys, func(k keystore.Key) bool { return k.Budget == b.ID }) {
			add("budget:"+b.ID, "budget", "", b.Name)
		}
	}
	for i := range rows {
		r := &rows[i]
		var a *accountView
		switch {
		case r.Managed:
			id := d.BudgetOf(r.KeyFP)
			if a = byID["budget:"+id]; a == nil { // its keys were deleted since
				name := id
				if b := d.Budget(id); b != nil {
					name = b.Name
				}
				a = add("budget:"+id, "budget", "", name)
			}
		case r.Account != "":
			if a = byID[r.Account]; a == nil { // removed since
				a = add(r.Account, "plan", "", r.KeyName)
			}
		default:
			if a = byID["other"]; a == nil {
				a = add("other", "other", "", "Other API keys")
			}
		}
		for p, sp := range spans {
			if !r.TS.Before(sp.From) && r.TS.Before(sp.To) {
				t := a.Periods[p]
				t.Add(r)
				a.Periods[p] = t
			}
		}
	}
	kinds := []string{"plan", "budget", "other"}
	slices.SortStableFunc(out, func(a, b *accountView) int { return slices.Index(kinds, a.Kind) - slices.Index(kinds, b.Kind) })
	return out
}

// budgetView is a budget with how it got there and where it is heading.
type budgetView struct {
	limits.Status
	Pace      pace       `json:"pace"`
	Daily     []float64  `json:"daily"`         // spend per day, from the day of From up to today
	Projected *float64   `json:"projected_usd"` // at the end of the budget window at this pace
	RunsOut   *time.Time `json:"runs_out"`      // when the amount is used up at that pace
	ByKey     []keySpend `json:"by_key"`
}

type keySpend struct {
	ID    string  `json:"id"` // fingerprint
	Label string  `json:"label"`
	Spent float64 `json:"spent_usd"`
}

func (s *Server) budgetViews(d *keystore.Data, budgets []limits.Status, rows []store.Record, now time.Time) []budgetView {
	cal := s.cfg.Calendar
	of := map[string][]*store.Record{} // budget id
	for i := range rows {
		if r := &rows[i]; r.Managed && r.CostUSD > 0 {
			id := d.BudgetOf(r.KeyFP)
			of[id] = append(of[id], r)
		}
	}
	out := []budgetView{}
	for _, st := range budgets {
		var days []time.Time
		for t := cal.Start(st.From, report.Day); !t.After(now); t = cal.Next(t, report.Day) {
			days = append(days, t)
		}
		v := budgetView{Status: st, Daily: make([]float64, len(days)), ByKey: []keySpend{}}
		day := func(t time.Time) int {
			j := len(days) - 1
			for j > 0 && days[j].After(t) {
				j--
			}
			return j
		}
		keys, sum := map[string]*keySpend{}, 0.0
		active := activeSessions{}
		recentStart := now.Add(-2 * time.Hour)
		if st.From.After(recentStart) {
			recentStart = st.From
		}
		recentSpend := 0.0
		for _, r := range of[st.ID] {
			if r.TS.Before(st.From) || !r.TS.Before(st.To) {
				continue
			}
			k := keys[r.KeyFP]
			if k == nil {
				k = &keySpend{ID: r.KeyFP, Label: r.KeyName}
				keys[r.KeyFP] = k
			}
			k.Spent += r.CostUSD
			sum += r.CostUSD
			v.Daily[day(r.TS)] += r.CostUSD
			active.add(r, now)
			if !r.TS.Before(recentStart) && !r.TS.After(now) {
				recentSpend += r.CostUSD
			}
		}
		if c := st.Credit; c != nil && c.LeftAt != nil && !c.LeftAt.Before(st.From) {
			// What other programs spent shows on the day the amount left was entered.
			j := day(*c.LeftAt)
			v.Daily[j] = max(0, v.Daily[j]+st.SpentUSD-sum)
		}
		for _, k := range keys {
			v.ByKey = append(v.ByKey, *k)
		}
		slices.SortFunc(v.ByKey, func(a, b keySpend) int { return cmp.Or(cmp.Compare(b.Spent, a.Spent), cmp.Compare(a.ID, b.ID)) })
		// Use this budget's actual recent spend. Keep a labelled longer average
		// for sparse budgets. A credit entered by hand isn't a burst of requests.
		v.Pace = pace{Sessions: len(active), Method: "2h"}
		recent, j := 0.0, max(0, len(days)-7)
		for _, x := range v.Daily[j:] {
			recent += x
		}
		since := days[j]
		if since.Before(st.From) {
			since = st.From
		}
		passed := now.Sub(since).Hours() / 24
		if !st.Blocked {
			if recentSpend > 0 && now.Sub(recentStart) >= 30*time.Minute {
				v.Pace.PerHour = recentSpend / now.Sub(recentStart).Hours()
			} else if passed >= 1 && recent > 0 && st.Credit == nil {
				v.Pace.PerHour, v.Pace.Method = recent/(passed*24), "average"
			}
			limit := 0.0
			if st.LimitUSD != nil {
				limit = *st.LimitUSD
			}
			if st.Credit != nil {
				limit -= st.Credit.ReserveUSD
			}
			v.Projected, v.RunsOut = forecast(now, st.To, st.SpentUSD, limit, v.Pace.PerHour)
		}
		out = append(out, v)
	}
	return out
}
