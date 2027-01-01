// Package report rolls request rows up into day / week / month / quarter / year
// buckets and per-dimension breakdowns. Shared by the dashboard API and the CLI.
package report

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

type Period string

const (
	Day     Period = "day"
	Week    Period = "week"
	Month   Period = "month"
	Quarter Period = "quarter"
	Year    Period = "year"
)

func ParsePeriod(s string) (Period, error) {
	switch Period(s) {
	case Day, Week, Month, Quarter, Year:
		return Period(s), nil
	}
	return "", fmt.Errorf("period must be day, week, month, quarter or year (got %q)", s)
}

// Calendar fixes the timezone and the fiscal year start (quarters are aligned to
// it: with January they are calendar quarters, with February Q1 = Feb–Apr and Q4 = Nov–Jan).
type Calendar struct {
	Loc         *time.Location
	FiscalStart time.Month
}

// DefaultCalendar uses $CAP_TZ (IANA name) or the system zone, and
// $CAP_FISCAL_START_MONTH (1-12, default 1 = January).
func DefaultCalendar() Calendar {
	c := Calendar{Loc: time.Local, FiscalStart: time.January}
	if tz := os.Getenv("CAP_TZ"); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			c.Loc = l
		}
	}
	if m, err := strconv.Atoi(os.Getenv("CAP_FISCAL_START_MONTH")); err == nil && m >= 1 && m <= 12 {
		c.FiscalStart = time.Month(m)
	}
	return c
}

// Start returns the beginning of the bucket containing t.
func (c Calendar) Start(t time.Time, p Period) time.Time {
	t = t.In(c.Loc)
	y, m, d := t.Date()
	switch p {
	case Day:
		return time.Date(y, m, d, 0, 0, 0, 0, c.Loc)
	case Week:
		wd := (int(t.Weekday()) + 6) % 7 // weeks start Monday
		return time.Date(y, m, d-wd, 0, 0, 0, 0, c.Loc)
	case Month:
		return time.Date(y, m, 1, 0, 0, 0, 0, c.Loc)
	case Year:
		return time.Date(y, time.January, 1, 0, 0, 0, 0, c.Loc)
	case Quarter:
		off := (int(m) - int(c.FiscalStart) + 12) % 12
		return time.Date(y, m-time.Month(off%3), 1, 0, 0, 0, 0, c.Loc)
	}
	panic("bad period")
}

func (c Calendar) Next(start time.Time, p Period) time.Time {
	switch p {
	case Day:
		return start.AddDate(0, 0, 1)
	case Week:
		return start.AddDate(0, 0, 7)
	case Month:
		return start.AddDate(0, 1, 0)
	case Quarter:
		return start.AddDate(0, 3, 0)
	case Year:
		return start.AddDate(1, 0, 0)
	}
	panic("bad period")
}

// QuarterNumber is the fiscal quarter (1-4) containing t.
func (c Calendar) QuarterNumber(t time.Time) int {
	off := (int(t.In(c.Loc).Month()) - int(c.FiscalStart) + 12) % 12
	return off/3 + 1
}

func (c Calendar) Key(start time.Time, p Period) string {
	switch p {
	case Day, Week:
		return start.Format("2006-01-02")
	case Year:
		return start.Format("2006")
	case Month:
		return start.Format("2006-01")
	}
	return fmt.Sprintf("%s-Q%d", start.Format("2006-01"), c.QuarterNumber(start))
}

// Label is human readable; quarters always spell out their months so the fiscal
// alignment is unambiguous ("Q4 · Nov 2026 – Jan 2027").
func (c Calendar) Label(start time.Time, p Period) string {
	switch p {
	case Day:
		return start.Format("Mon Jan 2")
	case Week:
		return "Week of " + start.Format("Jan 2")
	case Year:
		return start.Format("2006")
	case Month:
		return start.Format("Jan 2006")
	}
	end := c.Next(start, p).AddDate(0, 0, -1)
	return fmt.Sprintf("Q%d · %s – %s", c.QuarterNumber(start), start.Format("Jan 2006"), end.Format("Jan 2006"))
}

