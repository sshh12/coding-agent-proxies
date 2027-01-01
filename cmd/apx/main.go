// Command apx launches Claude Code and Codex through the local proxy
// and manages the proxy, its routing rules and usage reports.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/buildinfo"
	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/launcher"
	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"github.com/sshh12/coding-agent-proxies/internal/pricing"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/server"
	"github.com/sshh12/coding-agent-proxies/internal/store"
	"github.com/sshh12/coding-agent-proxies/internal/usage"
)

func main() {
	args := os.Args[1:]
	if os.Getenv("CAP_MODE") != "apx" {
		args = expandAlias(os.Args[0], args)
	}
	os.Exit(apxMain(args))
}

// The standalone launcher names are aliases. Prepend only the subcommand
// so flags, prompts, -- delimiters and exit codes follow exactly one path.
func expandAlias(exe string, args []string) []string {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(exe)), ".exe")
	switch name {
	case "claude-auto", "codex-auto":
		return append([]string{strings.TrimSuffix(name, "-auto")}, args...)
	}
	return args
}

const usageText = `See what your Claude Code and Codex sessions use, and choose what pays for it.

Start a session
  apx claude [claude args]     Claude Code using your routing rules
  apx codex  [codex args]      the same for Codex
      --account NAME           override the start rules for this launch
  claude-auto and codex-auto are aliases for apx claude and apx codex.

See usage
  apx ui                       open the dashboard
  apx usage [--period day|week|month|quarter|year] [--by model|key|project|client] [--n N] [--key KEY]
  apx summary [--json]         this month's spend on API keys, by program

Accounts, keys and budget
  apx accounts                 list subscriptions (detect | add | rename | remove)
  apx routing [show | default | check FILE | apply FILE | preview TOOL | explain TOOL]    manage routing rules
  apx keys list | import <file.env> | test [key-id]
  apx limit [show] [--json] | set AMOUNT [BUDGET] | off [BUDGET]   monthly API budgets. Applies at once

The local proxy: the background program that sessions go through. It starts by itself
  apx status | start | stop | restart
  apx serve                    run it in this window

Prices
  apx pricing info | check | accept | rollback | show <model> | reprice [--all]
  apx pricing update [--tag vX.Y.Z] [--dry-run]     for development: update the built-in price list

  apx version

Quarters are calendar quarters. If your fiscal year starts in another month, set CAP_FISCAL_START_MONTH (1-12).
`

func apxMain(args []string) int {
	if len(args) == 0 {
		fmt.Print(usageText)
		return 0
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "claude":
		return launcher.RunClaudeAuto(rest)
	case "codex":
		return launcher.RunCodexAuto(rest)
	case "serve":
		return cmdServe(rest)
	case "start":
		return cmdStart()
	case "stop":
		return cmdStop()
	case "restart":
		if c := cmdStop(); c != 0 {
			return c
		}
		return cmdStart()
	case "status":
		return cmdStatus()
	case "ui", "dashboard":
		return cmdUI()
	case "usage":
		return cmdUsage(rest)
	case "keys":
		return cmdKeys(rest)
	case "accounts", "account":
		return cmdAccounts(rest)
	case "routing":
		return cmdRouting(rest)
	case "limit", "limits":
		return cmdLimit(rest)
	case "summary":
		return cmdSummary(rest)
	case "pricing":
		return cmdPricing(rest)
	case "version", "--version", "-v":
		fmt.Println(buildinfo.String())
		return 0
	case "help", "--help", "-h":
		fmt.Print(usageText)
		return 0
	}
	fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usageText)
	return 2
}

