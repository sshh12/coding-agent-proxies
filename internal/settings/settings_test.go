package settings

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

var now = time.Date(2026, 12, 21, 22, 5, 9, 0, time.UTC)

func account(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for n, s := range files {
		p := filepath.Join(dir, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func load(t *testing.T, tool, dir string) *Set {
	t.Helper()
	s, err := Load(tool, dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func read(t *testing.T, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lines(cs []Change) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Name+": "+c.Now+" > "+c.New)
	}
	return strings.Join(out, "\n")
}

func TestCopyClaude(t *testing.T) {
	src := account(t, map[string]string{
		"settings.json": `{"theme":"dark","permissions":{"defaultMode":"auto","allow":["Bash(ls)"]},"autoMemoryEnabled":false,
			"env":{"EDITOR":"vim","ANTHROPIC_API_KEY":"source-key"},"statusLine":{"command":"secret thing"},"cleanupPeriodDays":30}`,
		"CLAUDE.md":               "be brief",
		"skills/pdf/SKILL.md":     "pdf",
		"skills/pdf/run/a.py":     "print(1)",
		"skills/review/SKILL.md":  "new review",
		"skills/synced/x/file.md": "belongs to the login",
		".credentials.json":       "source login",
		"projects/x/memory/a.md":  "a memory",
	})
	dst := account(t, map[string]string{
		"settings.json":          `{"theme":"light","model":"opus","apiKeyHelper":"mine","env":{"ANTHROPIC_API_KEY":"own-key","PAGER":"less"}}`,
		"skills/review/SKILL.md": "old review",
		"skills/only/SKILL.md":   "stays",
		".credentials.json":      "own login",
	})
	a, b := load(t, keystore.ToolClaude, src), load(t, keystore.ToolClaude, dst)
	want := `Permission mode: not set > auto
Permission rules: not set > set
Auto memory: not set > off
Cleanup period days: not set > 30
Environment variables: set > different
Model: opus > not set
Status line: not set > set
Theme: light > dark
CLAUDE.md: not set > set
Skills: 2 > 1 added, 1 different`
	if got := lines(a.Diff(b)); got != want {
		t.Errorf("changes:\n%s\nwant:\n%s", got, want)
	}
	if a.Key() == b.Key() {
		t.Error("different settings, same key")
	}

	backup, err := a.Copy(b, now)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(read(t, dst, "settings.json")), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got["env"], map[string]any{"EDITOR": "vim", "ANTHROPIC_API_KEY": "own-key"}) || got["apiKeyHelper"] != "mine" || got["model"] != nil || got["theme"] != "dark" {
		t.Errorf("settings.json: %v", got)
	}
	for n, want := range map[string]string{"CLAUDE.md": "be brief", "skills/pdf/run/a.py": "print(1)", "skills/review/SKILL.md": "new review", "skills/only/SKILL.md": "stays", ".credentials.json": "own login"} {
		if s := read(t, dst, filepath.FromSlash(n)); s != want {
			t.Errorf("%s: %q", n, s)
		}
	}
	for _, n := range []string{"skills/synced", "projects"} {
		if _, err := os.Stat(filepath.Join(dst, n)); err == nil {
			t.Errorf("%s was copied", n)
		}
	}
	if backup != filepath.Join(dst, BackupDir, "2026-12-21-220509") || !strings.Contains(read(t, backup, "settings.json"), "light") || read(t, backup, "skills", "review", "SKILL.md") != "old review" {
		t.Errorf("backup in %s", backup)
	}
	if b = load(t, keystore.ToolClaude, dst); len(a.Diff(b)) != 0 {
		t.Errorf("still different:\n%s", lines(a.Diff(b)))
	}
	if again, err := a.Copy(b, now); err != nil || again != "" {
		t.Errorf("a second copy replaced something: %q %v", again, err)
	}
	if got := lines(b.Diff(a)); got != "Skills: 2 > 1 added" { // the other way around
		t.Errorf("back: %s", got)
	}
}

// Accounts with equal settings have equal keys, however the file is written and whoever signs in.
func TestSameSettings(t *testing.T) {
	var keys []string
	for _, s := range []string{`{"a":1,"b":{"x":true,"y":[1,2]}}`, "\xef\xbb\xbf{\n \"b\": {\"y\": [1, 2], \"x\": true},\r\n \"a\": 1, \"forceLoginMethod\": \"claudeai\"}", `{"a":1,"b":{"x":true,"y":[1,2]},"env":{"ANTHROPIC_AUTH_TOKEN":"t"}}`} {
		keys = append(keys, load(t, keystore.ToolClaude, account(t, map[string]string{"settings.json": s})).Key())
	}
	keys = append(keys, load(t, keystore.ToolClaude, account(t, map[string]string{"settings.json": `{"a":1}`})).Key())
	if keys[0] != keys[1] || keys[1] != keys[2] || keys[2] == keys[3] {
		t.Error(keys)
	}
	empty, none := load(t, keystore.ToolClaude, account(t, map[string]string{"settings.json": `{}`})), load(t, keystore.ToolClaude, t.TempDir())
	if empty.Key() != none.Key() || len(empty.Diff(none))+len(none.Diff(empty)) != 0 {
		t.Error("an empty file counts as settings")
	}
}

// Without login settings on either side the file is copied as it was written.
func TestCopyKeepsFormatting(t *testing.T) {
	text := "{\n  \"z\": 1,\n  \"a\": \"<b>\"\n}\n"
	src, dst := account(t, map[string]string{"settings.json": text}), t.TempDir()
	if b, err := load(t, keystore.ToolClaude, src).Copy(load(t, keystore.ToolClaude, dst), now); err != nil || b != "" {
		t.Fatal(b, err)
	}
	if got := read(t, dst, "settings.json"); got != text {
		t.Errorf("%q", got)
	}
	if _, err := os.Stat(filepath.Join(dst, BackupDir)); err == nil {
		t.Error("a backup of nothing")
	}
}

func TestBrokenSettingsAreLeftAlone(t *testing.T) {
	for _, s := range []string{`{"a":`, `[]`, `null`, ``} {
		if _, err := Load(keystore.ToolClaude, account(t, map[string]string{"settings.json": s})); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
	if _, err := Load(keystore.ToolClaude, "relative"); err == nil {
		t.Error("a relative folder was accepted")
	}
	// A source without a settings file doesn't clear anyone's.
	dst := account(t, map[string]string{"settings.json": `{"model":"opus"}`})
	if cs := load(t, keystore.ToolClaude, t.TempDir()).Diff(load(t, keystore.ToolClaude, dst)); len(cs) != 0 {
		t.Error(lines(cs))
	}
}

func TestCopyCodex(t *testing.T) {
	src := account(t, map[string]string{
		"config.toml":           "model = \"gpt-6.3-codex\"\napproval_policy = \"never\"\nforced_login_method = \"api\"\nnotify = [\"x\"]\n\n[mcp_servers.git]\ncommand = \"git-mcp\"\nforced_login_method = \"not at the top\"\n",
		"AGENTS.md":             "tests first",
		"rules/default.rules":   "allow",
		"skills/.system/x/S.md": "Codex's own",
		"auth.json":             "source login",
	})
	dst := account(t, map[string]string{"config.toml": "forced_chatgpt_workspace_id = \"w1\"\r\nmodel = \"gpt-6-luna\"\r\n", "auth.json": "own login"})
	a, b := load(t, keystore.ToolCodex, src), load(t, keystore.ToolCodex, dst)
	if got, want := lines(a.Diff(b)), "Approval policy: not set > never\nModel: gpt-6-luna > gpt-6.3-codex\nNotify: not set > set\nThe rest of config.toml: not set > set\nAGENTS.md: not set > set\nRules: not set > 1 added"; got != want {
		t.Errorf("changes:\n%s\nwant:\n%s", got, want)
	}
	if _, err := a.Copy(b, now); err != nil {
		t.Fatal(err)
	}
	want := "forced_chatgpt_workspace_id = \"w1\"\nmodel = \"gpt-6.3-codex\"\napproval_policy = \"never\"\nnotify = [\"x\"]\n\n[mcp_servers.git]\ncommand = \"git-mcp\"\nforced_login_method = \"not at the top\"\n"
	if got := read(t, dst, "config.toml"); got != want {
		t.Errorf("config.toml:\n%s", got)
	}
	if b = load(t, keystore.ToolCodex, dst); a.Key() != b.Key() || read(t, dst, "auth.json") != "own login" {
		t.Error("still different, or the login changed")
	}
	if _, err := a.Copy(load(t, keystore.ToolClaude, t.TempDir()), now); err == nil {
		t.Error("copied from Codex to Claude")
	}
}

// Skills are often links to a folder that several programs share.
func TestLinkedSkill(t *testing.T) {
	shared := account(t, map[string]string{"SKILL.md": "shared"})
	src := account(t, map[string]string{"skills/own/SKILL.md": "own"})
	link := filepath.Join(src, "skills", "linked")
	if runtime.GOOS == "windows" { // a junction: links there need special rights
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, shared).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	} else if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if _, err := load(t, keystore.ToolClaude, src).Copy(load(t, keystore.ToolClaude, dst), now); err != nil {
		t.Fatal(err)
	}
	if read(t, dst, "skills", "linked", "SKILL.md") != "shared" {
		t.Error("the linked skill wasn't copied")
	}
}

func TestMissing(t *testing.T) {
	src := account(t, map[string]string{"settings.json": `{"enabledPlugins":{"a@m":true,"b@m":true,"off@m":false}}`, ".claude.json": `{"mcpServers":{"github":{},"linear":{}}}`})
	dst := account(t, map[string]string{"plugins/installed_plugins.json": `{"version":2,"plugins":{"a@m":[]}}`, ".claude.json": `{"mcpServers":{"linear":{}},"userID":"u"}`})
	servers, plugins := load(t, keystore.ToolClaude, src).Missing(load(t, keystore.ToolClaude, dst))
	if !reflect.DeepEqual(servers, []string{"github"}) || !reflect.DeepEqual(plugins, []string{"b@m"}) {
		t.Error(servers, plugins)
	}
}

func TestTitle(t *testing.T) {
	for k, want := range map[string]string{"remoteControlAtStartup": "Remote control at startup", "approval_policy": "Approval policy", "enableMCPServers": "Enable MCP servers", "model": "Model", "useMCP": "Use MCP"} {
		if got := title(k); got != want {
			t.Errorf("%s: %q", k, got)
		}
	}
}
