package report

import (
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

func TestEverySecretIsItsOwnKeyLine(t *testing.T) {
	rows := []store.Record{
		{TS: d(2026, 11, 1), Model: "m", CostUSD: 1, Managed: true, KeyID: "main", KeyLabel: "main", KeyFP: "aaaa1111", KeyHint: "sk-ant-…AAAA"},
		{TS: d(2026, 11, 2), Model: "m", CostUSD: 2, Managed: true, KeyID: "main", KeyLabel: "main", KeyFP: "bbbb2222", KeyHint: "sk-ant-…BBBB"},
		{TS: d(2026, 11, 3), Model: "m", CostUSD: 4, Managed: true, KeyID: "main", KeyLabel: "old name", KeyFP: "bbbb2222", KeyHint: "sk-ant-…BBBB"},
		{TS: d(2026, 11, 3), Model: "m", CostUSD: 8, KeyFP: "cccc3333", KeyHint: "sk-proj…CCCC"},
	}
	data := &keystore.Data{
		Budgets: []keystore.Budget{{ID: "main", Name: "Team"}, {ID: "side", Name: "Side"}},
		Keys:    []keystore.Key{{ID: "main", Label: "main (renamed)", Secret: "bbbb", Budget: "side"}},
		Retired: []keystore.RetiredKey{{ID: "main", Label: "main", FP: "aaaa1111", Hint: "sk-ant-…AAAA", Budget: "main"}},
	}
	for i := range rows {
		if rows[i].KeyFP == "bbbb2222" {
			rows[i].KeyFP = keystore.Fingerprint("bbbb")
		}
	}
	Name(rows, data)
	if a, b, c := rows[0].PaidBy, rows[1].PaidBy, rows[3].PaidBy; a != "API budget: Team" || b != "API budget: Side" || c != "Other API key" || rows[0].Unit != "Team" || rows[3].Unit != "Other API keys" {
		t.Fatal(a, b, c)
	}
	got := map[string]float64{}
	for _, g := range Breakdown(rows, "key") {
		got[g.Name] = g.CostUSD
	}
	want := map[string]float64{
		"main …AAAA (retired)": 1,
		"main (renamed) …BBBB": 6, // a rename doesn't split history; label follows the key
		"external …CCCC":       8,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%q: got %v want %v (all: %v)", k, got[k], v, got)
		}
	}
	_ = time.Now
}
