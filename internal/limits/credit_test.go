package limits

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/report"
)

func TestCredit(t *testing.T) {
	fp := keystore.Fingerprint
	usd := func(v float64) *float64 { return &v }
	expires := time.Date(2027, 1, 16, 19, 15, 0, 0, time.UTC)
	entered := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)
	d := keystore.Data{
		Budgets: []keystore.Budget{{ID: "main", Name: "Main", MonthlyUSD: usd(100)}, {ID: "ultra", Name: "Ultra", MonthlyUSD: usd(200),
			Credit: &keystore.Credit{Expires: expires, LeftUSD: usd(126), LeftAt: entered, Account: "claude", Plan: "Max 20x"}}},
		Keys:          []keystore.Key{{ID: "a", Provider: keystore.Anthropic, Secret: "a", Budget: "main"}, {ID: "b", Provider: keystore.Anthropic, Secret: "b", Budget: "ultra"}},
		Subscriptions: []keystore.Subscription{{ID: "claude", Name: "My Claude"}},
	}
	type row struct {
		ts  time.Time
		fp  string
		usd float64
	}
	rows := []row{{entered.Add(-time.Hour), fp("b"), 9}, {entered.Add(-time.Hour), fp("a"), 7}, {entered.Add(time.Hour), fp("b"), 6}}
	tr := New(report.Calendar{Loc: time.UTC, FiscalStart: time.February}, func() keystore.Data { return d }, func(_ context.Context, from, to time.Time) (map[string]float64, error) {
		out := map[string]float64{}
		for _, r := range rows {
			if !r.ts.Before(from) && r.ts.Before(to) {
				out[r.fp] += r.usd
			}
		}
		return out, nil
	})
	now, on := entered.Add(2*time.Hour), "Max 20x"
	tr.now = func() time.Time { return now }
	tr.Plan = func(string) string { return on }
	see := func() Status { return tr.Status(fp("b"), now) }

	// 74 were gone when it was entered; what ran here before that is part of them.
	s := see()
	if s.Kind != "credit" || s.SpentUSD != 80 || *s.RemainingUSD != 120 || s.Blocked || !s.To.Equal(expires) || s.Month != "Dec 16 – Jan 16" || s.Credit.AccountName != "My Claude" {
		t.Fatalf("%+v %+v", s, s.Credit)
	}
	if s.Problem(keystore.Anthropic, false) != "" || s.Problem(keystore.Anthropic, true) != "the Ultra credit doesn't cover interactive sessions" {
		t.Errorf("%q %q", s.Problem(keystore.Anthropic, false), s.Problem(keystore.Anthropic, true))
	}
	if m := tr.Status(fp("a"), now); m.SpentUSD != 7 || m.Problem(keystore.Anthropic, true) != "" {
		t.Errorf("the other budget: %+v", m)
	}
	tr.Observe(now, fp("b"), 117.9)
	if s = see(); s.Blocked {
		t.Errorf("%+v", s)
	}
	tr.Observe(now, fp("b"), 0.2) // the last $2 stay unused
	if s = see(); !s.Blocked || s.Problem(keystore.Anthropic, false) != "the Ultra credit is used up" || tr.Status(fp("a"), now).SpentUSD != 7 {
		t.Errorf("%+v", s)
	}
	if preview := s.WithBalance(usd(12)); preview.Blocked || *preview.SpendableUSD() != 10 || !see().Blocked {
		t.Errorf("credit preview %+v", preview)
	}
	if preview := s.WithBalance(usd(2)); !preview.Blocked || *preview.SpendableUSD() != 0 {
		t.Errorf("preview ignored reserve: %+v", preview)
	}
	// A new calendar month changes nothing for it.
	now = time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	rows = append(rows, row{entered.Add(3 * time.Hour), fp("b"), 100})
	if s = see(); s.SpentUSD < 180 || tr.Status(fp("a"), now).SpentUSD != 0 {
		t.Errorf("%+v", s)
	}
	// The next grant: wait until it is there, and only count on it while the plan is the same.
	now = expires.Add(time.Hour)
	if s = see(); s.SpentUSD != 0 || !s.Blocked || s.Why != "waiting for the new monthly credit" || !s.To.Equal(time.Date(2027, 2, 16, 19, 15, 0, 0, time.UTC)) {
		t.Errorf("%+v", s)
	}
	now = expires.Add(7 * time.Hour)
	if s = see(); s.Blocked {
		t.Errorf("%+v", s)
	}
	for _, p := range []string{"Pro", ""} {
		if on = p; see().Why != "My Claude's plan changed, so check the new credit" {
			t.Errorf("plan %q: %+v", p, see())
		}
	}
	d.Budgets[1].Credit = &keystore.Credit{Expires: expires, LeftUSD: usd(126), LeftAt: entered}
	if s = see(); !s.Blocked || !strings.Contains(s.Why, "expired") {
		t.Errorf("without a subscription: %+v", s)
	}
	if preview := s.WithBalance(usd(200)); !preview.Blocked || preview.Why != s.Why {
		t.Errorf("preview renewed expired credit: %+v", preview)
	}
	c := keystore.Credit{Expires: time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)}
	if from, to, n := c.Period(time.Date(2027, 2, 10, 0, 0, 0, 0, time.UTC)); n != 1 || from.Day() != 31 || to.Month() != time.February || to.Day() != 28 {
		t.Errorf("%v %v %v", from, to, n)
	}
}
