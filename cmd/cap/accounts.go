package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/launcher"
	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
)

const accountsUsage = `cap accounts                    list your Claude and Codex plans, in order of preference
cap accounts detect             add every Claude and Codex login found in your home folder
cap accounts add --tool claude|codex --id ID --name NAME --dir DIR [--aliases a,b] [--first]
cap accounts rename ACCOUNT NAME [--aliases a,b]
cap accounts remove ACCOUNT     forget an account (its login and files stay where they are)
`

func aliasFlag(fs *flag.FlagSet, dest *[]string) {
	fs.Func("aliases", "comma-separated account aliases", func(value string) error {
		*dest = []string{}
		for _, alias := range strings.Split(value, ",") {
			if name := strings.TrimSpace(alias); name != "" {
				*dest = append(*dest, name)
			}
		}
		return nil
	})
}

func cmdAccounts(args []string) int {
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return die(err)
	}
	if len(args) == 0 {
		return listAccounts(ks)
	}
	switch args[0] {
	case "list":
		return listAccounts(ks)
	case "detect":
		added, err := launcher.DetectAccounts(ks)
		if err != nil {
			return die(err)
		}
		if len(added) == 0 {
			fmt.Println("No new logins found")
		}
		for _, s := range added {
			fmt.Printf("Added %s (%s)\n", s.ID, s.Dir)
		}
		return listAccounts(ks)
	case "add":
		fs := flag.NewFlagSet("accounts add", flag.ExitOnError)
		var s keystore.Subscription
		fs.StringVar(&s.Tool, "tool", "", "claude or codex")
		fs.StringVar(&s.ID, "id", "", "short id, e.g. alt")
		fs.StringVar(&s.Name, "name", "", "name shown on cards")
		aliasFlag(fs, &s.Aliases)
		fs.StringVar(&s.Dir, "dir", "", "the CLI's config folder for this login")
		first := fs.Bool("first", false, "put it before the other accounts")
		fs.Parse(args[1:])
		if s.Dir != "" {
			if s.Dir, err = filepath.Abs(s.Dir); err != nil {
				return die(err)
			}
		}
		if err := ks.Update(func(d *keystore.Data) error {
			if *first {
				d.Subscriptions = append([]keystore.Subscription{s}, d.Subscriptions...)
			} else {
				d.Subscriptions = append(d.Subscriptions, s)
			}
			return nil
		}); err != nil {
			return die(err)
		}
		return listAccounts(ks)
	case "rename":
		if len(args) < 3 {
			break
		}
		fs := flag.NewFlagSet("accounts rename", flag.ExitOnError)
		var aliases []string
		aliasFlag(fs, &aliases)
		fs.Parse(args[3:])
		if err := ks.Update(func(d *keystore.Data) error {
			found, err := launcher.FindAccount(d.Subscriptions, args[1])
			if err != nil {
				return err
			}
			s := d.Sub(found.ID)
			s.Name = args[2]
			if aliases != nil {
				s.Aliases = aliases
			}
			return nil
		}); err != nil {
			return die(err)
		}
		return listAccounts(ks)
	case "remove":
		if len(args) != 2 {
			break
		}
		if err := ks.Update(func(d *keystore.Data) error {
			found, err := launcher.FindAccount(d.Subscriptions, args[1])
			if err != nil {
				return err
			}
			d.Subscriptions = slices.DeleteFunc(d.Subscriptions, func(s keystore.Subscription) bool { return s.ID == found.ID })
			return nil
		}); err != nil {
			return die(err)
		}
		return listAccounts(ks)
	}
	fmt.Fprint(os.Stderr, accountsUsage)
	return 2
}

func listAccounts(ks *keystore.Store) int {
	d := ks.Data()
	if len(d.Subscriptions) == 0 {
		fmt.Println("No accounts yet. To add the Claude and Codex logins on this computer, run `cap accounts detect`")
		return 0
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tALIASES\tTOOL\tLOGIN\tFOLDER")
	for _, tool := range []string{keystore.ToolClaude, keystore.ToolCodex} {
		cur := d.CurrentSub(tool)
		for _, s := range d.Subs(tool) {
			id := s.ID
			if s.ID == cur.ID {
				id += " *"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", id, s.Name, strings.Join(s.Aliases, ", "), s.Tool, loginState(s), s.Dir)
		}
	}
	w.Flush()
	fmt.Println("* claude-auto and codex-auto start on this account. To change it, run `cap use ACCOUNT`")
	return 0
}

func loginState(s keystore.Subscription) string {
	l, err := plan.ReadLogin(s.Tool, s.Dir)
	switch {
	case errors.Is(err, plan.ErrNoLogin):
		return "not signed in"
	case errors.Is(err, plan.ErrAPIKey):
		return "API key"
	case err != nil:
		return "unreadable"
	case !l.SignInBefore.IsZero() && time.Now().After(l.SignInBefore):
		return "ended, sign in again"
	case l.Plan != "":
		return l.Plan
	}
	return "signed in"
}

func cmdUse(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: cap use ACCOUNT")
		return 2
	}
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return die(err)
	}
	if err := ks.Update(func(d *keystore.Data) error {
		s, err := launcher.FindAccount(d.Subscriptions, args[0])
		if err != nil {
			return err
		}
		return d.SetCurrent(s.Tool, s.ID)
	}); err != nil {
		return die(err)
	}
	return listAccounts(ks)
}
