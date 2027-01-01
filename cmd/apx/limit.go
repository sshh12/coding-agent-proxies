package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/sshh12/coding-agent-proxies/internal/limits"
)

// cmdLimit shows the monthly API budgets, or changes one.
func cmdLimit(args []string) int {
	var out struct {
		Budgets []limits.Status `json:"budgets"`
		Error   string          `json:"error"`
	}
	sub := "show"
	if len(args) > 0 && args[0] != "--json" {
		sub, args = args[0], args[1:]
	}
	asJSON := len(args) == 1 && args[0] == "--json"
	put := func(amount *float64, budget []string) error {
		b, _ := json.Marshal(map[string]any{"monthly_usd": amount, "budget": strings.Join(budget, " ")})
		return adminCall("PUT", "/api/limits", string(b), &out)
	}
	var err error
	switch {
	case (sub == "show" || sub == "status") && (len(args) == 0 || asJSON):
		err = adminCall("GET", "/api/limits", "", &out)
	case sub == "set" && len(args) > 0:
		v, perr := strconv.ParseFloat(strings.TrimPrefix(args[0], "$"), 64)
		if perr != nil || v < 0 {
			return die(fmt.Errorf("the budget must be a dollar amount, for example `apx limit set 200`"))
		}
		err = put(&v, args[1:])
	case sub == "off" || sub == "clear" || sub == "unset":
		err = put(nil, args)
	default:
		fmt.Fprintln(os.Stderr, "usage: apx limit [show] [--json] | set AMOUNT [BUDGET] | off [BUDGET]")
		return 2
	}
	if err != nil {
		return die(err)
	}
	if out.Error != "" {
		return die(fmt.Errorf("%s", out.Error))
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out.Budgets); err != nil {
			return die(err)
		}
		return 0
	}
	printBudgets(out.Budgets)
	return 0
}

func printBudgets(budgets []limits.Status) {
	for _, b := range budgets {
		fmt.Printf("[%s] ", b.ID)
		switch {
		case b.Credit != nil:
			note := ""
			if b.Blocked && b.SpentUSD < *b.LimitUSD-b.Credit.ReserveUSD {
				note = " (can't pay now: " + b.Why + ")"
			}
			fmt.Printf("%s: %s of %s credit used, %s left, expires %s%s\n", b.Name, money(b.SpentUSD), money(*b.LimitUSD), money(*b.RemainingUSD), b.To.Local().Format("Jan 2"), note)
		case b.LimitUSD == nil:
			fmt.Printf("%s: %s spent in %s, no limit\n", b.Name, money(b.SpentUSD), b.Month)
		case b.Blocked:
			fmt.Printf("%s: all of %s spent in %s (%s)\n", b.Name, money(*b.LimitUSD), b.Month, money(b.SpentUSD))
		default:
			fmt.Printf("%s: %s of %s spent in %s, %s left\n", b.Name, money(b.SpentUSD), money(*b.LimitUSD), b.Month, money(*b.RemainingUSD))
		}
	}
}
