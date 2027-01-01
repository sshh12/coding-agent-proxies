package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/launcher"
	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"github.com/sshh12/coding-agent-proxies/internal/routing"
	"github.com/sshh12/coding-agent-proxies/internal/server"
)

const routingUsage = `apx routing [show]                      print the active rules
apx routing check FILE                  validate without saving
apx routing apply FILE [--if-current ORIGINAL]   validate and save
apx routing preview claude|codex [--project DIR | --project-name NAME]
                    [--account NAME] [--model MODEL] [--print] [--fast]
                    [--exhausted] [--budget-left ID=USD] [--rules FILE] [--json]
Use --project-name for an exact Usage label without a checkout's login history.
Repeat --budget-left to simulate balances from apx limit by ID or name.
Use --exhausted to simulate the selected subscription running out.
Use --if-current to reject a save when the active rules differ from ORIGINAL.
Use - for standard input. Preview uses local usage and never sends a model request.
`

func addBalance(d *keystore.Data, balances map[string]*float64, arg string) error {
	name, amount, ok := strings.Cut(arg, "=")
	name = strings.TrimSpace(name)
	left, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(amount), "$"), 64)
	if !ok || name == "" || err != nil || left < 0 || math.IsNaN(left) || math.IsInf(left, 0) {
		return fmt.Errorf("use ID=USD with a non-negative amount, for example main=99.99")
	}
	b := d.Budget(name)
	if b == nil {
		for i := range d.Budgets {
			if strings.EqualFold(d.Budgets[i].Name, name) {
				if b != nil {
					return fmt.Errorf("ambiguous budget %q. Use an ID from apx limit", name)
				}
				b = &d.Budgets[i]
			}
		}
	}
	if b == nil {
		return fmt.Errorf("unknown budget %q. See apx limit", name)
	}
	if _, exists := balances[b.ID]; exists {
		return fmt.Errorf("budget %q specified more than once", b.ID)
	}
	balances[b.ID] = &left
	return nil
}

