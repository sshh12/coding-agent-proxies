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
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	put := func(amount *float64, budget []string) error {
		b, _ := json.Marshal(map[string]any{"monthly_usd": amount, "budget": strings.Join(budget, " ")})
		return adminCall("PUT", "/api/limits", string(b), &out)
	}
	var err error
	switch {
	case sub == "show" || sub == "status":
		err = adminCall("GET", "/api/limits", "", &out)
	case sub == "set" && len(args) > 0:
		v, perr := strconv.ParseFloat(strings.TrimPrefix(args[0], "$"), 64)
		if perr != nil || v < 0 {
			return die(fmt.Errorf("the budget must be a dollar amount, for example `cap limit set 200`"))
		}
		err = put(&v, args[1:])
	case sub == "off" || sub == "clear" || sub == "unset":
		err = put(nil, args)
	default:
		fmt.Fprintln(os.Stderr, "usage: cap limit [show] | set AMOUNT [BUDGET] | off [BUDGET]")
		return 2
	}
	if err != nil {
		return die(err)
	}
	if out.Error != "" {
		return die(fmt.Errorf("%s", out.Error))
	}
	printBudgets(out.Budgets)
	return 0
}

func printBudgets(budgets []limits.Status) {
	for _, b := range budgets {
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
