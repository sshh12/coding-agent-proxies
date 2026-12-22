package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// A database created before key_hint existed is migrated in place.
func TestMigratesOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE requests (id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, provider TEXT NOT NULL,
		managed INTEGER NOT NULL DEFAULT 0, key_id TEXT NOT NULL DEFAULT '', key_label TEXT NOT NULL DEFAULT '', key_fp TEXT NOT NULL DEFAULT '',
		profile TEXT NOT NULL DEFAULT '', client TEXT NOT NULL DEFAULT '', client_version TEXT NOT NULL DEFAULT '', project TEXT NOT NULL DEFAULT '',
		cwd TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', run_id TEXT NOT NULL DEFAULT '', method TEXT NOT NULL DEFAULT '',
		path TEXT NOT NULL DEFAULT '', status INTEGER NOT NULL DEFAULT 0, streamed INTEGER NOT NULL DEFAULT 0, model TEXT NOT NULL DEFAULT '',
		response_id TEXT NOT NULL DEFAULT '', upstream_request_id TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0, cache_write_5m_tokens INTEGER NOT NULL DEFAULT 0, cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0, reasoning_tokens INTEGER NOT NULL DEFAULT 0, web_search_requests INTEGER NOT NULL DEFAULT 0,
		web_fetch_requests INTEGER NOT NULL DEFAULT 0, service_tier TEXT NOT NULL DEFAULT '', speed TEXT NOT NULL DEFAULT '',
		inference_geo TEXT NOT NULL DEFAULT '', cost_usd REAL NOT NULL DEFAULT 0, priced INTEGER NOT NULL DEFAULT 0, price_note TEXT NOT NULL DEFAULT '',
		duration_ms INTEGER NOT NULL DEFAULT 0, ttfb_ms INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', usage_raw TEXT NOT NULL DEFAULT '');
		INSERT INTO requests (ts, provider, managed, key_fp, model, input_tokens, cost_usd, priced) VALUES (1, 'anthropic', 1, 'aaaa1111', 'm', 10, 0.5, 1);`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	db, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.BackfillKeyHints(ctx, map[string]string{"aaaa1111": "sk-ant-…AAAA"}); err != nil {
		t.Fatal(err)
	}
	db.Insert(ctx, Record{TS: time.Now(), Provider: "anthropic", Managed: true, KeyFP: "bbbb2222", KeyHint: "sk-ant-…BBBB", Model: "m", OutputTokens: 5, CostUSD: 1})
	st, err := db.KeyStats(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if st["aaaa1111"].Hint != "sk-ant-…AAAA" || st["aaaa1111"].CostUSD != 0.5 || st["bbbb2222"].Requests != 1 {
		t.Fatalf("stats %+v", st)
	}
	rows, _ := db.Usage(ctx, Filter{KeyFP: "bbbb2222"})
	if len(rows) != 1 || rows[0].KeyHint != "sk-ant-…BBBB" {
		t.Fatalf("filter by key: %+v", rows)
	}
}
