package report

import (
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/store"
)

var cal = Calendar{Loc: time.UTC, FiscalStart: time.February}

func d(y int, m time.Month, day int) time.Time { return time.Date(y, m, day, 12, 0, 0, 0, time.UTC) }

func TestFiscalQuarters(t *testing.T) {
	cases := []struct {
		t     time.Time
		start time.Time
		q     int
		label string
	}{
		{d(2026, 2, 1), d(2026, 2, 1), 1, "Q1 · Feb 2026 – Apr 2026"},
		{d(2026, 4, 30), d(2026, 2, 1), 1, ""},
		{d(2026, 5, 15), d(2026, 5, 1), 2, "Q2 · May 2026 – Jul 2026"},
		{d(2026, 10, 31), d(2026, 8, 1), 3, ""},
		{d(2026, 11, 25), d(2026, 11, 1), 4, "Q4 · Nov 2026 – Jan 2027"},
		{d(2027, 1, 20), d(2026, 11, 1), 4, ""},
	}
	for _, c := range cases {
		s := cal.Start(c.t, Quarter)
		want := time.Date(c.start.Year(), c.start.Month(), 1, 0, 0, 0, 0, time.UTC)
		if !s.Equal(want) {
			t.Errorf("%v: start %v want %v", c.t, s, want)
		}
		if q := cal.QuarterNumber(c.t); q != c.q {
			t.Errorf("%v: Q%d want Q%d", c.t, q, c.q)
		}
		if c.label != "" && cal.Label(s, Quarter) != c.label {
			t.Errorf("label %q want %q", cal.Label(s, Quarter), c.label)
		}
	}
}

func TestCalendarQuartersStartJanuary(t *testing.T) {
	c := Calendar{Loc: time.UTC, FiscalStart: time.January}
	if q := c.QuarterNumber(d(2026, 3, 31)); q != 1 {
		t.Fatalf("Q%d", q)
	}
}

func TestDefaultCalendar(t *testing.T) {
	for env, want := range map[string]time.Month{"": time.January, "2": time.February, "13": time.January, "x": time.January} {
		t.Setenv("CAP_FISCAL_START_MONTH", env)
		if got := DefaultCalendar().FiscalStart; got != want {
			t.Errorf("CAP_FISCAL_START_MONTH=%q: %v, want %v", env, got, want)
		}
	}
}

func TestWeeksStartMonday(t *testing.T) {
	s := cal.Start(time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC), Week) // Sunday
	if s.Weekday() != time.Monday || s.Day() != 23 {
		t.Fatalf("got %v", s)
	}
}

func TestCalendarYearAndClippedBuckets(t *testing.T) {
	c := Calendar{Loc: time.UTC, FiscalStart: time.November}
	from, to := c.Range(Year, 2, d(2025, 1, 8))
	if !from.Equal(d(2024, 1, 1).Add(-12*time.Hour)) || !to.Equal(d(2026, 1, 1).Add(-12*time.Hour)) {
		t.Fatalf("calendar years %v to %v", from, to)
	}
	years := Series([]store.Record{{TS: d(2024, 2, 29)}}, c, Year, "", from, to)
	if len(years) != 2 || years[0].Total.Requests != 1 || years[1].Key != "2025" || years[1].Label != "2025" {
		t.Fatalf("years %+v", years)
	}
	from, to = c.Start(d(2025, 1, 8), Year), c.Start(d(2025, 1, 9), Day)
	rows := []store.Record{{TS: from.Add(-time.Minute)}, {TS: from}, {TS: to.Add(-time.Minute)}, {TS: to}}
	for _, period := range []Period{Week, Quarter} {
		b := Series(rows, c, period, "", from, to)
		if !b[0].Start.Equal(from) || !b[len(b)-1].End.Equal(to) {
			t.Fatalf("%s boundaries %+v", period, b)
		}
		var requests int64
		for _, bucket := range b {
			requests += bucket.Total.Requests
		}
		if requests != 2 {
			t.Fatalf("%s included usage outside the date range", period)
		}
	}
}

func TestRangeAndSeries(t *testing.T) {
	now := d(2026, 11, 25)
	from, to := cal.Range(Quarter, 4, now)
	if !from.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) || !to.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("range %v - %v", from, to)
	}
	rows := []store.Record{
		{TS: d(2026, 3, 1), Model: "a", CostUSD: 1, Priced: true, KeyLabel: "k1", Managed: true},
		{TS: d(2026, 11, 2), Model: "b", CostUSD: 2, Priced: true, KeyLabel: "k1", Managed: true},
		{TS: d(2026, 11, 3), Model: "b", CostUSD: 3, Priced: false, KeyFP: "abcd"},
	}
	ser := Series(rows, cal, Quarter, "model", from, to)
	if len(ser) != 4 {
		t.Fatalf("want 4 buckets, got %d", len(ser))
	}
	if ser[0].Total.CostUSD != 1 || ser[3].Total.CostUSD != 5 || ser[3].By["b"].Requests != 2 || ser[3].Total.Unpriced != 1 {
		t.Fatalf("series %+v", ser)
	}
	g := Breakdown(rows, "key")
	if g[0].Name != "external #abcd" || g[1].Name != "k1" || g[1].CostUSD != 3 {
		t.Fatalf("breakdown %+v", g)
	}
	daily := Series(rows, cal, Day, "", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC))
	if len(daily) != 7 || daily[1].Total.Requests != 1 || daily[0].Total.Requests != 0 {
		t.Fatalf("daily %+v", daily)
	}
}
