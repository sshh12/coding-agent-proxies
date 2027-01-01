package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/buildinfo"
	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

// routeRecent is how long a route counts as in use after its last request.
const routeRecent = 15 * time.Minute

// ---- widget connection ------------------------------------------------------------------

type viewFile struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// WidgetFile tells the widget where the proxy is. Its token is only for reading the status
// and choosing accounts.
func WidgetFile() string { return filepath.Join(paths.DataDir(), "widget.json") }

func loadViewToken() (string, error) {
	var v viewFile
	if b, err := os.ReadFile(WidgetFile()); err == nil {
		_ = json.Unmarshal(b, &v)
	}
	if len(v.Token) >= 32 {
		return v.Token, nil
	}
	b := make([]byte, 24)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

func writeWidgetFile(addr, token string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	b, _ := json.Marshal(viewFile{URL: "http://" + net.JoinHostPort(host, port), Token: token})
	if err := os.MkdirAll(paths.DataDir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(WidgetFile(), b, 0o600)
}

// ---- the status document -------------------------------------------------------------------

func ptr[T any](v T) *T { return &v }

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func pctText(p float64) string {
	if p > 0 && p < 10 && p != math.Trunc(p) {
		return fmt.Sprintf("%.1f%%", p)
	}
	return fmt.Sprintf("%.0f%%", math.Floor(p+0.5))
}

func dollars(v float64) string {
	s := fmt.Sprintf("%.2f", v)
	whole, frac, _ := strings.Cut(s, ".")
	neg := strings.HasPrefix(whole, "-")
	whole = strings.TrimPrefix(whole, "-")
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if neg {
		whole = "-" + whole
	}
	return "$" + whole + "." + frac
}

func (s *Server) status(ctx context.Context) statusDoc {
	now := time.Now()
	d := s.keys.Data()
	v := s.plans.View()
	doc := statusDoc{
		Schema: 1, Now: now, Version: buildinfo.String(), Started: s.started,
		Routes: []statusRoute{}, Accounts: []statusAccount{}, Events: []statusEvent{},
		Routing: statusRouting{NoAPICredits: d.Routing.NoAPICredits, NoUsageCredits: d.Routing.NoUsageCredits},
	}
	for _, tool := range []string{keystore.ToolClaude, keystore.ToolCodex} {
		cur := d.CurrentSub(tool)
		if cur == nil {
			continue
		}
		doc.Routes = append(doc.Routes, s.route(tool, cur, v, now))
		for _, sub := range d.Subs(tool) {
			doc.Accounts = append(doc.Accounts, s.planCard(ctx, sub, v.Accounts[sub.ID], sub.ID == cur.ID, now))
		}
	}
	doc.Accounts = append(doc.Accounts, s.budgetCards(ctx, &d, now)...)
	for _, e := range v.Events {
		doc.Events = append(doc.Events, statusEvent{TS: e.TS, Tool: e.Tool, Model: e.Model, From: e.From, To: e.To, Reason: e.Reason})
	}
	return doc
}

func (s *Server) route(tool string, cur *keystore.Subscription, v plan.View, now time.Time) statusRoute {
	r := statusRoute{Tool: tool, Command: tool + "-auto", Current: cur.ID, CurrentName: cur.ShortName(), Source: "idle"}
	l, ran := v.Last[tool]
	if ran {
		r.LastUsed, r.Model = timePtr(l.TS), l.Model
		if now.Sub(l.TS) < routeRecent {
			r.Source, r.SourceName = l.Source, l.Label
		}
	}
	model := ""
	if r.Source != "idle" {
		model = l.Model
	}
	if o := s.plans.Offer(*cur, model); o.Spent != nil {
		r.Note = fmt.Sprintf("%s's %s is used up until %s.", cur.ShortName(), o.Spent.Window, plan.When(o.Spent.Until, now))
		if o.Other != nil {
			r.Note += " " + o.Other.ShortName() + " has room."
		}
	}
	return r
}

func rank(id string) int {
	switch {
	case id == "5h":
		return 0
	case id == "7d":
		return 1
	case strings.HasPrefix(id, "model:"):
		return 2
	case strings.HasPrefix(id, "refused"):
		return 4
	}
	return 3
}

func bar(id, label string, pct float64, sev string, reset time.Time) statusRow {
	return statusRow{Type: "bar", ID: id, Label: label, Percent: ptr(min(max(pct, 0), 100)), Value: pctText(pct), Severity: sev, ResetsAt: timePtr(reset)}
}

func (s *Server) planCard(ctx context.Context, sub keystore.Subscription, a plan.Account, current bool, now time.Time) statusAccount {
	c := statusAccount{
		ID: sub.ID, Kind: "plan", Tool: sub.Tool, Name: sub.Name, Short: sub.ShortName(),
		Plan: a.Plan, Current: current, Status: "ok", Note: a.Note, CheckedAt: timePtr(a.Checked), Severity: "normal", Rows: []statusRow{},
	}
	switch a.Problem {
	case "signin", "apikey":
		c.Status = "signin"
	case "idle":
		c.Status = "stale"
	case "error":
		if now.Sub(a.Checked) > 15*time.Minute {
			c.Status = "error"
		}
	}
	ws := make([]plan.Window, 0, len(a.Windows))
	for _, w := range a.Windows {
		if strings.HasPrefix(w.ID, "refused") && !w.Spent(now) {
			continue
		}
		ws = append(ws, w)
	}
	sort.Slice(ws, func(i, j int) bool {
		if ri, rj := rank(ws[i].ID), rank(ws[j].ID); ri != rj {
			return ri < rj
		}
		return ws[i].ID < ws[j].ID
	})
	if len(ws) == 0 {
		if c.Note == "" {
			c.Note, c.Status = "Reading usage…", "stale"
		}
		return c
	}
	if sub.Tool == keystore.ToolClaude { // Claude leaves a window out when it is empty
		if _, ok := a.Windows["5h"]; !ok {
			c.Rows = append(c.Rows, statusRow{Type: "bar", ID: "5h", Label: "5-hour", Value: "no active window", Severity: "normal"})
		}
	}
	for _, w := range ws {
		pct, sev, reset := w.Percent(now), w.Severity, w.Reset
		if !reset.IsZero() && !now.Before(reset) { // that window is over: empty again
			sev, reset = "normal", time.Time{}
		}
		row := bar(w.ID, w.Label, pct, sev, reset)
		// ChatGPT can still report 0% after requests. Keep its quota intact
		// and show independently recorded activity for that same week.
		if sub.Tool == keystore.ToolCodex && w.ID == "7d" && pct == 0 && reset.After(now) && reset.Add(-week).Before(now) {
			n, err := s.db.PlanRequests(ctx, sub.ID, reset.Add(-week), now)
			if err == nil && n > 0 {
				row.Detail = fmt.Sprintf("%d requests on this PC since reset", n)
				if n == 1 {
					row.Detail = "1 request on this PC since reset"
				}
			}
		}
		if strings.HasPrefix(w.ID, "refused") {
			row.Value = "used up"
			if w.Match != "" {
				row.Detail = w.Match
			}
		}
		c.Rows = append(c.Rows, row)
		if w.Match != "-" && (c.Percent == nil || pct > *c.Percent) {
			c.Percent, c.Severity = ptr(min(pct, 100)), sev
		}
	}
	if row, ok := usageCredits(a.Paid, sub.Tool); ok {
		c.Rows = append(c.Rows, row)
	}
	return c
}

// usageCredits is the row for a plan's paid extra usage.
func usageCredits(p plan.Paid, tool string) (statusRow, bool) {
	r := statusRow{Type: "text", ID: "credits", Label: "Usage credits", Value: "off", Severity: "normal"}
	switch {
	case !p.Known:
		return r, false
	case !p.Enabled:
		return r, tool == keystore.ToolClaude // Codex plans without credits don't mention them
	case p.HasLimit && p.Limit > 0:
		pct := 100 * p.Used / p.Limit
		sev := "normal"
		if pct >= 90 {
			sev = "critical"
		} else if pct >= 75 {
			sev = "warning"
		}
		r = bar("credits", "Usage credits", pct, sev, time.Time{})
		r.Detail = dollars(p.Used) + " of " + dollars(p.Limit)
		if !p.CanPay {
			r.Detail += " · can't be used now"
		}
	case p.Unlimited:
		r.Value = "unlimited"
	case p.Balance != "" && p.Balance != "0":
		r.Value = p.Balance + " left"
	case !p.CanPay:
		r.Value = "used up"
	default:
		r.Value = dollars(p.Used) + " spent, no limit"
	}
	return r, true
}

// spendCache keeps the per-tool split for a few seconds: the widget asks often and the
// table is large.
type spendCache struct {
	mu   sync.Mutex
	at   time.Time
	rows []store.ClientSpend
}

func (s *Server) spendByClient(ctx context.Context, now time.Time) []store.ClientSpend {
	s.spend.mu.Lock()
	defer s.spend.mu.Unlock()
	if now.Sub(s.spend.at) > 20*time.Second {
		cal := s.cfg.Calendar
		from := cal.Start(now, report.Month)
		if rows, err := s.db.SpendByClient(ctx, from, cal.Next(from, report.Month), cal.Start(now, report.Day)); err == nil {
			s.spend.rows, s.spend.at = rows, now
		}
	}
	return s.spend.rows
}

// budgetCards shows the API budgets that have keys, one card each.
func (s *Server) budgetCards(ctx context.Context, d *keystore.Data, now time.Time) []statusAccount {
	names := map[string]string{"claude-code": "Claude", "codex": "Codex"}
	today, byClient := map[string]float64{}, map[string]map[string]float64{} // budget id
	for _, r := range s.spendByClient(ctx, now) {
		id := d.BudgetOf(r.KeyFP)
		if byClient[id] == nil {
			byClient[id] = map[string]float64{}
		}
		today[id] += r.Today
		byClient[id][orDefault(names[r.Client], "Other")] += r.Total
	}
	var out []statusAccount
	for _, st := range s.limits.Budgets(now) {
		if len(st.Keys) == 0 {
			continue
		}
		base := st.SpentUSD
		waits := st.Blocked && st.Credit != nil && st.SpentUSD < *st.LimitUSD-st.Credit.ReserveUSD
		row := statusRow{Type: "bar", ID: "month", Label: st.Month, Severity: "normal", ResetsAt: &st.To}
		if st.LimitUSD != nil {
			base = max(base, *st.LimitUSD)
			pct := 100 * st.Fraction
			row.Percent, row.Value = ptr(min(pct, 100)), pctText(pct)
			row.Detail = dollars(st.SpentUSD) + " of " + dollars(*st.LimitUSD)
			switch {
			case st.Blocked && !waits:
				row.Severity = "critical"
			case st.Warning:
				row.Severity = "warning"
			}
		} else {
			row.Value = "no limit"
			row.Detail = dollars(st.SpentUSD) + " spent"
		}
		row.Detail += " · " + dollars(today[st.ID]) + " today"
		for _, n := range []string{"Claude", "Codex", "Other"} {
			if st.Credit != nil {
				break // its month isn't the calendar's
			}
			v := byClient[st.ID][n]
			if n == "Other" && v == 0 {
				continue
			}
			share := 0.0
			if base > 0 {
				share = 100 * v / base
			}
			row.Segments = append(row.Segments, statusSegment{Name: n, Value: dollars(v), Share: share})
		}
		c := statusAccount{
			ID: "budget:" + st.ID, Kind: "budget", Name: st.Name, Short: st.Name, Plan: "API budget",
			Status: "ok", CheckedAt: &now, Percent: row.Percent, Severity: row.Severity, Rows: []statusRow{row},
		}
		off := true
		for i := range d.Keys {
			k := &d.Keys[i]
			if k.Off || k.Budget != st.ID {
				continue
			}
			off = false
			if why := s.plans.KeyProblem(keystore.Fingerprint(k.Secret)); why != "" && c.Note == "" {
				c.Note = k.Name() + ": " + why + ". Will try again later."
			}
		}
		if st.Credit != nil {
			c.Plan = "Monthly credit"
		}
		switch {
		case waits:
			c.Status, c.Note = "blocked", "Can't pay: "+st.Why+"."
		case st.Blocked && st.Credit != nil:
			c.Status, c.Note = "blocked", "Used up. Its keys aren't used until the next credit."
		case st.Blocked:
			c.Status, c.Note = "blocked", "Used up. Nothing is billed to it until it resets."
		case off:
			c.Note = "Its keys are turned off."
		case c.Note == "" && !st.Covers(true):
			c.Note = "Only pays for claude -p and the Agent SDK, not for interactive sessions."
		}
		out = append(out, c)
	}
	return out
}

// ---- endpoints -------------------------------------------------------------------------------

func (s *Server) apiStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.status(r.Context()))
}

