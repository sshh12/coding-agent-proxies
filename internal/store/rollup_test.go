package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Rollup must always give the same totals as adding up every request.
func TestRollup(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "usage.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if rows, err := db.Rollup(ctx, Filter{}); err != nil || len(rows) != 0 {
		t.Fatal("empty:", rows, err)
	}
	start := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	add := func(n int, from time.Time) {
		t.Helper()
		var rows []Record
		for i := range n {
			rows = append(rows, Record{TS: from.Add(time.Duration(i) * 7 * time.Minute), Provider: "anthropic", Model: []string{"a", "b"}[i%2], KeyFP: []string{"k1", "k2"}[i/3%2], Managed: i%5 != 0, OutputTokens: int64(i + 1), CostUSD: float64(i), Priced: i%4 != 0})
		}
		if err := db.Insert(ctx, append(rows, Record{TS: from, Model: ""})...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, f Filter) {
		t.Helper()
		all, err := db.Usage(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		rolled, err := db.Rollup(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var a, b struct {
			n, out, unpriced int64
			cost             float64
		}
		for _, r := range all {
			a.n, a.out, a.cost = a.n+1, a.out+r.OutputTokens, a.cost+r.CostUSD
			if !r.Priced {
				a.unpriced++
			}
		}
		for _, r := range rolled {
			b.n, b.out, b.cost, b.unpriced = b.n+r.N, b.out+r.OutputTokens, b.cost+r.CostUSD, b.unpriced+r.NUnpriced
		}
		if a != b || a.n == 0 {
			t.Errorf("%s: %+v, want %+v", what, b, a)
		}
	}
	add(500, start) // more than two days
	from := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	checks := func(when string) {
		t.Helper()
		check(when+", all", Filter{})
		check(when+", range", Filter{From: from, To: from.Add(24 * time.Hour)})
		check(when+", key", Filter{From: from, KeyFP: "k2", ManagedOnly: true})
	}
	checks("first")
	add(40, from) // into a day that was added up before
	add(10, from.AddDate(0, 0, 9))
	checks("after more")
	if n, err := db.Reprice(ctx, false, func(r *Record) { r.SetPrice(float64(r.OutputTokens)*2, true, "") }); err != nil || n == 0 {
		t.Fatal(n, err)
	}
	checks("after new prices")

	// An answer that crosses midnight keeps its first time in the logs.
	night := time.Date(2026, 12, 20, 23, 59, 50, 0, time.UTC)
	total := func() (n int64) {
		rows, err := db.Rollup(ctx, Filter{From: night.Add(-time.Hour), History: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			n += r.OutputTokens
		}
		return n
	}
	for i, out := range []int64{3, 5000} {
		r := Record{TS: night.Add(time.Duration(i) * 20 * time.Second), Provider: "anthropic", Model: "a", ResponseID: "msg_1", OutputTokens: out}
		if err := db.AddHistory(ctx, LogFile{Path: "x"}, []Record{r}); err != nil {
			t.Fatal(err)
		}
		if n := total(); n != out {
			t.Errorf("across midnight: %d, want %d", n, out)
		}
	}
}
