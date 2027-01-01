package store

import (
	"context"
	"strings"
	"time"
)

// Usage that didn't go through the proxy, read from the conversation logs of the CLIs (see
// package history). It is kept apart from requests: those are what the proxy did itself.
const historySchema = `
CREATE TABLE IF NOT EXISTS history (
  response_id TEXT PRIMARY KEY, ts INTEGER NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL,
  client TEXT NOT NULL, project TEXT NOT NULL, session_id TEXT NOT NULL, model TEXT NOT NULL,
  input_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL,
  cache_write_5m_tokens INTEGER NOT NULL, cache_write_1h_tokens INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, web_search_requests INTEGER NOT NULL,
  service_tier TEXT NOT NULL, speed TEXT NOT NULL, inference_geo TEXT NOT NULL,
  value_usd REAL NOT NULL, priced INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_project_history ON history(provider, session_id, account, ts) WHERE model != '' AND model != 'codex-auto-review';

CREATE INDEX IF NOT EXISTS idx_history_ts ON history(ts);
CREATE TABLE IF NOT EXISTS history_files (path TEXT PRIMARY KEY, pos INTEGER NOT NULL, mark TEXT NOT NULL, project TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS limit_readings (
  account TEXT NOT NULL, win TEXT NOT NULL, ts INTEGER NOT NULL, resets INTEGER NOT NULL, used REAL NOT NULL,
  PRIMARY KEY (account, win, ts)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_requests_response ON requests(response_id) WHERE response_id != '';
`

const historyCols = "response_id, ts, provider, account, client, project, session_id, model, input_tokens, cache_read_tokens, " +
	"cache_write_5m_tokens, cache_write_1h_tokens, output_tokens, reasoning_tokens, web_search_requests, " +
	"service_tier, speed, inference_geo, value_usd, priced"

