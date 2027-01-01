// Package store persists one row per proxied request in SQLite (pure Go driver).
// Writes are batched on a background goroutine so the proxy never waits on disk.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// Record is one proxied request.
type Record struct {
	ID       int64     `json:"id"`
	TS       time.Time `json:"ts"`
	Provider string    `json:"provider"`
	Managed  bool      `json:"managed"` // true when apx injected one of its keys

	KeyID         string `json:"key_id"`
	KeyLabel      string `json:"key_label"` // label at request time
	KeyFP         string `json:"key_fp"`    // fingerprint of the secret: the key's identity in stats
	KeyHint       string `json:"key_hint"`  // masked secret, e.g. sk-ant-…a1B2
	KeyName       string `json:"key_name"`  // display name, filled in by report.Name (not stored)
	PaidBy        string `json:"paid_by"`   // the same: what paid, e.g. "Included usage"
	Unit          string `json:"-"`         // the same: the subscription or API budget it belongs to
	Client        string `json:"client"`
	ClientVersion string `json:"client_version"`
	Project       string `json:"project"`
	Cwd           string `json:"cwd"`
	SessionID     string `json:"session_id"`
	RunID         string `json:"run_id"`

	Method   string `json:"method"`
	Path     string `json:"path"`
	Status   int    `json:"status"`
	Streamed bool   `json:"streamed"`

	Model             string `json:"model"`
	ResponseID        string `json:"response_id"`
	UpstreamRequestID string `json:"upstream_request_id"`

	InputTokens        int64 `json:"input_tokens"`
	CacheReadTokens    int64 `json:"cache_read_tokens"`
	CacheWrite5mTokens int64 `json:"cache_write_5m_tokens"`
	CacheWrite1hTokens int64 `json:"cache_write_1h_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	ReasoningTokens    int64 `json:"reasoning_tokens"`
	WebSearchRequests  int64 `json:"web_search_requests"`
	WebFetchRequests   int64 `json:"web_fetch_requests"`

	ServiceTier  string `json:"service_tier"`
	Speed        string `json:"speed"`
	InferenceGeo string `json:"inference_geo"`

	CostUSD   float64 `json:"cost_usd"`
	Priced    bool    `json:"priced"`
	ValueUSD  float64 `json:"value_usd"` // the same tokens at API list price (0 on rows older than this column)
	Billing   string  `json:"billing"`   // what paid: see the Billing* constants
	Account   string  `json:"account"`   // subscription id the session belongs to (apx claude / apx codex)
	PriceNote string  `json:"price_note"`

	DurationMS int64  `json:"duration_ms"`
	TTFBMS     int64  `json:"ttfb_ms"`
	Error      string `json:"error"`
	UsageRaw   string `json:"usage_raw,omitempty"`

	// Set by Rollup, where one Record stands for several requests.
	N         int64     `json:"-"` // 0 = just this one
	NUnpriced int64     `json:"-"`
	LastTS    time.Time `json:"-"` // newest request in a rollup, for recent session counts
}

// Billing values: who paid for a request.
const (
	BillingKey      = "key"      // an apx-managed API key (counts towards the monthly limit)
	BillingIncluded = "included" // a subscription's plan allowance: costs nothing extra
	BillingExtra    = "extra"    // a subscription's paid usage credits
	BillingPlan     = "plan"     // a plan, outside the proxy: its allowance or its usage credits, the logs don't say
	BillingExternal = ""         // passthrough with the caller's own key, or a row from before this column
)

const CodexAutoReview = "codex-auto-review"

// Auto-review safety checks are free with a ChatGPT login. This is a plan
// benefit, not a zero API rate. See https://help.openai.com/en/articles/11369540
func (r *Record) FreeAutoReview() bool {
	return !r.Managed && r.Provider == "openai" && r.Model == CodexAutoReview &&
		(r.Billing == BillingIncluded || r.Billing == BillingPlan || r.Billing == BillingExtra)
}

// SetPrice records a request's list price. Plan-included usage is worth that much but
// costs nothing, so it never shows up as spend.
func (r *Record) SetPrice(usd float64, ok bool, note string) {
	if r.FreeAutoReview() {
		// A similarly named API model is not a meaningful value for this check.
		usd, ok, note = 0, true, "Free with ChatGPT. Does not count toward plan limits."
	}
	r.ValueUSD, r.CostUSD, r.Priced, r.PriceNote = usd, usd, ok, note
	if r.Billing == BillingIncluded || r.Billing == BillingPlan {
		r.CostUSD = 0
	}
}

// Billable reports whether the row carries token usage.
func (r *Record) Billable() bool {
	return r.Model != "" && (r.InputTokens+r.CacheReadTokens+r.CacheWrite5mTokens+r.CacheWrite1hTokens+r.OutputTokens) > 0
}

const schema = `
CREATE TABLE IF NOT EXISTS requests (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  ts INTEGER NOT NULL,
  provider TEXT NOT NULL,
  managed INTEGER NOT NULL DEFAULT 0,
  key_id TEXT NOT NULL DEFAULT '', key_label TEXT NOT NULL DEFAULT '', key_fp TEXT NOT NULL DEFAULT '', key_hint TEXT NOT NULL DEFAULT '',
  client TEXT NOT NULL DEFAULT '', client_version TEXT NOT NULL DEFAULT '',
  project TEXT NOT NULL DEFAULT '', cwd TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', run_id TEXT NOT NULL DEFAULT '',
  method TEXT NOT NULL DEFAULT '', path TEXT NOT NULL DEFAULT '', status INTEGER NOT NULL DEFAULT 0, streamed INTEGER NOT NULL DEFAULT 0,
  model TEXT NOT NULL DEFAULT '', response_id TEXT NOT NULL DEFAULT '', upstream_request_id TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  cache_write_5m_tokens INTEGER NOT NULL DEFAULT 0, cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0, reasoning_tokens INTEGER NOT NULL DEFAULT 0,
  web_search_requests INTEGER NOT NULL DEFAULT 0, web_fetch_requests INTEGER NOT NULL DEFAULT 0,
  service_tier TEXT NOT NULL DEFAULT '', speed TEXT NOT NULL DEFAULT '', inference_geo TEXT NOT NULL DEFAULT '',
  cost_usd REAL NOT NULL DEFAULT 0, priced INTEGER NOT NULL DEFAULT 0, price_note TEXT NOT NULL DEFAULT '',
  duration_ms INTEGER NOT NULL DEFAULT 0, ttfb_ms INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '',
  usage_raw TEXT NOT NULL DEFAULT '',
  value_usd REAL NOT NULL DEFAULT 0, billing TEXT NOT NULL DEFAULT '', account TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_requests_ts ON requests(ts);
CREATE INDEX IF NOT EXISTS idx_requests_run ON requests(run_id) WHERE run_id != '';
`

// migrations add columns to databases created by earlier builds.
var migrations = []struct{ column, ddl string }{
	{"key_hint", "ALTER TABLE requests ADD COLUMN key_hint TEXT NOT NULL DEFAULT ''"},
	{"value_usd", "ALTER TABLE requests ADD COLUMN value_usd REAL NOT NULL DEFAULT 0"},
	{"billing", "ALTER TABLE requests ADD COLUMN billing TEXT NOT NULL DEFAULT ''"},
	{"account", "ALTER TABLE requests ADD COLUMN account TEXT NOT NULL DEFAULT ''"},
}

const postMigrate = `CREATE INDEX IF NOT EXISTS idx_project_requests ON requests(provider, cwd, account, ts) WHERE status BETWEEN 200 AND 299 AND account != '' AND model != '' AND model != 'codex-auto-review';
CREATE INDEX IF NOT EXISTS idx_requests_key ON requests(key_fp, ts);`

var columns = []string{
	"ts", "provider", "managed", "key_id", "key_label", "key_fp", "key_hint", "client", "client_version",
	"project", "cwd", "session_id", "run_id", "method", "path", "status", "streamed", "model", "response_id",
	"upstream_request_id", "input_tokens", "cache_read_tokens", "cache_write_5m_tokens", "cache_write_1h_tokens",
	"output_tokens", "reasoning_tokens", "web_search_requests", "web_fetch_requests", "service_tier", "speed",
	"inference_geo", "cost_usd", "priced", "price_note", "duration_ms", "ttfb_ms", "error", "usage_raw",
	"value_usd", "billing", "account",
}

func (r *Record) values() []any {
	return []any{
		r.TS.UnixMilli(), r.Provider, b2i(r.Managed), r.KeyID, r.KeyLabel, r.KeyFP, r.KeyHint, r.Client, r.ClientVersion,
		r.Project, r.Cwd, r.SessionID, r.RunID, r.Method, r.Path, r.Status, b2i(r.Streamed), r.Model, r.ResponseID,
		r.UpstreamRequestID, r.InputTokens, r.CacheReadTokens, r.CacheWrite5mTokens, r.CacheWrite1hTokens,
		r.OutputTokens, r.ReasoningTokens, r.WebSearchRequests, r.WebFetchRequests, r.ServiceTier, r.Speed,
		r.InferenceGeo, r.CostUSD, b2i(r.Priced), r.PriceNote, r.DurationMS, r.TTFBMS, r.Error, r.UsageRaw,
		r.ValueUSD, r.Billing, r.Account,
	}
}

func (r *Record) scanTargets(ts *int64, managed, streamed, priced *int) []any {
	return []any{
		&r.ID, ts, &r.Provider, managed, &r.KeyID, &r.KeyLabel, &r.KeyFP, &r.KeyHint, &r.Client, &r.ClientVersion,
		&r.Project, &r.Cwd, &r.SessionID, &r.RunID, &r.Method, &r.Path, &r.Status, streamed, &r.Model, &r.ResponseID,
		&r.UpstreamRequestID, &r.InputTokens, &r.CacheReadTokens, &r.CacheWrite5mTokens, &r.CacheWrite1hTokens,
		&r.OutputTokens, &r.ReasoningTokens, &r.WebSearchRequests, &r.WebFetchRequests, &r.ServiceTier, &r.Speed,
		&r.InferenceGeo, &r.CostUSD, priced, &r.PriceNote, &r.DurationMS, &r.TTFBMS, &r.Error, &r.UsageRaw,
		&r.ValueUSD, &r.Billing, &r.Account,
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

var selectCols = "id, " + strings.Join(columns, ", ")

type DB struct {
	db      *sql.DB
	ch      chan Record
	done    chan struct{}
	mu      sync.RWMutex
	closed  bool
	dropped atomic.Int64
	written atomic.Int64
	pending atomic.Int64 // enqueued, but not written yet
	rollups rollups
}

// KeyIDs lists the secrets used on configured keys since a time: fingerprint -> key id.
func (d *DB) KeyIDs(ctx context.Context, since time.Time) (map[string]string, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT DISTINCT key_fp, key_id FROM requests WHERE managed = 1 AND key_fp != '' AND ts >= ?", since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var fp, id string
		if err := rows.Scan(&fp, &id); err != nil {
			return nil, err
		}
		out[fp] = id
	}
	return out, rows.Err()
}

// Open opens (creating if needed) the database. readOnly skips the writer.
func Open(path string, readOnly bool) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)"
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	sdb.SetMaxOpenConns(4)
	if err := migrate(sdb); err != nil {
		sdb.Close()
		return nil, err
	}
	d := &DB{db: sdb, done: make(chan struct{})}
	if readOnly {
		close(d.done)
		d.closed = true
		return d, nil
	}
	d.ch = make(chan Record, 8192)
	go d.writer()
	return d, nil
}

// Enqueue never blocks the caller; if the queue is somehow full the row is
// dropped and counted.
func (d *DB) Enqueue(r Record) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	d.pending.Add(1)
	select {
	case d.ch <- r:
	default:
		d.pending.Add(-1)
		d.dropped.Add(1)
		log.Printf("store: queue full, dropped record for %s %s", r.Provider, r.Model)
	}
}

func (d *DB) Stats() (written, dropped int64) { return d.written.Load(), d.dropped.Load() }

func (d *DB) writer() {
	defer close(d.done)
	batch := make([]Record, 0, 128)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := d.Insert(context.Background(), batch...); err != nil {
			log.Printf("store: insert %d rows: %v", len(batch), err)
		} else {
			d.written.Add(int64(len(batch)))
		}
		d.pending.Add(-int64(len(batch)))
		batch = batch[:0]
	}
	for {
		select {
		case r, ok := <-d.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, r)
			if len(batch) >= cap(batch) {
				flush()
			}
		case <-tick.C:
			flush()
		}
	}
}

// Insert writes rows synchronously in one transaction.
func (d *DB) Insert(ctx context.Context, rows ...Record) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",")
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO requests ("+strings.Join(columns, ",")+") VALUES ("+ph+")")
	if err != nil {
		tx.Rollback()
		return err
	}
	defer stmt.Close()
	for i := range rows {
		if _, err := stmt.ExecContext(ctx, rows[i].values()...); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.rollups.changed(rows...)
	return nil
}

// Pending is how many rows are waiting to be written.
func (d *DB) Pending() int64 { return d.pending.Load() }

// Flush waits until everything enqueued so far is written.
func (d *DB) Flush(timeout time.Duration) {
	for end := time.Now().Add(timeout); d.pending.Load() > 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}

// Close drains the queue and closes the database.
func (d *DB) Close() error {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.ch)
	}
	d.mu.Unlock()
	<-d.done
	return d.db.Close()
}

func migrate(db *sql.DB) error {
	if _, err := db.Exec(schema + historySchema); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}
	have := map[string]bool{}
	rows, err := db.Query("SELECT name FROM pragma_table_info('requests')")
	if err != nil {
		return err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		have[n] = true
	}
	rows.Close()
	for _, m := range migrations {
		if !have[m.column] {
			// another program may be adding the same column right now
			if _, err := db.Exec(m.ddl); err != nil && !strings.Contains(err.Error(), "duplicate column") {
				return fmt.Errorf("migrate %s: %w", m.column, err)
			}
		}
	}
	_, err = db.Exec(postMigrate)
	return err
}

func scanRows(rows *sql.Rows) ([]Record, error) {
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var r Record
		var ts int64
		var managed, streamed, priced int
		if err := rows.Scan(r.scanTargets(&ts, &managed, &streamed, &priced)...); err != nil {
			return nil, err
		}
		r.TS = time.UnixMilli(ts)
		r.Managed, r.Streamed, r.Priced = managed == 1, streamed == 1, priced == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// Filter selects rows for reports.
type Filter struct {
	From, To    time.Time // [From, To)
	ManagedOnly bool
	Provider    string
	KeyID       string
	KeyFP       string
	RunID       string
	History     bool // Rollup only: also usage outside the proxy
}

func (f Filter) where() (string, []any) {
	q := "model != '' AND (input_tokens+cache_read_tokens+cache_write_5m_tokens+cache_write_1h_tokens+output_tokens) > 0"
	var args []any
	if !f.From.IsZero() {
		q += " AND ts >= ?"
		args = append(args, f.From.UnixMilli())
	}
	if !f.To.IsZero() {
		q += " AND ts < ?"
		args = append(args, f.To.UnixMilli())
	}
	if f.ManagedOnly {
		q += " AND managed = 1"
	}
	if f.Provider != "" {
		q += " AND provider = ?"
		args = append(args, f.Provider)
	}
	if f.KeyID != "" {
		q += " AND key_id = ?"
		args = append(args, f.KeyID)
	}
	if f.KeyFP != "" {
		q += " AND key_fp = ?"
		args = append(args, f.KeyFP)
	}
	if f.RunID != "" {
		q += " AND run_id = ?"
		args = append(args, f.RunID)
	}
	return q, args
}

// Usage returns billable rows matching the filter, oldest first. Rollup does the same faster
// when the single requests don't matter.
func (d *DB) Usage(ctx context.Context, f Filter) ([]Record, error) {
	where, args := f.where()
	rows, err := d.db.QueryContext(ctx, "SELECT "+selectCols+" FROM requests WHERE "+where+" ORDER BY ts", args...)
	if err != nil {
		return nil, err
	}
	return scanRows(rows)
}

// Recent returns the newest rows (all requests, billable or not).
func (d *DB) Recent(ctx context.Context, limit int, beforeID int64) ([]Record, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := "SELECT " + selectCols + " FROM requests"
	var args []any
	if beforeID > 0 {
		q += " WHERE id < ?"
		args = append(args, beforeID)
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := d.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanRows(rows)
}

type UnpricedModel struct {
	Provider string    `json:"provider"`
	Model    string    `json:"model"`
	Requests int64     `json:"requests"`
	Last     time.Time `json:"last"`
}

func (d *DB) Unpriced(ctx context.Context) ([]UnpricedModel, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT provider, model, COUNT(*), MAX(ts) FROM requests
		WHERE priced = 0 AND model != '' AND (input_tokens+cache_read_tokens+cache_write_5m_tokens+cache_write_1h_tokens+output_tokens) > 0
		GROUP BY provider, model ORDER BY 3 DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnpricedModel
	for rows.Next() {
		var u UnpricedModel
		var ts int64
		if err := rows.Scan(&u.Provider, &u.Model, &u.Requests, &ts); err != nil {
			return nil, err
		}
		u.Last = time.UnixMilli(ts)
		out = append(out, u)
	}
	return out, rows.Err()
}

// Reprice recomputes cost for billable rows (all, or only unpriced ones).
func (d *DB) Reprice(ctx context.Context, onlyUnpriced bool, price func(*Record)) (int, error) {
	q := "SELECT " + selectCols + " FROM requests WHERE model != ''"
	if onlyUnpriced {
		q += " AND priced = 0"
	}
	rows, err := d.db.QueryContext(ctx, q)
	if err != nil {
		return 0, err
	}
	recs, err := scanRows(rows)
	if err != nil {
		return 0, err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	stmt, err := tx.PrepareContext(ctx, "UPDATE requests SET cost_usd = ?, value_usd = ?, priced = ?, price_note = ? WHERE id = ?")
	if err != nil {
		tx.Rollback()
		return 0, err
	}
	defer stmt.Close()
	n := 0
	for i := range recs {
		r := &recs[i]
		if !r.Billable() {
			continue
		}
		before := *r
		price(r)
		if r.CostUSD == before.CostUSD && r.ValueUSD == before.ValueUSD && r.Priced == before.Priced && r.PriceNote == before.PriceNote {
			continue
		}
		if _, err := stmt.ExecContext(ctx, r.CostUSD, r.ValueUSD, b2i(r.Priced), r.PriceNote, r.ID); err != nil {
			tx.Rollback()
			return 0, err
		}
		n++
	}
	defer d.Forget()
	return n, tx.Commit()
}

// Count returns the total number of rows and the first timestamp.
func (d *DB) Count(ctx context.Context) (int64, time.Time, error) {
	var n int64
	var first sql.NullInt64
	err := d.db.QueryRowContext(ctx, "SELECT COUNT(*), MIN(ts) FROM requests").Scan(&n, &first)
	var t time.Time
	if first.Valid {
		t = time.UnixMilli(first.Int64)
	}
	return n, t, err
}

// KeyStat summarises one secret's usage.
type KeyStat struct {
	FP       string    `json:"fp"`
	Managed  bool      `json:"managed"`
	Label    string    `json:"label"` // most recent label seen
	Hint     string    `json:"hint"`
	Provider string    `json:"provider"`
	First    time.Time `json:"first_used"`
	Last     time.Time `json:"last_used"`
	Requests int64     `json:"requests"`
	CostUSD  float64   `json:"cost_usd"`
}

// KeyStats aggregates billable usage per secret since a time (zero = all time).
func (d *DB) KeyStats(ctx context.Context, since time.Time) (map[string]KeyStat, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT key_fp, MAX(managed), provider, MIN(ts), MAX(ts), COUNT(*), SUM(cost_usd),
		(SELECT key_label FROM requests r2 WHERE r2.key_fp = r.key_fp ORDER BY id DESC LIMIT 1),
		(SELECT key_hint FROM requests r3 WHERE r3.key_fp = r.key_fp AND key_hint != '' ORDER BY id DESC LIMIT 1)
		FROM requests r WHERE key_fp != '' AND model != '' AND ts >= ? GROUP BY key_fp, provider`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]KeyStat{}
	for rows.Next() {
		var k KeyStat
		var managed int
		var first, last int64
		var label, hint sql.NullString
		if err := rows.Scan(&k.FP, &managed, &k.Provider, &first, &last, &k.Requests, &k.CostUSD, &label, &hint); err != nil {
			return nil, err
		}
		k.Managed, k.First, k.Last, k.Label, k.Hint = managed == 1, time.UnixMilli(first), time.UnixMilli(last), label.String, hint.String
		out[k.FP] = k
	}
	return out, rows.Err()
}