func readRules(path string) (string, error) {
	var reader io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		reader = f
	}
	// A Windows file may have a BOM and a CRLF for each normalized newline.
	const maxRaw = 2*routing.MaxSize + 3
	b, err := io.ReadAll(io.LimitReader(reader, maxRaw+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxRaw {
		return "", fmt.Errorf("routing rules exceed %d bytes", routing.MaxSize)
	}
	rules := strings.ReplaceAll(strings.TrimPrefix(string(b), "\ufeff"), "\r\n", "\n")
	_, err = routing.Parse(rules)
	return rules, err
}

func cmdRouting(args []string) int {
	if len(args) == 0 {
		args = []string{"show"}
	}
	if args[0] == "help" || args[0] == "--help" {
		fmt.Print(routingUsage)
		return 0
	}
	var rules string
	var err error
	switch {
	case args[0] == "show" && len(args) == 1:
	case args[0] == "preview" && len(args) >= 2 && (args[1] == "claude" || args[1] == "codex"):
	case (args[0] == "check" || args[0] == "apply") && len(args) == 2,
		args[0] == "apply" && len(args) == 4 && args[2] == "--if-current":
		if len(args) == 4 && args[1] == "-" && args[3] == "-" {
			return die(fmt.Errorf("only one file can use standard input"))
		}
		rules, err = readRules(args[1])
		if err != nil {
			return die(err)
		}
		if args[0] == "check" {
			fmt.Println("Valid routing rules")
			return 0
		}
	default:
		fmt.Fprint(os.Stderr, routingUsage)
		return 2
	}
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return die(err)
	}
	d := ks.Data()
	if args[0] == "show" {
		fmt.Print(d.Rules)
		return 0
	}
	t, err := launcher.Resolve()
	if err != nil {
		return die(err)
	}
	if !t.Local {
		return die(fmt.Errorf("routing controls the local proxy. Unset CAP_URL first"))
	}
	if args[0] == "apply" {
		previous := d.Rules
		if len(args) == 4 {
			original, err := readRules(args[3])
			if err != nil {
				return die(err)
			}
			// Line-oriented shells can add a newline to the output of show.
			if strings.TrimSuffix(original, "\n") != strings.TrimSuffix(previous, "\n") {
				return die(fmt.Errorf("rules changed elsewhere. Reload before saving"))
			}
		}
		if _, err := launcher.Health(t.BaseURL); err == nil {
			edit := map[string]string{"rules": rules, "previous": previous}
			if err := postRules(t.BaseURL+"/api/routing", d.AdminToken, edit, nil); err != nil {
				return die(err)
			}
		} else if err := ks.Update(func(d *keystore.Data) error {
			if previous != d.Rules {
				return fmt.Errorf("rules changed elsewhere. Reload before saving")
			}
			d.Rules = rules
			return nil
		}); err != nil {
			return die(err)
		}
		fmt.Println("Saved routing rules")
		return 0
	}
	fs := flag.NewFlagSet("routing preview", flag.ContinueOnError)
	project := fs.String("project", "", "working directory (default: current directory)")
	projectName := fs.String("project-name", "", "exact project name from Usage, without directory history")
	account := fs.String("account", "", "override the start section")
	model := fs.String("model", "", "model to check")
	once := fs.Bool("print", false, "simulate claude -p")
	fast := fs.Bool("fast", false, "simulate Claude fast mode")
	exhausted := fs.Bool("exhausted", false, "simulate reaching the selected login's limit")
	balances := make(map[string]*float64)
	fs.Func("budget-left", "simulate ID=USD remaining before any credit reserve (repeatable)", func(arg string) error {
		return addBalance(&d, balances, arg)
	})
	file := fs.String("rules", "", "preview another rules file")
	asJSON := fs.Bool("json", false, "print the decision as JSON")
	if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 {
		fmt.Fprint(os.Stderr, routingUsage)
		return 2
	}
	dir := *projectName
	if dir != "" {
		if *project != "" || strings.ContainsAny(dir, "/\\") || dir == "." || dir == ".." {
			return die(fmt.Errorf("choose either --project DIR or --project-name NAME"))
		}
	} else {
		dir, err = filepath.Abs(*project)
		if err != nil {
			return die(err)
		}
	}
	q := url.Values{"tool": {args[1]}, "cwd": {dir}, "model": {*model}}
	if *account != "" {
		sub, err := launcher.FindAccount(d.Subs(args[1]), *account)
		if err != nil {
			return die(err)
		}
		q.Set("sub", sub.ID)
	}
	if *once {
		q.Set("once", "1")
	}
	if *exhausted {
		q.Set("exhausted", "1")
	}
	if *fast {
		q.Set("fast", "1")
	}
	rules = d.Rules
	if *file != "" {
		rules, err = readRules(*file)
		if err != nil {
			return die(err)
		}
	}
	if _, err := launcher.EnsureServer(t); err != nil {
		return die(err)
	}
	var in server.AutoInfo
	preview := server.RoutingPreview{Rules: rules, BudgetLeft: balances}
	if err := postRules(t.BaseURL+"/api/routing/preview?"+q.Encode(), d.AdminToken, preview, &in); err != nil {
		return die(err)
	}
	if !maps.EqualFunc(balances, in.BudgetLeft, func(x, y *float64) bool { return y != nil && *x == *y }) {
		return die(fmt.Errorf("the proxy did not confirm the simulated balances. Check apx status"))
	}
	if *asJSON {
		returnJSON := json.NewEncoder(os.Stdout)
		returnJSON.SetIndent("", "  ")
		if err := returnJSON.Encode(in); err != nil {
			return die(err)
		}
		return 0
	}
	fmt.Printf("Start     %s (%s)\n", in.Name, in.Account)
	if in.Project != "" {
		fmt.Println("Project  ", in.Project)
	}
	if in.ProjectAccount != "" {
		fmt.Println("Last here", in.ProjectAccount)
	}
	for _, id := range slices.Sorted(maps.Keys(in.BudgetLeft)) {
		fmt.Printf("Assumed   %s has $%g left\n", id, *in.BudgetLeft[id])
	}
	if in.Spent != "" {
		fmt.Println("Limit    ", in.Spent)
	}
	pay := strings.Join(in.Payments, " -> ")
	if pay == "" {
		pay = "stop"
	}
	fmt.Println("Live     ", pay)
	for _, reason := range in.Skipped {
		fmt.Println("Skipped  ", reason)
	}
	if in.Other != "" {
		if *once {
			fmt.Printf("Handoff   rerun with --account %s (%.0f%% used)\n", in.Other, in.OtherUsed)
		} else {
			fmt.Printf("Handoff   %s (%.0f%% used), offered on interactive exit\n", in.Other, in.OtherUsed)
		}
	} else {
		fmt.Println("Handoff   none now")
	}
	return 0
}

func postRules(endpoint, token string, input, out any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("X-Cap-Admin", token)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var problem struct{ Error string }
		if json.NewDecoder(resp.Body).Decode(&problem) == nil && problem.Error != "" {
			return fmt.Errorf("%s", problem.Error)
		}
		return fmt.Errorf("routing: %s. Check apx status and restart if versions differ", resp.Status)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}