func (s *Server) apiRefresh(w http.ResponseWriter, r *http.Request) {
	s.plans.Hurry("")
	writeJSON(w, 200, s.status(r.Context()))
}

// apiRouting chooses the account new sessions start on. The two spending switches need
// the dashboard's admin token.
func (s *Server) apiRouting(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Current        map[string]string `json:"current"`
		NoAPICredits   *bool             `json:"no_api_credits"`
		NoUsageCredits *bool             `json:"no_usage_credits"`
	}
	if err := readJSON(r, &in); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if (in.NoAPICredits != nil || in.NoUsageCredits != nil) && s.roleOf(r) < roleAdmin {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	err := s.keys.Update(func(d *keystore.Data) error {
		for tool, id := range in.Current {
			if err := d.SetCurrent(tool, id); err != nil {
				return err
			}
		}
		if in.NoAPICredits != nil {
			d.Routing.NoAPICredits = *in.NoAPICredits
		}
		if in.NoUsageCredits != nil {
			d.Routing.NoUsageCredits = *in.NoUsageCredits
		}
		return nil
	})
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, s.status(r.Context()))
}

// apiAuto tells a launcher how its session's account is doing, before and after a run.
func (s *Server) apiAuto(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d := s.keys.Data()
	sub := d.Sub(q.Get("sub"))
	if sub == nil {
		writeJSON(w, 404, map[string]string{"error": "no such account"})
		return
	}
	var out AutoInfo
	if run, ok := s.plans.Run(q.Get("run")); ok {
		out.Session, out.Model = run.Session, run.Model
	}
	o := s.plans.Offer(*sub, out.Model)
	if o.Spent != nil {
		out.Spent = fmt.Sprintf("%s's %s is used up until %s", sub.ShortName(), o.Spent.Window, plan.When(o.Spent.Until, time.Now()))
	}
	out.Extra = o.Extra
	if o.Other != nil {
		out.Other, out.OtherName, out.OtherUsed = o.Other.ID, o.Other.ShortName(), o.Used
	}
	once := q.Get("once") == "1" // `claude -p`
	switch k, spent := s.proxy.ChooseKey(&d, keystore.ProviderOf(sub.Tool), sub.Tool == keystore.ToolClaude && !once, time.Now()); {
	case d.Routing.NoAPICredits:
		out.Credits = "turned off in the dashboard"
	case k == nil:
		out.Credits = "no API key is set up"
	case len(spent) > 0:
		var why []string
		for _, st := range spent {
			if p := st.Problem(!once); !slices.Contains(why, p) {
				why = append(why, p)
			}
		}
		out.Credits = strings.Join(why, " and ")
	default:
		fp := keystore.Fingerprint(k.Secret)
		st := s.limits.Status(fp, time.Now())
		out.Credits, out.Budget, out.Kind = s.plans.KeyProblem(fp), st.Name, st.Kind
	}
	writeJSON(w, 200, out)
}

// AutoInfo is GET /api/auto.
type AutoInfo struct {
	Session   string  `json:"session"` // the CLI's conversation id
	Model     string  `json:"model"`
	Spent     string  `json:"spent"` // "" = the account has included usage left
	Other     string  `json:"other"` // account id with room, "" = none
	OtherName string  `json:"other_name"`
	OtherUsed float64 `json:"other_used"`
	Budget    string  `json:"budget"`  // the API budget that pays after the plan
	Kind      string  `json:"kind"`    // monthly | credit
	Credits   string  `json:"credits"` // why no API budget can pay, "" = Budget does
	Extra     bool    `json:"extra"`   // the plan is used up and usage credits pay after the API budgets
}
