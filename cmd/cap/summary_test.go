package main

import (
	"testing"

	"github.com/sshh12/coding-agent-proxies/internal/report"
)

func TestToolBreakdown(t *testing.T) {
	got := toolBreakdown([]report.Group{
		{Name: "(unknown)", Totals: report.Totals{CostUSD: 1, Requests: 2}},
		{Name: "claude-code", Totals: report.Totals{CostUSD: 10, Requests: 5}},
		{Name: "curl", Totals: report.Totals{CostUSD: 3, Requests: 1}},
	})
	want := []toolSpend{
		{Name: "Claude Code", Client: "claude-code", CostUSD: 10, Requests: 5},
		{Name: "Codex", Client: "codex"}, // listed even with no spend
		{Name: "curl", Client: "curl", CostUSD: 3, Requests: 1},
		{Name: "(unknown)", Client: "(unknown)", CostUSD: 1, Requests: 2},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d tools, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if *got[i] != want[i] {
			t.Errorf("tool %d = %+v, want %+v", i, *got[i], want[i])
		}
	}
}
