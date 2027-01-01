package store

import (
	"context"
	"sync"
	"time"
)

// slice is how finely Rollup keeps time. Every time zone is a multiple of it away from UTC,
// so days, weeks and months never cut one in two.
const slice = 15 * time.Minute

const dayMS = 24 * 60 * 60 * 1000

// rollups remembers added-up days (in UTC), so that only the ones with new usage are read
// again: there can be hundreds of thousands of requests in a quarter.
type rollups struct {
	mu     sync.Mutex // held while reading, so that several callers don't do the same work
	days   map[int64]rolledDay
	markMu sync.Mutex
	marks  map[int64]int64 // day -> how often it changed
	all    int64           // how often everything changed
}

type rolledDay struct {
	mark, all int64
	rows      []Record
}

func (r *rollups) changed(rows ...Record) {
	r.markMu.Lock()
	defer r.markMu.Unlock()
	if r.marks == nil {
		r.marks = map[int64]int64{}
	}
	for i := range rows {
		day := rows[i].TS.UnixMilli() / dayMS
		r.marks[day]++
		// An answer in a log keeps the time of its first part, which may be from before midnight.
		if before := rows[i].TS.Add(-time.Hour).UnixMilli() / dayMS; before != day {
			r.marks[before]++
		}
	}
}

// Forget makes the next Rollup read everything again, after changes to many rows or by
// another program.
func (d *DB) Forget() {
	d.rollups.markMu.Lock()
	defer d.rollups.markMu.Unlock()
	d.rollups.all++
}

func (r *rollups) now(day int64) rolledDay {
	r.markMu.Lock()
	defer r.markMu.Unlock()
	return rolledDay{mark: r.marks[day], all: r.all}
}

// Rollup is Usage for reports: rows that only differ in time are added up, within 15
// minutes. N says how many requests a row stands for. History adds usage from the logs.
func (d *DB) Rollup(ctx context.Context, f Filter) ([]Record, error) {
	var lo, hi int64
	err := d.db.QueryRowContext(ctx, `SELECT MIN(a), MAX(b) FROM (SELECT MIN(ts) a, MAX(ts) b FROM requests UNION ALL SELECT MIN(ts), MAX(ts) FROM history)`).Scan(&nullInt{&lo}, &nullInt{&hi})
	if err != nil {
		return nil, err
	}
	first, last := lo/dayMS, hi/dayMS
	if !f.From.IsZero() {
		first = max(first, f.From.UnixMilli()/dayMS)
	}
	if !f.To.IsZero() {
		last = min(last, (f.To.UnixMilli()-1)/dayMS)
	}
	r := &d.rollups
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.days == nil {
		r.days = map[int64]rolledDay{}
	}
	for day := first; day <= last; day++ {
		end := day // the last of a run of days that have to be read
		for ; end <= last; end++ {
			if have, ok := r.days[end]; ok {
				if now := r.now(end); have.mark == now.mark && have.all == now.all {
					break
				}
			}
		}
		if end == day {
			continue
		}
		fresh := map[int64]rolledDay{}
		for i := day; i < end; i++ {
			fresh[i] = r.now(i)
		}
		rows, err := d.rollup(ctx, day*dayMS, end*dayMS)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			i := row.TS.UnixMilli() / dayMS
			x := fresh[i]
			x.rows = append(x.rows, row)
			fresh[i] = x
		}
		for i, x := range fresh {
			r.days[i] = x
		}
		day = end
	}
	var out []Record
	for day := first; day <= last; day++ {
		for _, row := range r.days[day].rows {
			if !f.From.IsZero() && row.TS.Before(f.From) || !f.To.IsZero() && !row.TS.Before(f.To) ||
				f.ManagedOnly && !row.Managed || !f.History && row.Billing == BillingPlan ||
				f.Provider != "" && row.Provider != f.Provider || f.KeyID != "" && row.KeyID != f.KeyID || f.KeyFP != "" && row.KeyFP != f.KeyFP {
				continue
			}
			out = append(out, row)
		}
	}
	return out, nil
}

type nullInt struct{ v *int64 }

func (n *nullInt) Scan(src any) error {
	*n.v, _ = src.(int64) // NULL = 0
	return nil
}

// rollup adds up [from, to), in milliseconds.
func (d *DB) rollup(ctx context.Context, from, to int64) ([]Record, error) {
	const (
		tokens = "SUM(input_tokens), SUM(cache_read_tokens), SUM(cache_write_5m_tokens), SUM(cache_write_1h_tokens), SUM(output_tokens), SUM(reasoning_tokens), SUM(web_search_requests)"
		used   = "model != '' AND (input_tokens+cache_read_tokens+cache_write_5m_tokens+cache_write_1h_tokens+output_tokens) > 0 AND ts >= ? AND ts < ?"
	)
	ms := slice.Milliseconds()
	projects, err := d.projectRoots(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := d.db.QueryContext(ctx, `SELECT MIN(ts) AS t, MAX(ts), provider, managed, key_id, MAX(key_label), key_fp, MAX(key_hint), client, project, model, billing, account, COALESCE(NULLIF(session_id,''),run_id) AS sid, cwd,
		COUNT(*), SUM(priced = 0), `+tokens+`, SUM(cost_usd), SUM(MAX(value_usd, cost_usd))
		FROM requests WHERE `+used+` GROUP BY ts / ?, provider, managed, key_id, key_fp, client, project, model, billing, account, sid, cwd
		UNION ALL SELECT MIN(ts), MAX(ts), provider, 0, '', '', '', '', client, project, model, '`+BillingPlan+`', account, session_id, '',
		COUNT(*), SUM(priced = 0), `+tokens+`, 0, SUM(value_usd)
		FROM history WHERE `+used+` GROUP BY ts / ?, provider, client, project, model, account, session_id ORDER BY t`, from, to, ms, from, to, ms)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var r Record
		var ts, last int64
		var managed int
		if err := rows.Scan(&ts, &last, &r.Provider, &managed, &r.KeyID, &r.KeyLabel, &r.KeyFP, &r.KeyHint, &r.Client, &r.Project, &r.Model, &r.Billing, &r.Account, &r.SessionID, &r.Cwd,
			&r.N, &r.NUnpriced, &r.InputTokens, &r.CacheReadTokens, &r.CacheWrite5mTokens, &r.CacheWrite1hTokens, &r.OutputTokens, &r.ReasoningTokens, &r.WebSearchRequests,
			&r.CostUSD, &r.ValueUSD); err != nil {
			return nil, err
		}
		r.TS, r.Managed = time.UnixMilli(ts), managed == 1
		r.LastTS = time.UnixMilli(last)
		if root := projects.name(r); root != "" {
			r.Project = root
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
