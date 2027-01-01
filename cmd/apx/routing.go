package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
apx routing apply FILE                  validate and save
apx routing preview claude|codex [--project DIR] [--account NAME] [--model MODEL]
                    [--print] [--fast] [--exhausted] [--rules FILE] [--json]
Use - for standard input. Preview uses local usage and never sends a model request.
`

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
	case (args[0] == "check" || args[0] == "apply") && len(args) == 2:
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
		if _, err := launcher.Health(t.BaseURL); err == nil {
			if err := postRules(t.BaseURL+"/api/routing", d.AdminToken, rules, nil); err != nil {
				return die(err)
			}
		} else if err := ks.Update(func(d *keystore.Data) error { d.Rules = rules; return nil }); err != nil {
			return die(err)
		}
		fmt.Println("Saved routing rules")
		return 0
	}
	fs := flag.NewFlagSet("routing preview", flag.ContinueOnError)
	project := fs.String("project", ".", "working directory")
	account := fs.String("account", "", "override the start section")
	model := fs.String("model", "", "model to check")
	once := fs.Bool("print", false, "simulate claude -p")
	fast := fs.Bool("fast", false, "simulate Claude fast mode")
	exhausted := fs.Bool("exhausted", false, "simulate reaching the selected login's limit with current API balances")
	file := fs.String("rules", "", "preview another rules file")
	asJSON := fs.Bool("json", false, "print the decision as JSON")
	if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 {
		fmt.Fprint(os.Stderr, routingUsage)
		return 2
	}
	dir, err := filepath.Abs(*project)
	if err != nil {
		return die(err)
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
	if err := postRules(t.BaseURL+"/api/routing/preview?"+q.Encode(), d.AdminToken, rules, &in); err != nil {
		return die(err)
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

func postRules(endpoint, token, rules string, out any) error {
	body, err := json.Marshal(map[string]string{"rules": rules})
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
