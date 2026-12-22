package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/limits"
	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

type toolSpend struct {
	Name     string  `json:"name"`   // program, e.g. "Claude Code"
	Client   string  `json:"client"` // client recorded on the requests, e.g. "claude-code"
	CostUSD  float64 `json:"cost_usd"`
	Requests int64   `json:"requests"`
}

type summary struct {
	limits.Status                 // the first budget
	Budgets       []limits.Status `json:"budgets"`
	TodayUSD      float64         `json:"today_usd"`
	Tools         []*toolSpend    `json:"tools"` // Claude Code and Codex always, then any other client
	AsOf          time.Time       `json:"as_of"`
}

// cmdSummary prints this month's spend on cap-managed keys against the monthly budgets,
// split by program. It reads the keys file and the database directly, so it works without
// the proxy and never starts it.
func cmdSummary(args []string) int {
	fs := flag.NewFlagSet("summary", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Parse(args)

	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return die(err)
	}
	db, err := store.Open(paths.DBFile(), true)
	if err != nil {
		return die(err)
	}
	defer db.Close()

	ctx, now, cal := context.Background(), time.Now(), report.DefaultCalendar()
	day := cal.Start(now, report.Day)
	today, err := db.SpendByKey(ctx, day, cal.Next(day, report.Day))
	if err != nil {
		return die(err)
	}
	// The same tracker the proxy enforces the budgets with, seeded from the database.
	budgets := limits.New(cal, ks.Data, db.SpendByKey).Budgets(now)
	out := summary{Status: budgets[0], Budgets: budgets, AsOf: now}
	out.From = cal.Start(now, report.Month) // a credit has dates of its own
	out.To, out.Month = cal.Next(out.From, report.Month), cal.Label(out.From, report.Month)
	for _, v := range today {
		out.TodayUSD += v
	}
	rows, err := db.Usage(ctx, store.Filter{From: out.From, To: out.To, ManagedOnly: true})
	if err != nil {
		return die(err)
	}
	out.Tools = toolBreakdown(report.Breakdown(rows, "client"))

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", " ")
		_ = enc.Encode(out)
		return 0
	}
	total := 0.0
	for _, t := range out.Tools {
		total += t.CostUSD
	}
	fmt.Printf("%s: %s spent on API keys (%s today)\n", out.Month, money(total), money(out.TodayUSD))
	printBudgets(budgets)
	for _, t := range out.Tools {
		fmt.Printf("  %-12s %12s  %d requests\n", t.Name, money(t.CostUSD), t.Requests)
	}
	return 0
}

// toolBreakdown turns a by-client breakdown into spend per program: Claude Code and Codex
// first (even at $0), then anything else by cost.
func toolBreakdown(groups []report.Group) []*toolSpend {
	tools := []*toolSpend{{Name: "Claude Code", Client: "claude-code"}, {Name: "Codex", Client: "codex"}}
	var other []*toolSpend
	for _, g := range groups {
		switch g.Name {
		case tools[0].Client:
			tools[0].CostUSD, tools[0].Requests = g.CostUSD, g.Requests
		case tools[1].Client:
			tools[1].CostUSD, tools[1].Requests = g.CostUSD, g.Requests
		default:
			other = append(other, &toolSpend{Name: g.Name, Client: g.Name, CostUSD: g.CostUSD, Requests: g.Requests})
		}
	}
	sort.SliceStable(other, func(i, j int) bool { return other[i].CostUSD > other[j].CostUSD })
	return append(tools, other...)
}
