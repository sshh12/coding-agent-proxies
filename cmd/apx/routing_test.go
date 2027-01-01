package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/routing"
)

func TestBudgetBalanceFlags(t *testing.T) {
	d := keystore.Data{Budgets: []keystore.Budget{{ID: "main", Name: "Work"}, {ID: "other", Name: "Side Project"}}}
	m := map[string]*float64{}
	for _, arg := range []string{"main=0", "side project=$999.99"} {
		if err := addBalance(&d, m, arg); err != nil {
			t.Fatal(err)
		}
	}
	if *m["main"] != 0 || *m["other"] != 999.99 {
		t.Fatal(m)
	}
	if err := addBalance(&d, m, "Work=10"); err == nil || *m["main"] != 0 {
		t.Fatal("duplicate override through display name")
	}
	for _, arg := range []string{"", "main", "main=", "=5", "missing=5", "main=-1", "main=NaN", "main=Inf", "main=1,000"} {
		if addBalance(&d, map[string]*float64{}, arg) == nil {
			t.Errorf("accepted %q", arg)
		}
	}
}

func TestWindowsRulesSize(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rules.txt")
	program := "start\n login\nhandoff\n off\nlive\n usage_credits unless handoff"
	for _, extra := range []int{0, 1, routing.MaxSize} {
		src := strings.Repeat("\n", routing.MaxSize-len(program)+extra) + program
		if err := os.WriteFile(file, []byte("\ufeff"+strings.ReplaceAll(src, "\n", "\r\n")), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := readRules(file)
		if extra == 0 && (err != nil || got != src) || extra > 0 && err == nil {
			t.Fatal(extra, err)
		}
	}
}
