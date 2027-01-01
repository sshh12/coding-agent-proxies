// Package limits enforces the monthly API budgets.
//
// The tracker keeps each key's month-to-date spend in memory (seeded from the database,
// then updated as each request finishes), so checking a budget costs nothing on the
// request path and isn't delayed by the batched database writer.
package limits

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/report"
)

// Status is one budget's month.
type Status struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Kind         string    `json:"kind"`      // monthly | credit
	Keys         []string  `json:"keys"`      // ids of the keys that draw on it
	LimitUSD     *float64  `json:"limit_usd"` // nil = no limit
	SpentUSD     float64   `json:"spent_usd"`
	RemainingUSD *float64  `json:"remaining_usd,omitempty"`
	Fraction     float64   `json:"fraction"` // spent / limit, 0 without a limit
	Blocked      bool      `json:"blocked"`
	Warning      bool      `json:"warning"` // at or above 80%
	Month        string    `json:"month"`
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	Why          string    `json:"why"` // why it can't pay now, "" = it can
	Credit       *Credit   `json:"credit,omitempty"`
}

// Credit is the part of a budget that only a plan's monthly API credit has.
type Credit struct {
	Expires     time.Time  `json:"expires"`
	LeftUSD     *float64   `json:"left_usd"` // as last entered
	LeftAt      *time.Time `json:"left_at"`
	Account     string     `json:"account"`
	AccountName string     `json:"account_name"`
	ReserveUSD  float64    `json:"reserve_usd"` // never spent: past the credit the account's own money pays
}

const (
	usedUp      = "used up"
	reserve     = 0.01          // of a credit
	renewalWait = 6 * time.Hour // a new credit arrives some time after the plan is paid
)

// title is how a sentence names the budget.
func (s Status) title() string {
	if s.Credit == nil {
		return "this month's API budget"
	}
	if strings.Contains(strings.ToLower(s.Name), "credit") {
		return "the " + s.Name
	}
	return "the " + s.Name + " credit"
}

// Problem says why a provider and request type cannot use this budget.
// A monthly Claude credit never funds OpenAI, even on a shared budget.
func (s Status) Problem(provider keystore.Provider, app bool) string {
	switch {
	case s.Credit != nil && provider != keystore.Anthropic:
		return s.title() + " only covers Anthropic requests"
	case s.Credit != nil && app:
		return s.title() + " doesn't cover interactive sessions"
	case !s.Blocked:
		return ""
	case s.Why != usedUp:
		return s.title() + " can't pay (" + s.Why + ")"
	}
	return s.title() + " is used up"
}

// SpendableUSD excludes the reserve on a monthly credit. Unlimited budgets
// have no numeric balance for routing comparisons or runway estimates.
func (s Status) SpendableUSD() *float64 {
	if s.RemainingUSD == nil || s.Credit == nil {
		return s.RemainingUSD
	}
	left := max(0, *s.RemainingUSD-s.Credit.ReserveUSD)
	return &left
}

// WithBalance returns a preview copy. A different balance can clear an
// exhausted budget, but cannot renew an expired or unconfirmed credit.
func (s Status) WithBalance(left *float64) Status {
	if left == nil || s.LimitUSD == nil {
		return s
	}
	s.RemainingUSD = left
	s.SpentUSD = *s.LimitUSD - *left
	if s.Why == usedUp {
		s.Why = ""
	}
	s.updateUsage()
	return s
}

func (s *Status) updateUsage() {
	if s.LimitUSD != nil {
		most := *s.LimitUSD
		s.Fraction = 1
		if most > 0 {
			s.Fraction = s.SpentUSD / most
		}
		s.Warning = s.Fraction >= 0.8
		if s.Credit != nil {
			most -= s.Credit.ReserveUSD
		}
		if s.Why == "" && s.SpentUSD >= most {
			s.Why = usedUp
		}
	}
	s.Blocked = s.Why != ""
}

// Refusal explains why nothing can pay for a request, to whoever made it.
func Refusal(spent []Status, provider keystore.Provider, app bool) string {
	var parts, others []string
	month := ""
	for _, s := range spent {
		if s.Credit != nil {
			others = append(others, s.Problem(provider, app))
		} else if s.LimitUSD != nil {
			parts = append(parts, fmt.Sprintf("%s, %s of %s spent", s.Name, USD(s.SpentUSD), USD(*s.LimitUSD)))
			month = s.Month
		}
	}
	var out []string
	if len(parts) > 0 {
		out = append(out, fmt.Sprintf("Monthly API budget reached: %s in %s. "+
			"To raise it, run `apx limit set AMOUNT` or use the dashboard (`apx ui`).", strings.Join(parts, "; "), month))
	}
	for _, o := range others {
		out = append(out, strings.ToUpper(o[:1])+o[1:]+".")
	}
	return strings.Join(out, " ")
}