func die(err error) int {
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	return 1
}

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfg := server.ConfigFromEnv()
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "listen address")
	fs.Parse(args)
	s, err := server.New(cfg)
	if err != nil {
		return die(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := s.Serve(ctx); err != nil {
		return die(err)
	}
	return 0
}

func cmdStart() int {
	t, err := launcher.Resolve()
	if err != nil {
		return die(err)
	}
	h, err := launcher.EnsureServer(t)
	if err != nil {
		return die(err)
	}
	fmt.Printf("The local proxy is running at %s (process %d, version %s)\n", t.BaseURL, h.PID, h.Version)
	return 0
}

func adminToken() (string, error) {
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return "", err
	}
	return ks.Data().AdminToken, nil
}

// markStopped tells the widget that the proxy is off on purpose. Starting it removes the file.
func markStopped() { _ = os.WriteFile(server.StoppedFile(), nil, 0o600) }

func cmdStop() int {
	t, err := launcher.Resolve()
	if err != nil {
		return die(err)
	}
	if _, err := launcher.Health(t.BaseURL); err != nil {
		markStopped()
		fmt.Println("The local proxy is not running")
		return 0
	}
	tok, err := adminToken()
	if err != nil {
		return die(err)
	}
	req, _ := http.NewRequest("POST", t.BaseURL+"/admin/shutdown", nil)
	req.Header.Set("X-Cap-Admin", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return die(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return die(fmt.Errorf("the local proxy refused to stop: %s", resp.Status))
	}
	for i := 0; i < 350; i++ { // in-flight streams get up to 30s to finish
		time.Sleep(100 * time.Millisecond)
		if _, err := launcher.Health(t.BaseURL); err != nil {
			markStopped()
			fmt.Println("The local proxy has stopped. Answers still running get up to 30 seconds to finish")
			return 0
		}
	}
	return die(fmt.Errorf("the local proxy is still running after 35 seconds"))
}

func cmdStatus() int {
	t, err := launcher.Resolve()
	if err != nil {
		return die(err)
	}
	fmt.Printf("version      %s\nfolder       %s\nkeys         %s\ndatabase     %s\n", buildinfo.String(), paths.Root(), paths.KeysFile(), paths.DBFile())
	h, err := launcher.Health(t.BaseURL)
	if err != nil {
		fmt.Printf("local proxy  not running. It starts by itself with your next session, or run `apx start` (%s)\n", t.BaseURL)
		return 0
	}
	fmt.Printf("local proxy  %s (process %d, version %s)\ndashboard    %s/\n", t.BaseURL, h.PID, h.Version, t.BaseURL)
	return 0
}

func openBrowser(u string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	case "darwin":
		return exec.Command("open", u).Start()
	}
	return exec.Command("xdg-open", u).Start()
}

func cmdUI() int {
	t, err := launcher.Resolve()
	if err != nil {
		return die(err)
	}
	if _, err := launcher.EnsureServer(t); err != nil {
		return die(err)
	}
	u := t.BaseURL + "/"
	fmt.Println("dashboard:", u)
	if err := openBrowser(u); err != nil {
		return die(err)
	}
	return 0
}

// ---- usage -------------------------------------------------------------------------

