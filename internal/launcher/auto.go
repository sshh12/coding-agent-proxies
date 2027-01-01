package launcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/buildinfo"
	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/proxy"
	"github.com/sshh12/coding-agent-proxies/internal/server"
)

// The launcher picks a login before starting the CLI. It copies a conversation
// to the subscription offered by offer_on_exit only after confirmation.
type autoTool struct {
	tool, command, bin, binEnv, homeEnv string
	subcommands                         map[string]bool // run as they are, on the chosen account
	launch                              func(s *session, sub keystore.Subscription, blob proxy.Launch, args []string) ([]string, []string)
	resume                              func(id string, args []string) []string
}

var claudeAuto = autoTool{
	tool: keystore.ToolClaude, command: "apx claude", bin: "claude", binEnv: "CAP_CLAUDE_BIN", homeEnv: "CLAUDE_CONFIG_DIR",
	subcommands: claudeSubcommands,
	launch: func(s *session, sub keystore.Subscription, l proxy.Launch, args []string) ([]string, []string) {
		headers := append(inheritedHeaders(), proxy.HdrAuto+": "+proxy.EncodeLaunch(l), proxy.HdrClient+": claude-code")
		env := envWithout(append([]string{"CLAUDE_CONFIG_DIR"}, claudeEnvDrop...)...)
		return args, append(env, "ANTHROPIC_BASE_URL="+s.target.BaseURL+"/anthropic", "ANTHROPIC_CUSTOM_HEADERS="+strings.Join(headers, "\n"))
	},
	resume: func(id string, args []string) []string {
		return append(keepFlags(args, claudeKeep), "--resume", id)
	},
}

var codexAuto = autoTool{
	tool: keystore.ToolCodex, command: "apx codex", bin: "codex", binEnv: "CAP_CODEX_BIN", homeEnv: "CODEX_HOME",
	subcommands: withLogin(codexPassthrough),
	launch: func(s *session, sub keystore.Subscription, l proxy.Launch, args []string) ([]string, []string) {
		// Uncompressed requests, so apx can see which model they ask for.
		flags := append(CodexOverrides(s.target.BaseURL, l), "-c", "features.enable_request_compression=false")
		return append(flags, args...), envWithout("CODEX_HOME", "CODEX_API_KEY", "OPENAI_BASE_URL")
	},
	resume: func(id string, args []string) []string {
		return append(append([]string{"resume"}, keepFlags(args, codexKeep)...), id)
	},
}

