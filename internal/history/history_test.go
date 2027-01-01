package history

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

func claudeLine(id string, out int) string {
	return fmt.Sprintf(`{"parentUuid":null,"cwd":"C:\\dev\\site","sessionId":"s1","message":{"model":"claude-opus-5-5","id":%q,"role":"assistant","content":[{"type":"text","text":"SECRET"}],`+
		`"usage":{"input_tokens":10,"cache_creation_input_tokens":300,"cache_read_input_tokens":5000,"output_tokens":%d,"cache_creation":{"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":200}}},"type":"assistant","timestamp":"2026-12-20T10:00:00.000Z"}`, id, out) + "\n"
}

func codexLine(id string) string {
	return fmt.Sprintf(`{"timestamp":"2026-12-20T11:00:00.000Z","type":"token_usage_record","payload":{"thread_id":"t1","response_id":%q,"model":"gpt-6.3-astra","usage":{"input_tokens":1000,"cached_input_tokens":700,"cache_write_input_tokens":100,"output_tokens":50,"reasoning_output_tokens":20}}}`, id) + "\n"
}

func write(t *testing.T, text string, path ...string) {
	t.Helper()
	p := filepath.Join(path...)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func TestBackfillSessionCheckout(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "projects", "example", "s1.jsonl")
	line := strings.Replace(claudeLine("first", 1), `C:\\dev\\site`, strings.ReplaceAll(root, `\`, `\\`), 1)
	write(t, line, file)
	db, err := store.Open(filepath.Join(dir, "usage.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	old := store.Record{Provider: "anthropic", SessionID: "s1", Project: "wf_123", TS: time.Now(), OutputTokens: 11, Model: "model", ResponseID: "worker"}
	if err := db.AddHistory(ctx, store.LogFile{Path: file, Pos: int64(len(line))}, []store.Record{old}); err != nil {
		t.Fatal(err)
	}
	scanner := Scanner{DB: db, Subs: func() []keystore.Subscription {
		return []keystore.Subscription{{ID: "claude", Tool: "claude", Dir: dir}}
	}}
	for i := 0; i < 2; i++ {
		if err := scanner.Scan(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Rollup(ctx, store.Filter{History: true})
		if err != nil || len(rows) != 1 || rows[0].Project != "repo" || rows[0].OutputTokens != 11 {
			t.Fatalf("%v %+v", err, rows)
		}
	}
}

func TestScan(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	alt, main, codex := filepath.Join(dir, "alt"), filepath.Join(dir, "main"), filepath.Join(dir, "codex")
	db, err := store.Open(filepath.Join(dir, "usage.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &Scanner{DB: db, Price: func(r *store.Record) { r.SetPrice(float64(r.OutputTokens), true, "") }, Subs: func() []keystore.Subscription {
		return []keystore.Subscription{{ID: "alt", Tool: keystore.ToolClaude, Dir: alt}, {ID: "main", Tool: keystore.ToolClaude, Dir: main}, {ID: "codex", Tool: keystore.ToolCodex, Dir: codex}}
	}}
	scan := func() map[string]store.Record {
		t.Helper()
		if err := s.Scan(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Rollup(ctx, store.Filter{History: true})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]store.Record{}
		for _, r := range rows {
			got[r.Account+r.KeyID] = r
		}
		return got
	}
	proxied := store.Record{TS: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC), Provider: "anthropic", Managed: true, KeyID: "key", Billing: store.BillingKey, Model: "claude-opus-5-5", ResponseID: "msg_proxied", OutputTokens: 7}
	if err := db.Insert(ctx, proxied); err != nil {
		t.Fatal(err)
	}

	chat := []string{alt, "projects", "C--dev-site", "one.jsonl"}
	write(t, `{"type":"user","message":{"content":"has \"assistant\" and \"usage\":{ in it"}}`+"\n", chat...)
	write(t, claudeLine("msg_1", 3)+claudeLine("msg_1", 40)+claudeLine("msg_1", 40), chat...)                                // one line per part of the answer
	write(t, claudeLine("msg_proxied", 7)+strings.Replace(claudeLine("x", 9), "claude-opus-5-5", "<synthetic>", 1), chat...) // recorded by the proxy, and not an answer
	write(t, strings.TrimSuffix(claudeLine("msg_2", 2), "\n"), chat...)                                                      // still being written
	write(t, claudeLine("msg_1", 40)+claudeLine("msg_3", 5), main, "projects", "C--dev-site", "one.jsonl")                   // the conversation moved here
	earlier := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(chat...), earlier, earlier); err != nil {
		t.Fatal(err)
	}
	log := []string{codex, "sessions", "2026", "12", "20", "rollout-a.jsonl"}
	write(t, `{"timestamp":"2026-12-20T11:00:00.000Z","type":"session_meta","payload":{"cwd":"C:\\dev\\bot"}}`+"\n", log...)
	write(t, `{"timestamp":"2026-12-20T11:00:00.000Z","type":"response_item","payload":{"x":"`+strings.Repeat("y", 3<<20)+`"}}`+"\n"+codexLine("resp_1"), log...)
	write(t, "packed", codex, "sessions", "2026", "12", "01", "rollout-b.jsonl.zst")

	got := scan()
	a, m, c := got["alt"], got["main"], got["codex"]
	if a.N != 1 || a.OutputTokens != 40 || a.InputTokens != 10 || a.CacheReadTokens != 5000 || a.CacheWrite5mTokens != 100 || a.CacheWrite1hTokens != 200 || a.ValueUSD != 40 || a.CostUSD != 0 || a.Project != "site" || a.Client != "claude-code" || a.Billing != store.BillingPlan {
		t.Errorf("alt: %+v", a)
	}
	if m.N+a.N != 2 || m.OutputTokens+a.OutputTokens != 45 {
		t.Errorf("a copied conversation counts twice: %+v", m)
	}
	if c.N != 1 || c.InputTokens != 200 || c.CacheReadTokens != 700 || c.CacheWrite5mTokens != 100 || c.OutputTokens != 50 || c.Project != "bot" {
		t.Errorf("codex: %+v", c)
	}
	if k := got["key"]; k.N != 1 || k.OutputTokens != 7 {
		t.Errorf("the proxy's own row: %+v", k)
	}
	if st := s.State(); st.State != "ready" || st.Files != 3 || st.Compressed != 1 || st.FilesLeft != 0 {
		t.Errorf("%+v", st)
	}

	// The conversation goes on, and Codex's folder is still known.
	write(t, "\n"+claudeLine("msg_4", 6), chat...)
	write(t, codexLine("resp_2"), log...)
	if got = scan(); got["alt"].N != 3 || got["alt"].OutputTokens != 48 || got["codex"].N != 2 || got["codex"].Project != "bot" {
		t.Errorf("after more was written: %+v %+v", got["alt"], got["codex"])
	}
	if got = scan(); got["alt"].N != 3 {
		t.Errorf("nothing new: %+v", got["alt"])
	}
	// A log that got shorter is read again from the start, without counting anything twice.
	if err := os.WriteFile(filepath.Join(chat...), []byte(claudeLine("msg_4", 6)+claudeLine("msg_5", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got = scan(); got["alt"].N != 4 {
		t.Errorf("after a rewrite: %+v", got["alt"])
	}
	// Rewritten, but longer than before.
	if err := os.WriteFile(filepath.Join(chat...), []byte(claudeLine("msg_7", 1)+claudeLine("msg_4", 6)+claudeLine("msg_5", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got = scan(); got["alt"].N != 5 {
		t.Errorf("after a longer rewrite: %+v", got["alt"])
	}
	if err := os.WriteFile(filepath.Join(chat...), []byte(claudeLine("msg_4", 6)), 0o600); err != nil {
		t.Fatal(err)
	}
	// The log was read before the proxy had written its own row, which started long ago.
	proxied.ResponseID, proxied.TS = "msg_6", time.Now().Add(-9*time.Hour)
	write(t, claudeLine("msg_6", 7), chat...)
	if scan()["alt"].N != 6 {
		t.Fatal("msg_6 wasn't read")
	}
	if err := db.Insert(ctx, proxied); err != nil {
		t.Fatal(err)
	}
	if got = scan(); got["alt"].N != 5 {
		t.Errorf("counted by the log and by the proxy: %+v", got["alt"])
	}
	if (*Scanner)(nil).State().State != "off" {
		t.Error("switched off")
	}
}
