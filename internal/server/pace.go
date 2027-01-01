package server

import (
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/store"
)

// Rates are in percentage points or dollars per hour. The measured rate already
// includes concurrency. Session counts describe the load rather than multiplying it.
type pace struct {
	PerHour  float64 `json:"per_hour"`
	Sessions int     `json:"sessions"`
	Method   string  `json:"method"`
}

type activeSessions map[string]bool

func (a activeSessions) add(r *store.Record, now time.Time) {
	last := r.LastTS
	if last.IsZero() {
		last = r.TS
	}
	if r.SessionID != "" && !last.After(now) && last.After(now.Add(-30*time.Minute)) {
		a[r.SessionID] = true
	}
}

// Weight the latest hour most heavily but damp short bursts and rounded
// provider percentages. Use raw observations before the chart samples them.
func weeklyRate(points []limitPoint, from, now time.Time, used float64) float64 {
	if len(points) == 0 || used <= 0 {
		return 0
	}
	rate := 0.0
	for _, span := range []struct {
		hours  int
		weight float64
	}{{1, .6}, {2, .3}, {4, .1}} {
		since := now.Add(-time.Duration(span.hours) * time.Hour)
		base := 0.0
		if since.Before(from) {
			since = from
		}
		if points[0].T.After(since) && points[0].T.Sub(from) > 15*time.Minute {
			// No coverage before apx's first reading. Don't turn the previous
			// days' consumption into a burst in the last hour.
			since, base = points[0].T, points[0].Used
		}
		for _, p := range points {
			if p.T.After(since) {
				break
			}
			base = p.Used
		}
		if now.Sub(since) >= 30*time.Minute {
			rate += span.weight * max(0, used-base) / now.Sub(since).Hours()
		}
	}
	return rate
}

func forecast(now, end time.Time, used, limit, rate float64) (projected *float64, runsOut *time.Time) {
	if rate <= 0 || !now.Before(end) {
		return nil, nil
	}
	projected = ptr(used + rate*end.Sub(now).Hours())
	if limit > used && *projected > limit {
		runsOut = ptr(now.Add(time.Duration((limit - used) / rate * float64(time.Hour))))
	}
	return
}