// BackfillKeyHints fills key_hint on rows recorded before hints existed.
func (d *DB) BackfillKeyHints(ctx context.Context, hints map[string]string) error {
	defer d.Forget()
	for fp, hint := range hints {
		if _, err := d.db.ExecContext(ctx, "UPDATE requests SET key_hint = ? WHERE key_fp = ? AND key_hint = ''", hint, fp); err != nil {
			return err
		}
	}
	return nil
}

// ClientSpend is what one client spent on one configured key.
type ClientSpend struct {
	Client       string
	KeyFP        string
	Total, Today float64
}

// SpendByClient sums spend on configured keys per client and secret in [from, to), and since day.
func (d *DB) SpendByClient(ctx context.Context, from, to, day time.Time) ([]ClientSpend, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT client, key_fp, SUM(cost_usd), SUM(CASE WHEN ts >= ? THEN cost_usd ELSE 0 END)
		FROM requests WHERE managed = 1 AND ts >= ? AND ts < ? GROUP BY client, key_fp`, day.UnixMilli(), from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClientSpend
	for rows.Next() {
		var c ClientSpend
		if err := rows.Scan(&c.Client, &c.KeyFP, &c.Total, &c.Today); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SpendByKey sums spend on configured keys in [from, to), per fingerprint of the secret:
// ids change hands when a key is replaced or deleted and added again.
func (d *DB) SpendByKey(ctx context.Context, from, to time.Time) (map[string]float64, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT key_fp, SUM(cost_usd) FROM requests WHERE managed = 1 AND ts >= ? AND ts < ? GROUP BY key_fp",
		from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var fp string
		var v float64
		if err := rows.Scan(&fp, &v); err != nil {
			return nil, err
		}
		out[fp] = v
	}
	return out, rows.Err()
}