func money(v float64) string {
	if v > 0 && v < 0.01 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

func compact(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

func cmdUsage(args []string) int {
	fs := flag.NewFlagSet("usage", flag.ExitOnError)
	period := fs.String("period", "day", "day | week | month | quarter | year")
	by := fs.String("by", "model", "model | key | project | client | provider | billing")
	n := fs.Int("n", 0, "number of periods (default 14 days / 8 weeks / 6 months / 4 quarters / 3 years)")
	all := fs.Bool("all", false, "also your subscriptions (their usage at API prices) and other API keys")
	keyArg := fs.String("key", "", "only this key (id, label, or fingerprint; retired keys too)")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Parse(args)
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return die(err)
	}
	kd := ks.Data()
	keyFP, err := resolveKeyFP(&kd, *keyArg)
	if err != nil {
		return die(err)
	}
	p, err := report.ParsePeriod(*period)
	if err != nil {
		return die(err)
	}
	if *n <= 0 {
		*n = map[report.Period]int{report.Day: 14, report.Week: 8, report.Month: 6, report.Quarter: 4, report.Year: 3}[p]
	}
	db, err := store.Open(paths.DBFile(), true)
	if err != nil {
		return die(err)
	}
	defer db.Close()
	cal := report.DefaultCalendar()
	now := time.Now()
	ctx := context.Background()
	from, to := cal.Range(p, *n, now)
	load := func(from, to time.Time) ([]store.Record, error) {
		rows, err := db.Rollup(ctx, store.Filter{From: from, To: to, ManagedOnly: !*all, KeyFP: keyFP, History: true})
		report.Name(rows, &kd)
		return rows, err
	}
	rows, err := load(from, to)
	if err != nil {
		return die(err)
	}
	series := report.Series(rows, cal, p, *by, from, to)
	if *asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"buckets": series, "groups": report.Breakdown(rows, *by)})
		return 0
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', tabwriter.AlignRight)
	fmt.Println("Current periods")
	for _, cur := range []report.Period{report.Day, report.Month, report.Quarter} {
		s := cal.Start(now, cur)
		cr, _ := load(s, cal.Next(s, cur))
		t := report.Sum(cr)
		keys := []string{}
		for _, g := range report.Breakdown(cr, "key") {
			keys = append(keys, fmt.Sprintf("%s %s", g.Name, money(g.CostUSD)))
		}
		fmt.Fprintf(w, "  %s\t%s\t%d req\t%s tok\t  %s\t\n", cal.Label(s, cur), money(t.CostUSD), t.Requests, compact(t.Tokens()), strings.Join(keys, " · "))
	}
	w.Flush()
	fmt.Printf("\nLast %d %ss\n", *n, p)
	for i := len(series) - 1; i >= 0; i-- {
		b := series[i]
		parts := []string{}
		names := make([]string, 0, len(b.By))
		for k := range b.By {
			names = append(names, k)
		}
		sort.Slice(names, func(a, c int) bool { return b.By[names[a]].CostUSD > b.By[names[c]].CostUSD })
		for _, k := range names {
			parts = append(parts, fmt.Sprintf("%s %s", k, money(b.By[k].CostUSD)))
		}
		fmt.Fprintf(w, "  %s\t%s\t%d req\t%s tok\t  %s\t\n", b.Label, money(b.Total.CostUSD), b.Total.Requests, compact(b.Total.Tokens()), strings.Join(parts, " · "))
	}
	w.Flush()
	fmt.Printf("\nBy %s over the range\n", *by)
	fmt.Fprintf(w, "  %s\tcost\tat API prices\treq\tinput\tcache read\tcache write\toutput\t\n", *by)
	for _, g := range report.Breakdown(rows, *by) {
		fmt.Fprintf(w, "  %s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t\n", g.Name, money(g.CostUSD), money(g.ValueUSD), g.Requests, compact(g.Input), compact(g.CacheRead), compact(g.CacheWrite), compact(g.Output))
	}
	w.Flush()
	if u, _ := db.Unpriced(ctx); len(u) > 0 {
		fmt.Println("\nModels without a price yet (their cost is an estimate):")
		for _, m := range u {
			fmt.Printf("  %s/%s  %d requests\n", m.Provider, m.Model, m.Requests)
		}
	}
	return 0
}

// resolveKeyFP turns a key id, label or fingerprint into a fingerprint.
func resolveKeyFP(d *keystore.Data, arg string) (string, error) {
	if arg == "" {
		return "", nil
	}
	for _, k := range d.Keys {
		if strings.EqualFold(k.ID, arg) || strings.EqualFold(k.Label, arg) {
			return keystore.Fingerprint(k.Secret), nil
		}
	}
	for i := len(d.Retired) - 1; i >= 0; i-- {
		if r := d.Retired[i]; strings.EqualFold(r.ID, arg) || strings.EqualFold(r.Label, arg) || r.FP == arg {
			return r.FP, nil
		}
	}
	if len(arg) == 8 {
		return arg, nil // a fingerprint seen only in history (e.g. an external key)
	}
	return "", fmt.Errorf("no key matches %q (use an id, label or 8-char fingerprint)", arg)
}

