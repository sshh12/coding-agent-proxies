package limits

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/report"
)

func TestTracker(t *testing.T) {
	cal := report.Calendar{Loc: time.UTC, FiscalStart: time.February}
	fp := keystore.Fingerprint
	usd := func(v float64) *float64 { return &v }
	d := keystore.Data{
		Budgets: []keystore.Budget{{ID: "main", Name: "Main"}, {ID: "side", Name: "Side", MonthlyUSD: usd(200)}},
		Keys: []keystore.Key{
			{ID: "ant", Provider: keystore.Anthropic, Secret: "ant", Budget: "main"},
			{ID: "oai", Provider: keystore.OpenAI, Secret: "oai", Budget: "main"},
			{ID: "new", Provider: keystore.OpenAI, Secret: "new", Budget: "side"},
		},
		Retired: []keystore.RetiredKey{{ID: "gone", FP: "gone", Budget: "side"}},
	}
	db := map[string]map[string]float64{"2026-11": {fp("ant"): 3, fp("oai"): 2, "gone": 50}}
	tr := New(cal, func() keystore.Data { return d }, func(_ context.Context, from, _ time.Time) (map[string]float64, error) {
		return db[from.Format("2006-01")], nil
	})
	nov := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return nov }

	s := tr.Status(fp("ant"), nov)
	if s.LimitUSD != nil || s.Blocked || s.SpentUSD != 5 || s.Month != "Nov 2026" || strings.Join(s.Keys, ",") != "ant,oai" {
		t.Fatalf("no limit: %+v", s)
	}
	d.Budgets[0].MonthlyUSD = usd(8)
	tr.Observe(nov, fp("oai"), 1.5)
	if s = tr.Status(fp("ant"), nov); s.SpentUSD != 6.5 || s.Blocked || !s.Warning || *s.RemainingUSD != 1.5 {
		t.Fatalf("two keys share a budget: %+v", s)
	}
	tr.Observe(nov, fp("new"), 100)
	tr.Observe(nov, fp("ant"), 1.5)
	main, side := tr.Status(fp("oai"), nov), tr.Status(fp("new"), nov)
	if !main.Blocked || main.SpentUSD != 8 || side.Blocked || side.SpentUSD != 150 {
		t.Fatalf("budgets must not mix:\n%+v\n%+v", main, side)
	}
	if msg := Refusal([]Status{main, side}, keystore.Anthropic, true); !strings.Contains(msg, "Main, $8.00 of $8.00 spent; Side, $150.00 of $200.00 spent in Nov 2026") {
		t.Fatal(msg)
	}
	d.Budgets[0].MonthlyUSD = usd(10) // applies at once
	if tr.Status(fp("ant"), nov).Blocked {
		t.Fatal("a raised budget should unblock")
	}
	d.Keys[1].Budget = "side" // moving a key moves what it spent this month
	if a, b := tr.Status(fp("ant"), nov), tr.Status(fp("new"), nov); a.SpentUSD != 4.5 || b.SpentUSD != 153.5 {
		t.Fatalf("moved key: %v %v", a.SpentUSD, b.SpentUSD)
	}
	// a new month starts from that month's spend
	dec := time.Date(2026, 12, 1, 0, 0, 1, 0, time.UTC)
	if s = tr.Status(fp("ant"), dec); s.SpentUSD != 0 || s.Blocked || s.Month != "Dec 2026" {
		t.Fatalf("new month: %+v", s)
	}
	d.Budgets[0].MonthlyUSD = usd(0) // $0 stops everything
	if !tr.Status(fp("ant"), dec).Blocked {
		t.Fatal("a $0 budget should block")
	}
}