func withLogin(m map[string]bool) map[string]bool {
	out := map[string]bool{"login": true, "logout": true}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// RunClaudeAuto and RunCodexAuto accept the arguments following the tool name.
func RunClaudeAuto(args []string) int { return runAuto(claudeAuto, args) }
func RunCodexAuto(args []string) int  { return runAuto(codexAuto, args) }

func runAuto(t autoTool, args []string) int {
	prog = t.command
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--account=" || arg == "--account" && (i+1 == len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "--")) {
			return fail("--account needs an account name or alias")
		}
	}
	want, args := takeFlag(args, "--account")
	s, args, err := newSession(t.tool, keystore.ProviderOf(t.tool), args)
	if err != nil {
		return fail("%v", err)
	}
	if !s.target.Local {
		return fail("this only works with the local proxy, but CAP_URL points somewhere else. Unset it and try again")
	}
	bin, err := findBin(t.bin, t.binEnv)
	if err != nil {
		return fail("%v", err)
	}
	cmd, _ := firstCommand(t, args)
	if t.subcommands[cmd] && want == "" {
		// Account management (especially logout) should target the native CLI
		// environment unless an account was explicitly requested.
		return run(bin, args, os.Environ())
	}
	sub, subs, err := launchAccounts(t, want)
	if err != nil {
		return fail("%v", err)
	}
	if t.subcommands[cmd] {
		if err := os.MkdirAll(sub.Dir, 0o700); err != nil {
			return fail("%v", err)
		}
		return run(bin, args, append(envWithout(t.homeEnv), homeVar(t, sub)...))
	}
	h, err := EnsureServer(s.target)
	if err != nil {
		return fail("%v", err)
	}
	if h.Version != buildinfo.String() {
		say("The local proxy is an older or newer version (%s) than this command (%s). Run `apx restart` to match them", h.Version, buildinfo.String())
	}
	interactive := isTerminal(os.Stdin) && isTerminal(os.Stdout) && isTerminal(os.Stderr) && !printMode(t, args)

	s.mode = "interactive"
	if printsAnswer(t, args) {
		s.mode = "print"
	} else if t.tool == keystore.ToolCodex && printMode(t, args) {
		s.mode = "exec"
	}

	s.model, _ = takeFlag(args, "--model")
	if t.tool == keystore.ToolCodex {
		if model, _ := takeFlag(args, "-m"); model != "" {
			s.model = model
		}
		dir, _ := takeFlag(args, "--cd")
		if short, _ := takeFlag(args, "-C"); short != "" {
			dir = short
		}
		if dir != "" {
			if abs, err := filepath.Abs(dir); err == nil {
				s.cwd = abs
			}
		}
	}
	id := resumeID(t, args)
	s.resume = id == "" && resumesUnnamed(t, args)
	if want == "" && id != "" {
		sub = resumeOwner(t, subs, id)
	}
	in, err := startInfo(s, sub)
	if err != nil {
		return fail("%v", err)
	}
	sub, ok := find(subs, in.Account)
	if !ok {
		return fail("the selected account changed, try again")
	}
	if err := os.MkdirAll(sub.Dir, 0o700); err != nil {
		return fail("%v", err)
	}
	// Copy between login directories only by explicit request or confirmed switch on exit.
	if want != "" {
		if id != "" {
			bringSession(t, subs, sub, id)
		} else if s.resume {
			refreshSessions(t, subs, sub)
		}
	}

	for {
		checkSetup(t, sub)
		announce(sub, in)
		l := proxy.Launch{Mode: s.mode, Token: s.target.Token, Run: s.runID, Cwd: s.cwd, Client: clientName(t), Sub: sub.ID, Ask: interactive}
		cmdArgs, env := t.launch(s, sub, l, args)
		env = append(append(env, homeVar(t, sub)...), noProxy()...)
		stop := keepServer(s.target, 2*time.Second)
		code := run(bin, cmdArgs, env)
		stop()
		s.autoSummary(sub)

		if !interactive {
			return code
		}
		in, err = autoInfo(s, sub, s.runID)
		if err != nil || in.Other == "" || in.Session == "" {
			return code
		}
		other, ok := find(savedAccounts(t.tool), in.Other) // read again: it may be new
		if !ok {
			return code
		}
		if in.Spent != "" {
			fmt.Fprintln(os.Stderr, in.Spent+".")
		}
		fmt.Fprintf(os.Stderr, "%s has included usage left (%.0f%% used).\n", other.Name, in.OtherUsed)
		if ask(fmt.Sprintf("Press s to continue this conversation on %s, or any other key to quit: ", other.Name)) != 's' {
			return code
		}
		if _, err := CarrySession(t.tool, sub.Dir, other.Dir, in.Session); err != nil {
			return fail("couldn't move the conversation: %v", err)
		}
		args = t.resume(in.Session, args)
		sub, s.runID = other, newRunID()
		in, err = startInfo(s, sub)
		if err != nil {
			return fail("%v", err)
		}
	}
}

func clientName(t autoTool) string {
	if t.tool == keystore.ToolCodex {
		return "codex"
	}
	return "claude-code"
}

// launchAccounts resolves only explicit overrides. The server evaluates start rules.
func launchAccounts(t autoTool, want string) (keystore.Subscription, []keystore.Subscription, error) {
	var none keystore.Subscription
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return none, nil, err
	}
	d := ks.Data()
	if len(d.Subs(t.tool)) == 0 {
		if _, err := DetectAccounts(ks); err != nil {
			return none, nil, err
		}
		d = ks.Data()
	}
	subs := d.Subs(t.tool)
	if len(subs) == 0 {
		return none, nil, fmt.Errorf("no %s login found. Run %s and sign in, then try again", t.bin, t.bin)
	}
	if want != "" {
		s, err := FindAccount(subs, want)
		return s, subs, err
	}
	return none, subs, nil
}