// Range covers the last n buckets ending with the one containing now.
func (c Calendar) Range(p Period, n int, now time.Time) (from, to time.Time) {
	if n < 1 {
		n = 1
	}
	cur := c.Start(now, p)
	to = c.Next(cur, p)
	from = cur
	for i := 1; i < n; i++ {
		from = c.Start(from.Add(-time.Hour), p)
	}
	return from, to
}

// Totals accumulates usage. Cache writes are summed across TTLs.
type Totals struct {
	Requests    int64   `json:"requests"`
	Input       int64   `json:"input_tokens"`
	CacheRead   int64   `json:"cache_read_tokens"`
	CacheWrite  int64   `json:"cache_write_tokens"`
	Output      int64   `json:"output_tokens"`
	Reasoning   int64   `json:"reasoning_tokens"`
	WebSearches int64   `json:"web_searches"`
	CostUSD     float64 `json:"cost_usd"`
	ValueUSD    float64 `json:"value_usd"` // the same usage at API list price, plan-included usage too
	Unpriced    int64   `json:"unpriced_requests"`
}

func (t *Totals) Add(r *store.Record) {
	t.Requests += max(1, r.N)
	t.Input += r.InputTokens
	t.CacheRead += r.CacheReadTokens
	t.CacheWrite += r.CacheWrite5mTokens + r.CacheWrite1hTokens
	t.Output += r.OutputTokens
	t.Reasoning += r.ReasoningTokens
	t.WebSearches += r.WebSearchRequests
	t.CostUSD += r.CostUSD
	t.ValueUSD += max(r.ValueUSD, r.CostUSD) // rows from before value_usd only have a cost
	if r.N > 0 {
		t.Unpriced += r.NUnpriced
	} else if !r.Priced {
		t.Unpriced++
	}
}

func (t Totals) Tokens() int64 { return t.Input + t.CacheRead + t.CacheWrite + t.Output }

// Dimensions available for grouping.
var Dimensions = []string{"account", "model", "key", "provider", "project", "client", "billing"}

// Dim extracts a grouping value from a row.
func Dim(r *store.Record, by string) string {
	switch by {
	case "model":
		return r.Model
	case "key":
		if r.KeyName != "" {
			return r.KeyName
		}
		return KeyName(r, "", false)
	case "account":
		return r.Unit
	case "provider":
		return r.Provider
	case "project":
		if r.Project == "" {
			return "(unknown)"
		}
		return r.Project
	case "client":
		if r.Client == "" {
			return "(unknown)"
		}
		return r.Client
	case "billing":
		return billingName(r)
	}
	return ""
}

// billingName is the "paid by" dimension.
func billingName(r *store.Record) string {
	switch {
	case r.PaidBy != "":
		return r.PaidBy
	case r.FreeAutoReview():
		return "Free safety check"
	case r.Billing == store.BillingIncluded:
		return "Included usage"
	case r.Billing == store.BillingExtra:
		return "Usage credits"
	case r.Billing == store.BillingPlan:
		return "Subscription, other sessions"
	case r.Managed:
		return "API budget"
	}
	return "Other API key"
}

// tail is the short, human-recognisable end of a secret ("…a1B2").
func tail(hint, fp string) string {
	if i := strings.LastIndex(hint, "…"); i >= 0 && i+len("…") < len(hint) {
		return "…" + hint[i+len("…"):]
	}
	if fp != "" {
		return "#" + fp
	}
	return ""
}

// KeyName is the "key" dimension: one entry per actual secret, so a new or replaced
// key always shows up as its own line even if it reuses a label. label overrides
// the label recorded with the request (e.g. the key's current name).
func KeyName(r *store.Record, label string, retired bool) string {
	if r.Account != "" && !r.Managed {
		return r.KeyLabel // a subscription: its token rotates, so the account is the identity
	}
	t := tail(r.KeyHint, r.KeyFP)
	if !r.Managed {
		if t == "" {
			return "external (no key)"
		}
		return "external " + t
	}
	if label == "" {
		label = r.KeyLabel
	}
	if label == "" {
		label = r.KeyID
	}
	name := label
	if t != "" {
		name += " " + t
	}
	if retired {
		name += " (retired)"
	}
	return name
}

