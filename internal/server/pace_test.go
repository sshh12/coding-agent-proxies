package server

import (
	"math"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/limits"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

func TestWeeklyRate(t *testing.T) {
	now := time.Now()
	from := now.Add(-48 * time.Hour)
	at := func(hours int) time.Time { return now.Add(-time.Duration(hours) * time.Hour) }
	p := []limitPoint{{at(6), 20}, {at(4), 50}, {at(2), 62}, {at(1), 68}, {now, 70}}
	// 60% of 2, 30% of 4 and 10% of 5 points per hour.
	got := weeklyRate(p, from, now, 70)
	if math.Abs(got-2.9) > 1e-8 {
		t.Fatal(got)
	}
	if weeklyRate(p, from, now, 49) != 0 || weeklyRate(p[4:], from, now, 70) != 0 {
		t.Fatal("negative or insufficient data")
	}
	if weeklyRate(p, from, now, 68) >= got {
		t.Fatal("didn't respond to slowing down")
	}
	projected, run := forecast(now, now.Add(4*time.Hour), 90, 100, 5)
	if *projected != 110 || !run.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("%v %v", projected, run)
	}
	if _, run := forecast(now, now.Add(time.Hour), 90, 100, 5); run != nil {
		t.Error("would reset first")
	}
}

func TestRecentBudgetPace(t *testing.T) {
	e := setupAuto(t)
	d := e.srv.keys.Data()
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	limit := 100.0
	st := limits.Status{ID: d.Budgets[0].ID, From: now.Add(-10 * 24 * time.Hour), To: now.Add(48 * time.Hour), LimitUSD: &limit, SpentUSD: 80}
	var rows []store.Record
	for i, minutes := range []int{10, 19, 22, 70, 180} {
		rows = append(rows, store.Record{TS: now.Add(-time.Duration(minutes) * time.Minute), CostUSD: 5, SessionID: []string{"a", "b", "b", "c", "d"}[i], Managed: true, KeyFP: keystore.Fingerprint(antKey)})
	}
	view := func() budgetView { return e.srv.budgetViews(&d, []limits.Status{st}, rows, now)[0] }
	v := view()
	if v.Pace.PerHour != 10 || v.Pace.Sessions != 2 || v.RunsOut == nil || !v.RunsOut.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("%+v", v)
	}
	st.Credit = &limits.Credit{ReserveUSD: 5}
	if v = view(); v.RunsOut == nil || !v.RunsOut.Equal(now.Add(90*time.Minute)) {
		t.Fatal(v)
	}
	st.Blocked = true
	if v = view(); v.RunsOut != nil || v.Projected != nil {
		t.Fatal(v)
	}
}