func savedAccounts(tool string) []keystore.Subscription {
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return nil
	}
	d := ks.Data()
	return d.Subs(tool)
}

func find(subs []keystore.Subscription, id string) (keystore.Subscription, bool) {
	for _, s := range subs {
		if s.ID == id {
			return s, true
		}
	}
	return keystore.Subscription{}, false
}

// FindAccount accepts an account alias or display name.
func FindAccount(subs []keystore.Subscription, name string) (keystore.Subscription, error) {
	var none keystore.Subscription
	var named, all []string
	var found keystore.Subscription
	for _, s := range subs {
		if strings.EqualFold(name, s.ID) {
			return s, nil
		}
		if strings.EqualFold(name, s.Name) || s.HasAlias(name) {
			found, named = s, append(named, s.ID)
		}
		all = append(all, fmt.Sprintf("%s (%s)", s.Name, strings.Join(s.Aliases, ", ")))
	}
	switch len(named) {
	case 1:
		return found, nil
	case 0:
		return none, fmt.Errorf("no account called %q. Your accounts: %s", name, strings.Join(all, ", "))
	}
	return none, fmt.Errorf("%q could be %s. Your accounts: %s", name, strings.Join(named, " or "), strings.Join(all, ", "))
}

func userHome() string { h, _ := os.UserHomeDir(); return h }

// homeVar points the CLI at an account's folder. The default folder is left unset: Claude
// Code keeps part of its state in a different place when the variable is present.
func homeVar(t autoTool, sub keystore.Subscription) []string {
	if keystore.NormPath(sub.Dir) == keystore.NormPath(filepath.Join(userHome(), "."+t.bin)) {
		return nil
	}
	return []string{t.homeEnv + "=" + sub.Dir}
}

func autoInfo(s *session, sub keystore.Subscription, run string) (server.AutoInfo, error) {
	var in server.AutoInfo
	q := url.Values{"tool": {s.tool}, "cwd": {s.cwd}, "model": {s.model}, "sub": {sub.ID}, "run": {run}}
	if s.resume && sub.ID == "" {
		q.Set("resume", "1")
	}
	q.Set("mode", s.mode)
	err := getJSON(s.target, "/api/auto?"+q.Encode(), &in)
	if err == nil && (in.Account == "" || sub.ID != "" && sub.ID != in.Account) {
		err = errors.New("the proxy did not confirm the selected account")
	}
	return in, err
}

// startInfo is autoInfo before a run. Without an answer nothing says what would pay, and a
// proxy from before this command existed would bill everything to the API key.
func startInfo(s *session, sub keystore.Subscription) (server.AutoInfo, error) {
	in, err := autoInfo(s, sub, "")
	var denied policyRefusal
	if err != nil && !errors.As(err, &denied) { // it takes a second to notice an account that was just added
		time.Sleep(1200 * time.Millisecond)
		in, err = autoInfo(s, sub, "")
	}
	if err != nil && !errors.As(err, &denied) {
		err = fmt.Errorf("the local proxy can't start this session (%w). Run `apx restart`, then try again", err)
	}
	return in, err
}

func announce(sub keystore.Subscription, in server.AutoInfo) {
	msg := strings.Join(in.Payments, ", then ")
	if msg == "" {
		msg = "no eligible payment source"
	}
	if in.Spent != "" {
		msg = in.Spent + ". " + msg
	}
	if len(in.Payments) < 2 && len(in.Skipped) > 0 {
		msg += " (" + strings.Join(in.Skipped, ", ") + ")"
	}
	say("Using %s: %s", sub.Name, msg)
}