// USD formats money, keeping precision for sub-cent amounts.
func USD(v float64) string {
	if v > 0 && v < 0.01 {
		return fmt.Sprintf("$%.6f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

type Tracker struct {
	// Plan is the plan a subscription is on now, for credits that come with one.
	Plan func(account string) string

	cal  report.Calendar
	keys func() keystore.Data                                                      // current budgets (hot-reloaded config)
	sum  func(ctx context.Context, from, to time.Time) (map[string]float64, error) // spend per key fingerprint in [from, to)
	now  func() time.Time                                                          // replaced in tests

	mu    sync.Mutex
	spent map[int64]*spell // by start, in ms: the month, and one per credit
}

// spell is what each key (fingerprint) spent in a stretch of time.
type spell struct {
	from, to time.Time
	by       map[string]float64
}

func New(cal report.Calendar, keys func() keystore.Data, sum func(ctx context.Context, from, to time.Time) (map[string]float64, error)) *Tracker {
	return &Tracker{cal: cal, keys: keys, sum: sum, now: time.Now, spent: map[int64]*spell{}}
}

// term is the time a budget's amount is for.
type term struct {
	from, to time.Time
	since    time.Time // count requests from here
	base     float64   // spent before that
	renewed  bool      // a later grant than the one that was entered
}

func (t *Tracker) term(b *keystore.Budget, now time.Time) term {
	c := b.Credit
	if c == nil {
		from := t.cal.Start(now, report.Month)
		return term{from: from, to: t.cal.Next(from, report.Month), since: from}
	}
	from, to, n := c.Period(now)
	p := term{from: from, to: to, since: from, renewed: n > 0}
	if c.LeftUSD != nil && b.MonthlyUSD != nil && !c.LeftAt.After(now) && c.LeftAt.Before(to) && (n == 0 || !c.LeftAt.Before(from)) {
		p.since, p.base = c.LeftAt, max(0, *b.MonthlyUSD-*c.LeftUSD)
	}
	return p
}

// load reads the spending of every budget's term from the database, once (lock held).
func (t *Tracker) load(d *keystore.Data, now time.Time) []term {
	terms, used := make([]term, len(d.Budgets)), map[int64]bool{}
	for i := range d.Budgets {
		p := t.term(&d.Budgets[i], now)
		id := p.since.UnixMilli()
		terms[i], used[id] = p, true
		if s := t.spent[id]; s != nil && s.to.Equal(p.to) {
			continue
		}
		v, err := t.sum(context.Background(), p.since, p.to)
		if err != nil {
			log.Printf("limits: spend so far: %v", err)
		}
		if v == nil {
			v = map[string]float64{}
		}
		t.spent[id] = &spell{from: p.since, to: p.to, by: v}
	}
	for id := range t.spent {
		if !used[id] {
			delete(t.spent, id)
		}
	}
	return terms
}

// Recompute re-reads the spend (after startup or re-pricing).
func (t *Tracker) Recompute() {
	d := t.keys()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.spent = map[int64]*spell{}
	t.load(&d, t.now())
}

// Observe adds a finished request's cost to its key.
func (t *Tracker) Observe(ts time.Time, fp string, cost float64) {
	if cost <= 0 {
		return
	}
	d := t.keys()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.load(&d, t.now())
	for _, s := range t.spent {
		if !ts.Before(s.from) && ts.Before(s.to) {
			s.by[fp] += cost
		}
	}
}

// Budgets reports every budget, in order.
func (t *Tracker) Budgets(now time.Time) []Status { return t.budgets(t.keys(), now) }

func (t *Tracker) budgets(d keystore.Data, now time.Time) []Status {
	t.mu.Lock()
	terms := t.load(&d, now)
	spent := make([]float64, len(terms))
	for i, p := range terms {
		spent[i] = p.base
		for fp, v := range t.spent[p.since.UnixMilli()].by {
			if d.BudgetOf(fp) == d.Budgets[i].ID {
				spent[i] += v
			}
		}
	}
	t.mu.Unlock()

	var out []Status
	for i, b := range d.Budgets {
		p := terms[i]
		s := Status{ID: b.ID, Name: b.Name, Kind: "monthly", Keys: []string{}, SpentUSD: spent[i],
			From: p.from, To: p.to, Month: t.cal.Label(p.from, report.Month)}
		for _, k := range d.Keys {
			if k.Budget == b.ID {
				s.Keys = append(s.Keys, k.ID)
			}
		}
		var amount float64
		if b.MonthlyUSD != nil {
			amount = *b.MonthlyUSD
			rem := max(0, amount-s.SpentUSD)
			s.LimitUSD, s.RemainingUSD = &amount, &rem
		}
		if c := b.Credit; c != nil {
			s.Kind = "credit"
			s.Month = p.from.In(t.cal.Loc).Format("Jan 2") + " – " + p.to.In(t.cal.Loc).Format("Jan 2")
			s.Credit = &Credit{Expires: p.to, Account: c.Account, AccountName: c.Account, ReserveUSD: amount * reserve}
			if c.LeftUSD != nil {
				s.Credit.LeftUSD, s.Credit.LeftAt = c.LeftUSD, &c.LeftAt
			}
			if sub := d.Sub(c.Account); sub != nil {
				s.Credit.AccountName = sub.Name
			}
			s.Why = t.renewal(c, p, s.Credit.AccountName, now)
		}
		s.updateUsage()
		out = append(out, s)
	}
	return out
}

// renewal says why the credit of a new month can't be counted on, or "". Nothing reports
// that it arrived, and without it the account's own money would pay.
func (t *Tracker) renewal(c *keystore.Credit, p term, account string, now time.Time) string {
	switch {
	case !p.renewed || !p.since.Equal(p.from): // entered by hand
		return ""
	case c.Account == "":
		return "it expired. Enter the new one in the dashboard"
	case t.Plan != nil && t.Plan(c.Account) != c.Plan:
		return account + "'s plan changed, so check the new credit"
	case now.Before(p.from.Add(renewalWait)):
		return "waiting for the new monthly credit"
	}
	return ""
}

// Status is the budget a key draws on, given its fingerprint.
func (t *Tracker) Status(fp string, now time.Time) Status {
	d := t.keys()
	id := d.BudgetOf(fp)
	for _, s := range t.budgets(d, now) {
		if s.ID == id {
			return s
		}
	}
	return Status{}
}