// PlanRequests counts local activity in a provider's window. Its start can cut
// through a 15-minute rollup, so use the original timestamps from both sources.
func (d *DB) PlanRequests(ctx context.Context, account string, from, to time.Time) (int64, error) {
	const used = `account = ?1 AND ts >= ?2 AND ts < ?3 AND model != ''
		AND NOT (provider = 'openai' AND model = ?5)
		AND input_tokens + cache_read_tokens + cache_write_5m_tokens + cache_write_1h_tokens + output_tokens > 0`
	var n int64
	err := d.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM requests WHERE `+used+` AND managed = 0 AND billing = ?4) +
		(SELECT COUNT(*) FROM history WHERE `+used+`)`,
		account, from.UnixMilli(), to.UnixMilli(), BillingIncluded, CodexAutoReview).Scan(&n)
	return n, err
}

// LimitReading is how much of a plan's limit was used at some time, in percent.
type LimitReading struct {
	TS, Resets time.Time
	Used       float64
}

func (d *DB) AddLimitReading(ctx context.Context, account, window string, r LimitReading) error {
	_, err := d.db.ExecContext(ctx, "INSERT OR REPLACE INTO limit_readings (account, win, ts, resets, used) VALUES (?,?,?,?,?)",
		account, window, r.TS.UnixMilli(), r.Resets.UnixMilli(), r.Used)
	return err
}

// LimitReadings lists what was recorded since a time, oldest first.
func (d *DB) LimitReadings(ctx context.Context, account, window string, since time.Time) ([]LimitReading, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT ts, resets, used FROM limit_readings WHERE account = ? AND win = ? AND ts >= ? ORDER BY ts", account, window, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LimitReading
	for rows.Next() {
		var ts, resets int64
		var r LimitReading
		if err := rows.Scan(&ts, &resets, &r.Used); err != nil {
			return nil, err
		}
		r.TS, r.Resets = time.UnixMilli(ts), time.UnixMilli(resets)
		out = append(out, r)
	}
	return out, rows.Err()
}

// LogFile is how far a conversation log has been read.
type LogFile struct {
	Path    string
	Pos     int64
	Mark    string // hash of what is right before Pos, to notice a rewritten log
	Project string // launch folder of the main session
}

// LogFiles returns every conversation log read so far.
func (d *DB) LogFiles(ctx context.Context) (map[string]LogFile, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT path, pos, mark, project FROM history_files")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]LogFile{}
	for rows.Next() {
		var f LogFile
		if err := rows.Scan(&f.Path, &f.Pos, &f.Mark, &f.Project); err != nil {
			return nil, err
		}
		out[f.Path] = f
	}
	return out, rows.Err()
}

// AddHistory stores answers found in a conversation log, and how far it has been read.
// Answers the proxy recorded itself are left out. The same answer can be in a log several
// times (once per part of it) and in several logs (a copied or forked conversation): it
// counts once, with its last token counts.
func (d *DB) AddHistory(ctx context.Context, f LogFile, rows []Record) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if len(rows) > 0 {
		n := strings.Count(historyCols, ",") + 1
		stmt, err := tx.PrepareContext(ctx, "INSERT INTO history ("+historyCols+") SELECT "+strings.TrimSuffix(strings.Repeat("?,", n), ",")+
			` WHERE NOT EXISTS (SELECT 1 FROM requests WHERE response_id = ? AND response_id != '')
			ON CONFLICT(response_id) DO UPDATE SET output_tokens = excluded.output_tokens, reasoning_tokens = excluded.reasoning_tokens,
			web_search_requests = excluded.web_search_requests, value_usd = excluded.value_usd WHERE excluded.output_tokens > history.output_tokens`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := range rows {
			r := &rows[i]
			if _, err := stmt.ExecContext(ctx, r.ResponseID, r.TS.UnixMilli(), r.Provider, r.Account, r.Client, r.Project, r.SessionID, r.Model,
				r.InputTokens, r.CacheReadTokens, r.CacheWrite5mTokens, r.CacheWrite1hTokens, r.OutputTokens, r.ReasoningTokens, r.WebSearchRequests,
				r.ServiceTier, r.Speed, r.InferenceGeo, r.ValueUSD, b2i(r.Priced), r.ResponseID); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO history_files (path, pos, mark, project) VALUES (?,?,?,?) ON CONFLICT(path) DO UPDATE SET pos = excluded.pos, mark = excluded.mark, project = excluded.project",
		f.Path, f.Pos, f.Mark, f.Project); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.rollups.changed(rows...)
	return nil
}

// DropDoubles removes answers from the logs that the proxy recorded too, for when the log
// was read first. It looks at the requests after the given row id and returns the newest.
func (d *DB) DropDoubles(ctx context.Context, after int64) (int64, error) {
	var last int64
	if err := d.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM requests").Scan(&last); err != nil || last <= after {
		return after, err
	}
	res, err := d.db.ExecContext(ctx, "DELETE FROM history WHERE response_id IN (SELECT response_id FROM requests WHERE id > ? AND id <= ? AND response_id != '')", after, last)
	if err != nil {
		return after, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		d.Forget()
	}
	return last, nil
}

// RepriceHistory recomputes what usage from the logs is worth.
func (d *DB) RepriceHistory(ctx context.Context, onlyUnpriced bool, price func(*Record)) (int, error) {
	q := "SELECT response_id, provider, model, input_tokens, cache_read_tokens, cache_write_5m_tokens, cache_write_1h_tokens, output_tokens, " +
		"web_search_requests, service_tier, speed, inference_geo, value_usd, priced FROM history"
	if onlyUnpriced {
		q += " WHERE priced = 0"
	}
	rows, err := d.db.QueryContext(ctx, q)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var changed []Record
	for rows.Next() {
		r := Record{Billing: BillingPlan}
		var priced int
		if err := rows.Scan(&r.ResponseID, &r.Provider, &r.Model, &r.InputTokens, &r.CacheReadTokens, &r.CacheWrite5mTokens, &r.CacheWrite1hTokens, &r.OutputTokens,
			&r.WebSearchRequests, &r.ServiceTier, &r.Speed, &r.InferenceGeo, &r.ValueUSD, &priced); err != nil {
			return 0, err
		}
		before := r.ValueUSD
		price(&r)
		if r.ValueUSD != before || b2i(r.Priced) != priced {
			changed = append(changed, r)
		}
	}
	if err := rows.Err(); err != nil || len(changed) == 0 {
		return 0, err
	}
	rows.Close()
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for i := range changed {
		r := &changed[i]
		if _, err := tx.ExecContext(ctx, "UPDATE history SET value_usd = ?, priced = ? WHERE response_id = ?", r.ValueUSD, b2i(r.Priced), r.ResponseID); err != nil {
			return 0, err
		}
	}
	defer d.Forget()
	return len(changed), tx.Commit()
}