// checkSetup warns about things that would quietly bypass the local proxy.
func checkSetup(t autoTool, sub keystore.Subscription) {
	switch _, err := plan.ReadLogin(t.tool, sub.Dir); {
	case errors.Is(err, plan.ErrNoLogin):
		warn("%s isn't signed in yet. Sign in when %s asks", sub.Name, t.bin)
	case errors.Is(err, plan.ErrAPIKey):
		warn("%s is signed in with an API key instead of a subscription, so everything is billed to that key", sub.Name)
	}
	if t.tool != keystore.ToolClaude {
		return
	}
	b, err := os.ReadFile(filepath.Join(sub.Dir, "settings.json"))
	if err != nil {
		return
	}
	var st struct {
		Env    map[string]any `json:"env"`
		Helper string         `json:"apiKeyHelper"`
	}
	if json.Unmarshal(b, &st) != nil {
		return
	}
	for _, k := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_CUSTOM_HEADERS", "CLAUDE_CODE_OAUTH_TOKEN"} {
		if _, ok := st.Env[k]; ok {
			warn("%s sets %s, so this account skips the local proxy: no switching to your API budgets and no tracking", filepath.Join(sub.Dir, "settings.json"), k)
		}
	}
	if st.Helper != "" {
		warn("%s sets apiKeyHelper, so your subscription won't be used", filepath.Join(sub.Dir, "settings.json"))
	}
}

func (s *session) autoSummary(sub keystore.Subscription) {
	if quiet() || !isTerminal(os.Stderr) {
		return
	}
	var out struct {
		By []struct {
			Name     string  `json:"name"`
			Requests int64   `json:"requests"`
			Cost     float64 `json:"cost_usd"`
			Value    float64 `json:"value_usd"`
		} `json:"by_billing"`
	}
	if getJSON(s.target, "/api/runs/"+s.runID, &out) != nil || len(out.By) == 0 {
		return
	}
	var parts []string
	for _, g := range out.By {
		p := fmt.Sprintf("%s, %d requests", g.Name, g.Requests)
		if g.Cost > 0 {
			p += ", " + usd(g.Cost)
		} else if g.Value > 0 {
			p += fmt.Sprintf(" (%s at API prices)", usd(g.Value))
		}
		parts = append(parts, p)
	}
	say("This session on %s: %s", sub.Name, strings.Join(parts, " · "))
}

// ---- arguments --------------------------------------------------------------------------

func takeFlag(args []string, name string) (string, []string) {
	val := ""
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--": // everything after it belongs to the CLI
			return val, append(rest, args[i:]...)
		case args[i] == name && i+1 < len(args):
			val = args[i+1]
			i++
		case strings.HasPrefix(args[i], name+"="):
			val = strings.TrimPrefix(args[i], name+"=")
		default:
			rest = append(rest, args[i])
		}
	}
	return val, rest
}

// firstCommand is the CLI's own command in an argument list ("exec", "mcp"), and what
// follows it. Without one it can be the prompt. Codex allows options before it.
func firstCommand(t autoTool, args []string) (string, []string) {
	if t.tool == keystore.ToolCodex {
		return codexCommand(args)
	}
	if len(args) == 0 {
		return "", nil
	}
	return args[0], args[1:]
}

func codexCommand(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		if !strings.HasPrefix(args[i], "-") {
			return args[i], args[i+1:]
		}
		n := codexKeep[args[i]]
		if n == 0 {
			n = codexValues[args[i]]
		}
		i += values(args[i+1:], n)
	}
	return "", nil
}

// values counts how many of the next arguments belong to an option that takes n of them,
// -1 = as many as follow.
func values(args []string, n int) int {
	i := 0
	for ; i != n && i < len(args) && (n > 0 || !strings.HasPrefix(args[i], "-")); i++ {
	}
	return i
}

// printsAnswer reports whether this is `claude -p`, which a plan's monthly API credit covers.
func printsAnswer(t autoTool, args []string) bool {
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[:i]
	}
	return t.tool == keystore.ToolClaude && printMode(t, args) && (slices.Contains(args, "-p") || slices.Contains(args, "--print"))
}

// printMode reports whether nobody can be asked anything: the CLI runs once and exits.
func printMode(t autoTool, args []string) bool {
	cmd, _ := firstCommand(t, args)
	if t.tool == keystore.ToolCodex && (cmd == "exec" || cmd == "e" || cmd == "review" || strings.HasSuffix(cmd, "-server")) {
		return true
	}
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "-h", "--help", "-V", "-v", "--version":
			return true
		case "-p", "--print", "--bg", "--background":
			if t.tool == keystore.ToolClaude {
				return true
			}
		}
	}
	return false
}