// Name fills in what rows are called: the key or account, and what paid. Keys, accounts and
// budgets go by their current names, so renaming one doesn't split its history.
func Name(rows []store.Record, d *keystore.Data) {
	plans, budgets := map[string]string{}, map[string]string{}
	for _, s := range d.Subscriptions {
		plans[s.ID] = s.Name
	}
	for _, b := range d.Budgets {
		budgets[b.ID] = b.Name
	}
	infos := map[string]keystore.KeyInfo{}
	for i := range rows {
		r := &rows[i]
		var info keystore.KeyInfo
		if r.KeyFP != "" {
			var ok bool
			if info, ok = infos[r.KeyFP]; !ok {
				info, _ = d.Lookup(r.KeyFP)
				infos[r.KeyFP] = info
			}
			if r.KeyHint == "" {
				r.KeyHint = info.Hint
			}
		}
		r.KeyName = KeyName(r, info.Label, info.Label != "" && !info.Active)
		if r.Account != "" && !r.Managed {
			if n := plans[r.Account]; n != "" {
				r.KeyName = n
			} else if r.KeyName == "" {
				r.KeyName = r.Account
			}
		}
		r.PaidBy, r.Unit = "", "Other API keys"
		switch {
		case r.Managed:
			r.Unit = budgets[d.BudgetOf(r.KeyFP)]
			r.PaidBy = "API budget: " + r.Unit
		case r.Account != "":
			r.Unit = r.KeyName
		}
		r.PaidBy = billingName(r)
	}
}

type Bucket struct {
	Key   string             `json:"key"`
	Label string             `json:"label"`
	Start time.Time          `json:"start"`
	End   time.Time          `json:"end"`
	Total Totals             `json:"total"`
	By    map[string]*Totals `json:"by"`
}

// Series buckets rows into contiguous periods (empty periods included) over [from, to).
func Series(rows []store.Record, c Calendar, p Period, by string, from, to time.Time) []Bucket {
	var out []Bucket
	idx := map[int64]int{}
	for s := c.Start(from, p); s.Before(to); s = c.Next(s, p) {
		idx[s.Unix()] = len(out)
		b := Bucket{Key: c.Key(s, p), Label: c.Label(s, p), Start: s, End: c.Next(s, p), By: map[string]*Totals{}}
		if s.Before(from) || b.End.After(to) {
			if s.Before(from) {
				b.Start = from
			}
			if b.End.After(to) {
				b.End = to
			}
			if p != Year {
				b.Label = b.Start.Format("Jan 2, 2006") + " - " + b.End.Add(-time.Nanosecond).Format("Jan 2, 2006")
			}
		}
		out = append(out, b)
	}
	for i := range rows {
		r := &rows[i]
		if r.TS.Before(from) || !r.TS.Before(to) {
			continue
		}
		j, ok := idx[c.Start(r.TS, p).Unix()]
		if !ok {
			continue
		}
		b := &out[j]
		b.Total.Add(r)
		if by != "" {
			k := Dim(r, by)
			if b.By[k] == nil {
				b.By[k] = &Totals{}
			}
			b.By[k].Add(r)
		}
	}
	return out
}

type Group struct {
	Name string `json:"name"`
	Totals
}

// Breakdown groups rows by a dimension, most expensive first, then by value.
func Breakdown(rows []store.Record, by string) []Group {
	m := map[string]*Totals{}
	for i := range rows {
		k := Dim(&rows[i], by)
		if m[k] == nil {
			m[k] = &Totals{}
		}
		m[k].Add(&rows[i])
	}
	out := make([]Group, 0, len(m))
	for k, t := range m {
		out = append(out, Group{Name: k, Totals: *t})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CostUSD != out[j].CostUSD {
			return out[i].CostUSD > out[j].CostUSD
		}
		if out[i].ValueUSD != out[j].ValueUSD {
			return out[i].ValueUSD > out[j].ValueUSD
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Sum totals a set of rows.
func Sum(rows []store.Record) Totals {
	var t Totals
	for i := range rows {
		t.Add(&rows[i])
	}
	return t
}