// ---- keys --------------------------------------------------------------------------

func cmdKeys(args []string) int {
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return die(err)
	}
	sub := "list"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "list":
		d := ks.Data()
		w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tPROVIDER\tNAME\tKEY\tBUDGET")
		for _, k := range d.Keys {
			budget := d.Budget(k.Budget).Name
			if k.Off {
				budget = "(turned off)"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", k.ID, k.Provider, k.Name(), keystore.Mask(k.Secret), budget)
		}
		w.Flush()
		if len(d.Retired) > 0 {
			fmt.Println("\nOld keys (replaced or deleted, history kept):")
			for _, r := range d.Retired {
				fmt.Printf("  %-18s %-9s %-22s %s  retired %s  fp %s\n", r.ID, r.Provider, r.Label, r.Hint, r.RetiredAt.Local().Format("2006-01-02"), r.FP)
			}
		}
		fmt.Printf("\nDirect API calls use key order. Auto sessions follow routing rules. Change keys and budgets with `apx ui`, or in %s\n", ks.Path())
	case "import":
		if len(args) != 1 {
			return die(fmt.Errorf("usage: apx keys import <file.env>"))
		}
		added, err := ks.ImportEnv(args[0])
		if err != nil {
			return die(err)
		}
		fmt.Printf("imported %d key(s): %s\n", len(added), strings.Join(added, ", "))
	case "test":
		t, err := launcher.Resolve()
		if err != nil {
			return die(err)
		}
		if _, err := launcher.EnsureServer(t); err != nil {
			return die(err)
		}
		tok, _ := adminToken()
		d := ks.Data()
		bad := 0
		for _, k := range d.Keys {
			if len(args) > 0 && args[0] != k.ID {
				continue
			}
			req, _ := http.NewRequest("POST", t.BaseURL+"/api/keys/"+k.ID+"/test", nil)
			req.Header.Set("X-Cap-Admin", tok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return die(err)
			}
			var r struct {
				OK     bool   `json:"ok"`
				Status int    `json:"status"`
				Models int    `json:"models"`
				Error  string `json:"error"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&r)
			resp.Body.Close()
			if r.OK {
				fmt.Printf("✓ %-24s %s · %d models\n", k.ID, k.Provider, r.Models)
			} else {
				bad++
				fmt.Printf("✗ %-24s %s · %d %s\n", k.ID, k.Provider, r.Status, r.Error)
			}
		}
		if bad > 0 {
			return 1
		}
	default:
		return die(fmt.Errorf("unknown keys subcommand %q", sub))
	}
	return 0
}

// ---- pricing -------------------------------------------------------------------------

func cmdPricing(args []string) int {
	if len(args) == 0 {
		args = []string{"info"}
	}
	switch args[0] {
	case "info", "status":
		pt, err := loadPricing()
		if err != nil {
			return die(err)
		}
		fmt.Printf("active   LiteLLM %s @ %.12s (%s) · %d models\n", pt.Meta.Tag, pt.Meta.Commit, pt.Base, pt.Count())
		for _, w := range pt.Warnings {
			fmt.Println("warning ", w)
		}
		var st struct {
			Auto struct {
				Enabled   bool           `json:"enabled"`
				Interval  string         `json:"interval"`
				MinAge    string         `json:"min_age"`
				NextCheck time.Time      `json:"next_check"`
				State     map[string]any `json:"state"`
			} `json:"auto"`
		}
		if err := adminCall("GET", "/api/pricing", "", &st); err == nil {
			a := st.Auto
			fmt.Printf("auto     enabled=%v every %s, releases older than %s · next check %s\n", a.Enabled, a.Interval, a.MinAge, a.NextCheck.Local().Format("Jan 2 15:04"))
			fmt.Printf("last     %v (%v)\n", a.State["last_result"], a.State["last_check"])
			if p, ok := a.State["pending"].(map[string]any); ok {
				fmt.Printf("HELD     %v needs review: %v\n         accept with `apx pricing accept`\n", p["tag"], p["reasons"])
			}
		}
	case "check", "accept", "rollback":
		var out struct {
			Error string         `json:"error"`
			State map[string]any `json:"state"`
		}
		if err := adminCall("POST", "/api/pricing/"+args[0], "{}", &out); err != nil {
			return die(err)
		}
		fmt.Println(out.State["last_result"])
		if out.Error != "" {
			return die(fmt.Errorf("%s", out.Error))
		}
		if p, ok := out.State["pending"].(map[string]any); ok && args[0] == "check" {
			fmt.Printf("held for review: %v\n", p["reasons"])
		}
	case "show":
		if len(args) < 2 {
			return die(fmt.Errorf("usage: apx pricing show <model>"))
		}
		pt, err := loadPricing()
		if err != nil {
			return die(err)
		}
		found := false
		if args[1] == store.CodexAutoReview {
			fmt.Println("codex-auto-review costs $0 with a ChatGPT login and does not count toward subscription limits.")
			found = true
		}
		for _, prov := range []string{"anthropic", "openai"} {
			if e := pt.Lookup(prov, args[1]); e != nil {
				found = true
				b, _ := json.MarshalIndent(e.PerMillion(), "", "  ")
				fmt.Printf("%s (USD per 1M tokens)\n", b)
				ex := pt.Cost(prov, usage.Usage{Model: args[1], InputTokens: 1000, CacheReadTokens: 50000, CacheWrite5mTokens: 5000, OutputTokens: 1000})
				fmt.Printf("example: 1K input + 50K cache read + 5K cache write + 1K output = %s\n", money(ex.USD))
			}
		}
		if !found {
			return die(fmt.Errorf("no price for %q", args[1]))
		}
	case "update":
		fs := flag.NewFlagSet("pricing update", flag.ExitOnError)
		tag := fs.String("tag", "", "LiteLLM release tag to pin (default: newest stable release older than --min-age)")
		minAge := fs.Duration("min-age", 72*time.Hour, "only auto-select releases at least this old")
		dry := fs.Bool("dry-run", false, "show the diff without writing")
		out := fs.String("out", filepath.Join(paths.Root(), "internal", "pricing", "data"), "snapshot directory")
		fs.Parse(args[1:])
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := pricing.Update(ctx, pricing.UpdateOptions{Tag: *tag, MinAge: *minAge, OutDir: *out, DryRun: *dry}, os.Stdout); err != nil {
			return die(err)
		}
	case "reprice":
		body := `{"all":false}`
		if len(args) > 1 && args[1] == "--all" {
			body = `{"all":true}`
		}
		var r map[string]any
		if err := adminCall("POST", "/api/pricing/reprice", body, &r); err != nil {
			return die(err)
		}
		fmt.Println("repriced:", r)
	default:
		return die(fmt.Errorf("unknown pricing subcommand %q", args[0]))
	}
	return 0
}

func loadPricing() (*pricing.Table, error) {
	return pricing.Load(pricing.LoadOptions{
		RuntimeSnapshot:  filepath.Join(paths.PricingDir(), "litellm.json"),
		RuntimeOverrides: paths.PricingOverridesFile(),
	})
}

// adminCall makes an authenticated dashboard-API call to the local proxy (starting it if needed).
func adminCall(method, path, body string, out any) error {
	t, err := launcher.Resolve()
	if err != nil {
		return err
	}
	if _, err := launcher.EnsureServer(t); err != nil {
		return err
	}
	tok, err := adminToken()
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(method, t.BaseURL+path, strings.NewReader(body))
	req.Header.Set("X-Cap-Admin", tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 4 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	return nil
}