// Flags worth keeping when a conversation is reopened: name -> number of values, -1 = as
// many as follow. Prompts and session choices are left out on purpose.
var claudeKeep = map[string]int{
	"--model": 1, "--effort": 1, "--permission-mode": 1, "--settings": 1, "--setting-sources": 1, "--agent": 1, "--agents": 1,
	"--append-system-prompt": 1, "--system-prompt": 1, "--fallback-model": 1, "--autocompact": 1, "--add-dir": -1, "--mcp-config": -1,
	"--allowedTools": -1, "--allowed-tools": -1, "--disallowedTools": -1, "--disallowed-tools": -1, "--plugin-dir": 1, "--tools": -1,
	"--dangerously-skip-permissions": 0, "--allow-dangerously-skip-permissions": 0, "--strict-mcp-config": 0, "--chrome": 0, "--no-chrome": 0,
	"--restricted": 0, "--safe-mode": 0, "--system-prompt-file": 1, "--append-system-prompt-file": 1,
	"--ide": 0, "--verbose": 0, "--brief": 0, "--disable-slash-commands": 0, "--ax-screen-reader": 0,
}

var codexKeep = map[string]int{
	"-m": 1, "--model": 1, "-p": 1, "--profile": 1, "-s": 1, "--sandbox": 1, "-a": 1, "--ask-for-approval": 1, "-c": 1, "--config": 1,
	"-C": 1, "--cd": 1, "--add-dir": 1, "--enable": 1, "--disable": 1, "--search": 0, "--full-auto": 0,
	"--dangerously-bypass-approvals-and-sandbox": 0, "--yolo": 0, "--no-alt-screen": 0, "--strict-config": 0,
}

// codexValues are the other Codex options that take values.
var codexValues = map[string]int{
	"-i": -1, "--image": -1, "--remote": 1, "--remote-auth-token-env": 1, "--env": 1, "--local-provider": 1,
	"--thread-source": 1, "--cyber-access-program": 1, "--output-schema": 1, "--color": 1, "-o": 1, "--output-last-message": 1,
}

func keepFlags(args []string, keep map[string]int) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		name, _, joined := strings.Cut(args[i], "=")
		n, ok := keep[name]
		if !ok {
			continue
		}
		out = append(out, args[i])
		if joined {
			continue
		}
		n = values(args[i+1:], n)
		out = append(out, args[i+1:i+1+n]...)
		i += n
	}
	return out
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// codexResumes reports whether the arguments reopen a conversation, and what follows the
// command that does.
func codexResumes(args []string) ([]string, bool) {
	cmd, rest := codexCommand(args)
	if cmd == "exec" || cmd == "e" {
		cmd, rest = codexCommand(rest)
	}
	if cmd != "resume" && cmd != "fork" {
		return nil, false
	}
	return rest, true
}

// resumesUnnamed reports whether the arguments continue a conversation without saying which
// by id: the latest one, one picked from a list, or one by name.
func resumesUnnamed(t autoTool, args []string) bool {
	if resumeID(t, args) != "" {
		return false
	}
	if t.tool == keystore.ToolCodex {
		_, ok := codexResumes(args)
		return ok
	}
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		switch name {
		case "--":
			return false
		case "-c", "--continue", "-r", "--resume", "--from-pr":
			return true
		}
	}
	return false
}

// resumeID is the conversation id an argument list asks to resume, if it names one.
func resumeID(t autoTool, args []string) string {
	if t.tool == keystore.ToolCodex {
		rest, _ := codexResumes(args)
		for _, a := range rest {
			if uuidRe.MatchString(a) {
				return a
			}
		}
		return ""
	}
	for i, a := range args {
		if a == "--" {
			break
		}
		if v, ok := strings.CutPrefix(a, "--resume="); ok && uuidRe.MatchString(v) {
			return v
		}
		if (a == "--resume" || a == "-r") && i+1 < len(args) && uuidRe.MatchString(args[i+1]) {
			return args[i+1]
		}
	}
	return ""
}

