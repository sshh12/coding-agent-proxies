package server

import (
	"cmp"
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

const week = 7 * 24 * time.Hour

func earliest(a, b time.Time) time.Time {
	if b.IsZero() || a.Before(b) {
		return a
	}
	return b
}

// noteLimit keeps a history of how much of each weekly limit was used. The providers only
// ever tell the current number.
func (s *Server) noteLimit(account string, w plan.Window) {
	if !isWeekly(w) || w.Reset.IsZero() {
		return
	}
	s.noted.Lock()
	defer s.noted.Unlock()
	id := account + "|" + w.ID
	old, ok := s.noted.last[id]
	if ok && (w.Seen.Before(old.Seen) || w.Used == old.Used && sameReset(w.Reset, old.Reset)) {
		return
	}
	if s.noted.last == nil {
		s.noted.last = map[string]plan.Window{}
	}
	s.noted.last[id] = w
	go func() {
		if err := s.db.AddLimitReading(context.Background(), account, w.ID, store.LimitReading{TS: w.Seen, Resets: w.Reset, Used: w.Percent(w.Seen)}); err != nil {
			log.Printf("limits: %v", err)
		}
	}()
}

func isWeekly(w plan.Window) bool { return strings.HasPrefix(w.Label, "Weekly") }

// sameReset allows for the seconds by which two answers about one week differ.
func sameReset(a, b time.Time) bool { return a.Sub(b).Abs() < time.Hour }

// weeklyWindow is one weekly limit of a subscription.
type weeklyWindow struct {
	sub keystore.Subscription
	plan.Window
	active bool // it has begun and not ended
}

func (w weeklyWindow) from() time.Time {
	if !w.active {
		return time.Time{}
	}
	return w.Reset.Add(-week)
}

func (s *Server) weekly(d *keystore.Data, now time.Time) []weeklyWindow {
	var out []weeklyWindow
	view := s.plans.View()
	for _, sub := range d.Subscriptions {
		for _, w := range view.Accounts[sub.ID].Windows {
			if isWeekly(w) {
				out = append(out, weeklyWindow{sub: sub, Window: w, active: now.Before(w.Reset) && now.After(w.Reset.Add(-week))})
			}
		}
	}
	return out
}

// limitView is a subscription with how its weekly limits got where they are.
type limitView struct {
	Account string        `json:"account"`
	Name    string        `json:"name"`
	Plan    string        `json:"plan"`
	Windows []limitWindow `json:"windows"`
}

type limitWindow struct {
	ID       string       `json:"id"`
	Label    string       `json:"label"`
	From     *time.Time   `json:"from"`
	To       *time.Time   `json:"to"`
	Used     float64      `json:"used"` // percent
	Blocked  bool         `json:"blocked"`
	Warning  bool         `json:"warning"`
	Points   []limitPoint `json:"points"`        // empty = no active week
	Measured *time.Time   `json:"measured_from"` // points before this are estimates; null = none are
	Project  *float64     `json:"projected"`     // percent at reset if the current load continues
	Pace     pace         `json:"pace"`
	RunsOut  *time.Time   `json:"runs_out"`
}

type limitPoint struct {
	T    time.Time `json:"t"`
	Used float64   `json:"used"`
}

func (s *Server) limitViews(ctx context.Context, d *keystore.Data, windows []weeklyWindow, rows []store.Record, now time.Time) []limitView {
	out := []limitView{}
	view := s.plans.View()
	for _, sub := range d.Subscriptions {
		v := limitView{Account: sub.ID, Name: sub.Name, Plan: view.Accounts[sub.ID].Plan, Windows: []limitWindow{}}
		for _, w := range windows {
			if w.sub.ID == sub.ID {
				v.Windows = append(v.Windows, s.limitWindow(ctx, w, rows, now))
			}
		}
		slices.SortFunc(v.Windows, func(a, b limitWindow) int { // the limit for every model first
			return cmp.Or(cmp.Compare(strings.Count(a.ID, ":"), strings.Count(b.ID, ":")), cmp.Compare(a.Label, b.Label))
		})
		out = append(out, v)
	}
	return out
}

func (s *Server) limitWindow(ctx context.Context, w weeklyWindow, rows []store.Record, now time.Time) limitWindow {
	used := w.Percent(now)
	v := limitWindow{ID: w.ID, Label: w.Label, Used: used, Blocked: w.Spent(now), Warning: used >= 80, Points: []limitPoint{}}
	if !w.active {
		return v
	}
	from := w.from()
	v.From, v.To = &from, ptr(w.Reset)

	var raw, known []limitPoint
	readings, err := s.db.LimitReadings(ctx, w.sub.ID, w.ID, from)
	if err != nil {
		log.Printf("limits: %v", err)
	}
	for _, r := range readings {
		if !sameReset(r.Resets, w.Reset) || r.TS.After(now) {
			continue
		}
		p := limitPoint{T: r.TS, Used: r.Used}
		raw = append(raw, p)
		if n := len(known); n > 0 && r.TS.Truncate(time.Hour).Equal(known[n-1].T.Truncate(time.Hour)) && n > 1 {
			known[n-1] = p // one per hour is enough
		} else {
			known = append(known, p)
		}
	}
	if len(known) == 0 {
		known = []limitPoint{{T: w.Seen, Used: used}}
	}
	counts := func(r *store.Record) bool {
		return r.Account == w.sub.ID && !r.Managed && r.Billing != store.BillingExtra && !r.FreeAutoReview() && w.Applies(r.Model)
	}

	// Before the first reading only the shape is known: from what the sessions used.
	v.Points = append(v.Points, limitPoint{T: from})
	if first := known[0]; first.T.Sub(from) > time.Hour && first.Used > 0 {
		v.Measured = &first.T
		hours := make([]float64, int(first.T.Sub(from)/time.Hour)+1)
		sum := 0.0
		for i := range rows {
			r := &rows[i]
			if r.TS.Before(from) || !r.TS.Before(first.T) || !counts(r) {
				continue
			}
			hours[int(r.TS.Sub(from)/time.Hour)] += r.ValueUSD
			sum += r.ValueUSD
		}
		so := 0.0
		for i, x := range hours[:len(hours)-1] {
			if so += x; sum > 0 {
				v.Points = append(v.Points, limitPoint{T: from.Add(time.Duration(i+1) * time.Hour), Used: first.Used * so / sum})
			}
		}
	}
	v.Points = append(v.Points, known...)
	if last := v.Points[len(v.Points)-1]; last.T.Before(now) {
		v.Points = append(v.Points, limitPoint{T: now, Used: used})
	}

	active := activeSessions{}
	for i := range rows {
		r := &rows[i]
		if (!r.TS.Before(from) || !r.LastTS.Before(from)) && counts(r) {
			active.add(r, now)
		}
	}
	v.Pace = pace{Sessions: len(active), Method: "recent"}
	if !v.Blocked {
		v.Pace.PerHour = weeklyRate(raw, from, now, used)
		v.Project, v.RunsOut = forecast(now, w.Reset, used, 100, v.Pace.PerHour)
	}
	return v
}