// A named resume belongs to the most recently updated copy, even if that
// login has run out. Only live payment rules apply to the resumed session.
func resumeOwner(t autoTool, subs []keystore.Subscription, id string) keystore.Subscription {
	var owner keystore.Subscription
	var newest time.Time
	for _, sub := range subs {
		for _, file := range sessionFiles(t.tool, sub.Dir, id) {
			if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() && info.ModTime().After(newest) {
				owner, newest = sub, info.ModTime()
			}
		}
	}
	return owner
}

// bringSession makes sure this account has the latest version of a conversation, which may
// have been started or continued on another one.
func bringSession(t autoTool, subs []keystore.Subscription, sub keystore.Subscription, id string) {
	for _, o := range subs {
		if o.ID == sub.ID || len(sessionFiles(t.tool, o.Dir, id)) == 0 {
			continue
		}
		copied, err := CarrySession(t.tool, o.Dir, sub.Dir, id)
		switch {
		case errors.Is(err, errDiverged):
			warn("this conversation also went on separately on %s, and that part isn't here. To open that version, run this again with --account %s", o.Name, o.ID)
		case err != nil:
			warn("couldn't copy this conversation from %s: %v", o.Name, err)
		case copied:
			say("Copied the latest version of this conversation from %s", o.Name)
		}
	}
}

// ---- finding accounts --------------------------------------------------------------------

// DetectAccounts adds every Claude and Codex login folder in the home directory that apx
// doesn't know yet, and returns what it added. A folder whose name doesn't make an id
// (".claude-alt - Copy") is most likely a copy of a login that is already there: skipped.
func DetectAccounts(ks *keystore.Store) ([]keystore.Subscription, error) {
	home := userHome()
	var found []keystore.Subscription
	for _, tool := range []string{keystore.ToolClaude, keystore.ToolCodex} {
		dirs, _ := filepath.Glob(filepath.Join(home, "."+tool+"-*"))
		for _, dir := range append(dirs, filepath.Join(home, "."+tool)) {
			if _, err := os.Stat(plan.LoginFile(tool, dir)); err != nil {
				continue
			}
			suffix := strings.TrimPrefix(strings.TrimPrefix(filepath.Base(dir), "."+tool), "-")
			s := keystore.Subscription{ID: tool, Tool: tool, Name: titleWord(tool), Dir: dir}
			if suffix != "" {
				s.ID, s.Name = strings.ToLower(tool+"-"+suffix), titleWord(tool)+" "+titleWord(suffix)
				s.Aliases = []string{suffix}
			}
			found = append(found, s)
		}
	}
	var added []keystore.Subscription
	var skipped []string
	err := ks.Update(func(d *keystore.Data) error {
		for _, s := range found {
			known := false
			for _, o := range d.Subscriptions {
				known = known || o.Tool == s.Tool && keystore.NormPath(o.Dir) == keystore.NormPath(s.Dir)
			}
			if known {
				continue
			}
			if keystore.Slug(s.ID) != s.ID {
				skipped = append(skipped, s.Dir)
				continue
			}
			for base, n := s.ID, 2; d.Sub(s.ID) != nil; n++ {
				s.ID = fmt.Sprintf("%s-%d", base, n)
			}
			d.Subscriptions = append(d.Subscriptions, s)
			added = append(added, s)
		}
		return nil
	})
	for _, dir := range skipped {
		fmt.Fprintf(os.Stderr, "Skipped %s. If it's an account of its own, add it with `apx accounts add`\n", dir)
	}
	return added, err
}

func titleWord(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ask prints a question and waits for one key.
func ask(q string) byte {
	fmt.Fprint(os.Stderr, q)
	time.Sleep(150 * time.Millisecond) // let the CLI's last keystrokes drain
	k := readKey()
	fmt.Fprintln(os.Stderr)
	if k >= 'A' && k <= 'Z' {
		k += 'a' - 'A'
	}
	return k
}
