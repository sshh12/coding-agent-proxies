package launcher

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/proxy"
)

const sid = "0b9f1c52-3c1d-4d8e-9a77-1c2d3e4f5a6b"

func put(t *testing.T, s string, elem ...string) string {
	t.Helper()
	p := filepath.Join(elem...)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func read(t *testing.T, elem ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCarryClaudeSession(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	put(t, "1\n2\n", a, "projects", "C--x", sid+".jsonl")
	put(t, "sub\n", a, "projects", "C--x", sid, "subagents", "agent-1.jsonl")
	put(t, "v1", a, "file-history", sid, "f@v1")
	put(t, "todo", a, "tasks", sid, "1.json")
	put(t, "todo", a, "tasks", sid, "2.json")
	put(t, "", a, "tasks", sid, ".lock")
	put(t, "other", a, "projects", "C--x", "unrelated.jsonl")
	if _, err := CarrySession(keystore.ToolClaude, a, b, sid); err != nil {
		t.Fatal(err)
	}
	if read(t, b, "projects", "C--x", sid+".jsonl") != "1\n2\n" || read(t, b, "projects", "C--x", sid, "subagents", "agent-1.jsonl") != "sub\n" || read(t, b, "file-history", sid, "f@v1") != "v1" {
		t.Error("not everything was copied")
	}
	if _, err := os.Stat(filepath.Join(b, "projects", "C--x", "unrelated.jsonl")); err == nil {
		t.Error("copied another conversation")
	}

	// It went on in b and comes back: a gets the longer version and the newer task.
	put(t, "1\n2\n3\n", b, "projects", "C--x", sid+".jsonl")
	if _, err := os.Stat(filepath.Join(b, "tasks", sid, ".lock")); err == nil {
		t.Error("copied a lock")
	}
	put(t, "done", b, "tasks", sid, "1.json")
	put(t, "3", b, "tasks", sid, ".highwatermark")
	os.Remove(filepath.Join(b, "tasks", sid, "2.json"))
	if _, err := CarrySession(keystore.ToolClaude, b, a, sid); err != nil {
		t.Fatal(err)
	}
	if read(t, a, "projects", "C--x", sid+".jsonl") != "1\n2\n3\n" {
		t.Error("the longer version wasn't taken over")
	}
	if _, err := os.Stat(filepath.Join(a, "tasks", sid, "2.json")); err == nil || read(t, a, "tasks", sid, "1.json") != "done" || read(t, a, "tasks", sid, ".highwatermark") != "3" {
		t.Error("the task list isn't the same", err)
	}
	put(t, "stale", a, "tasks", sid, "1.json")
	if copied, err := CarrySession(keystore.ToolClaude, a, b, sid); copied || err != nil || read(t, b, "tasks", sid, "1.json") != "done" {
		t.Error("nothing was new:", copied, err)
	}
	// The other direction must not cut it short.
	put(t, "1\n", b, "projects", "C--x", sid+".jsonl")
	if _, err := CarrySession(keystore.ToolClaude, b, a, sid); err != nil || read(t, a, "projects", "C--x", sid+".jsonl") != "1\n2\n3\n" {
		t.Error("a longer version was replaced", err)
	}
	// Both went on separately: refuse, change nothing.
	put(t, "1\n2\nX\n", b, "projects", "C--x", sid+".jsonl")
	if _, err := CarrySession(keystore.ToolClaude, b, a, sid); !errors.Is(err, errDiverged) {
		t.Error("diverged conversations:", err)
	}
	if read(t, a, "projects", "C--x", sid+".jsonl") != "1\n2\n3\n" || read(t, b, "projects", "C--x", sid+".jsonl") != "1\n2\nX\n" {
		t.Error("a diverged conversation was changed")
	}
	for _, bad := range []string{"", "*", `..\..\x`, "nope"} {
		if _, err := CarrySession(keystore.ToolClaude, a, b, bad); err == nil {
			t.Errorf("accepted id %q", bad)
		}
	}
	for _, to := range []string{"", "x"} {
		if _, err := CarrySession(keystore.ToolClaude, a, to, sid); err == nil {
			t.Errorf("accepted folder %q", to)
		}
	}
}

func TestCarryCodexSession(t *testing.T) {
	const (
		edited   = "11111111-1111-7111-8111-111111111111" // rollout id after an edit
		parent   = "22222222-2222-7222-8222-222222222222"
		grandpa  = "33333333-3333-7333-8333-333333333333"
		stranger = "44444444-4444-7444-8444-444444444444"
	)
	file := func(id string) string { return "rollout-2026-12-21T10-00-00-" + id + ".jsonl" }
	meta := func(base string) string {
		return `{"type":"session_meta","payload":{"history_base":{"thread_id":"` + base + `","end_ordinal_exclusive":3}}}` + "\nx\n"
	}
	a, b := t.TempDir(), t.TempDir()
	day := filepath.Join("sessions", "2026", "12", "21")
	put(t, meta(parent), a, day, file(sid))
	put(t, meta(sid), a, day, file(sid+"_"+edited))
	put(t, meta(grandpa), a, "archived_sessions", file(parent))
	put(t, "old", a, "sessions", "2026", "12", "01", file(grandpa)+".zst")
	put(t, "other", a, day, file(stranger))
	if copied, err := CarrySession(keystore.ToolCodex, a, b, sid); !copied || err != nil {
		t.Fatal(copied, err)
	}
	for _, f := range []string{filepath.Join(day, file(sid)), filepath.Join(day, file(sid+"_"+edited)), filepath.Join("archived_sessions", file(parent)), filepath.Join("sessions", "2026", "12", "01", file(grandpa)+".zst")} {
		if read(t, a, f) != read(t, b, f) {
			t.Error("not copied:", f)
		}
	}
	if _, err := os.Stat(filepath.Join(b, day, file(stranger))); err == nil {
		t.Error("copied another conversation")
	}

	// A copy that can't be compared is left alone.
	put(t, "packed", b, day, file(stranger)+".zst")
	if _, err := CarrySession(keystore.ToolCodex, a, b, stranger); !errors.Is(err, errCompressed) {
		t.Error("compressed copy:", err)
	}
	put(t, "packed again", a, day, file(stranger)+".zst")
	os.Remove(filepath.Join(a, day, file(stranger)))
	if _, err := CarrySession(keystore.ToolCodex, a, b, stranger); !errors.Is(err, errCompressed) || read(t, b, day, file(stranger)+".zst") != "packed" {
		t.Error("two compressed copies:", err)
	}
	// Half a conversation is worse than none.
	os.Remove(filepath.Join(a, "archived_sessions", file(parent)))
	c := t.TempDir()
	if _, err := CarrySession(keystore.ToolCodex, a, c, sid); err == nil || !strings.Contains(err.Error(), parent) {
		t.Error("missing part:", err)
	}
	if e, _ := os.ReadDir(c); len(e) > 0 {
		t.Error("copied half a conversation")
	}
}

func TestStartRefusal(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(409)
		fmt.Fprint(w, `{"error":"No login matched."}`)
	}))
	defer srv.Close()
	_, err := startInfo(&session{target: Target{BaseURL: srv.URL}}, keystore.Subscription{})
	if err == nil || err.Error() != "No login matched." || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestResumeOwner(t *testing.T) {
	for _, tool := range []autoTool{claudeAuto, codexAuto} {
		a, b := t.TempDir(), t.TempDir()
		subs := []keystore.Subscription{{ID: "a", Dir: a}, {ID: "b", Dir: b}}
		file := filepath.Join("projects", "C--x", sid+".jsonl")
		if tool.tool == keystore.ToolCodex {
			file = filepath.Join("sessions", "2026", "12", "31", "rollout-stamp-"+sid+".jsonl.zst")
		}
		put(t, "latest", b, file)
		if got := resumeOwner(tool, subs, sid); got.ID != "b" {
			t.Fatal(got)
		}
		if _, err := os.Stat(filepath.Join(a, file)); !os.IsNotExist(err) {
			t.Fatal("copied on lookup")
		}
		put(t, "older", a, file)
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(a, file), old, old); err != nil {
			t.Fatal(err)
		}
		if got := resumeOwner(tool, subs, sid); got.ID != "b" {
			t.Fatal(got)
		}
	}
}

// Resuming on the account a conversation came from picks up what was added elsewhere.
func TestBringSession(t *testing.T) {
	a, b, c := t.TempDir(), t.TempDir(), t.TempDir()
	subs := []keystore.Subscription{{ID: "alt", Dir: a}, {ID: "claude", Dir: b}, {ID: "third", Dir: c}}
	name := filepath.Join("projects", "C--x", sid+".jsonl")
	put(t, "1\n", a, name)
	put(t, "1\n2\n", b, name)
	put(t, "1\n2\n3\n", c, name)
	bringSession(claudeAuto, subs, subs[0], sid)
	if read(t, a, name) != "1\n2\n3\n" || read(t, b, name) != "1\n2\n" {
		t.Error("the latest version wasn't brought over")
	}
	put(t, "1\nX\n", c, name)
	bringSession(claudeAuto, subs, subs[0], sid)
	if read(t, a, name) != "1\n2\n3\n" || read(t, c, name) != "1\nX\n" {
		t.Error("a separate version was changed")
	}
}

// `--continue` after a conversation went on under the other account: bring it up to date.
func TestRefreshSessions(t *testing.T) {
	a := keystore.Subscription{ID: "a", Tool: keystore.ToolClaude, Dir: t.TempDir()}
	b := keystore.Subscription{ID: "b", Tool: keystore.ToolClaude, Dir: t.TempDir()}
	const other = "55555555-5555-4555-8555-555555555555"
	put(t, "1\n", a.Dir, "projects", "C--x", sid+".jsonl")
	put(t, "1\n2\n", b.Dir, "projects", "C--x", sid+".jsonl")
	put(t, "mine\n", a.Dir, "projects", "C--x", other+".jsonl")
	put(t, "theirs, longer\n", b.Dir, "projects", "C--x", other+".jsonl")
	put(t, "only there\n", b.Dir, "projects", "C--x", "66666666-6666-4666-8666-666666666666.jsonl")
	then := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(b.Dir, "projects", "C--x", sid+".jsonl"), then, then); err != nil {
		t.Fatal(err)
	}
	refreshSessions(claudeAuto, []keystore.Subscription{a, b}, a)
	if read(t, a.Dir, "projects", "C--x", sid+".jsonl") != "1\n2\n" || read(t, a.Dir, "projects", "C--x", other+".jsonl") != "mine\n" {
		t.Error("not brought up to date, or a separate version was replaced")
	}
	st, _ := os.Stat(filepath.Join(a.Dir, "projects", "C--x", sid+".jsonl"))
	if !st.ModTime().Equal(then) {
		t.Error("the copy would look like the latest conversation:", st.ModTime())
	}
	if m, _ := filepath.Glob(filepath.Join(a.Dir, "projects", "C--x", "*")); len(m) != 2 {
		t.Error(m)
	}
	kept := claudeAuto.resume(sid, []string{"--restricted", "--safe-mode", "--append-system-prompt-file", "x.md", "hello"})
	if fmt.Sprint(kept) != "[--restricted --safe-mode --append-system-prompt-file x.md --resume "+sid+"]" {
		t.Error("restrictions were dropped:", kept)
	}
}

func TestReopenArguments(t *testing.T) {
	got := claudeAuto.resume(sid, []string{"--model", "opus", "fix the bug", "--add-dir", "a", "b", "--effort=high", "-c", "--resume", "old", "--dangerously-skip-permissions", "--session-id", "z"})
	want := []string{"--model", "opus", "--add-dir", "a", "b", "--effort=high", "--dangerously-skip-permissions", "--resume", sid}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("claude: %q", got)
	}
	got = codexAuto.resume(sid, []string{"resume", "-m", "gpt-6-astra", "-c", "x=1", "--last", "do it", "--yolo"})
	want = []string{"resume", "-m", "gpt-6-astra", "-c", "x=1", "--yolo", sid}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("codex: %q", got)
	}
}

func TestAutoArguments(t *testing.T) {
	v, rest := takeFlag([]string{"-p", "--account", "alt", "x", "--", "--account", "y"}, "--account")
	if v != "alt" || !reflect.DeepEqual(rest, []string{"-p", "x", "--", "--account", "y"}) {
		t.Errorf("%q %q", v, rest)
	}
	for _, c := range []struct {
		tool autoTool
		args []string
		want string
	}{
		{claudeAuto, []string{"--resume", sid}, sid}, {claudeAuto, []string{"-r", sid}, sid}, {claudeAuto, []string{"--resume=" + sid}, sid},
		{claudeAuto, []string{"--resume", "my session"}, ""}, {claudeAuto, []string{"-c"}, ""},
		{codexAuto, []string{"resume", sid}, sid}, {codexAuto, []string{"exec", "resume", sid, "go"}, sid}, {codexAuto, []string{"fork", "-m", "x", sid}, sid},
		{codexAuto, []string{"explain " + sid}, ""}, {codexAuto, nil, ""},
		{codexAuto, []string{"-m", "resume", "-i", "a.png", "b.png", "--yolo", "resume", sid}, sid}, {codexAuto, []string{"e", "--color", "never", "resume", sid}, sid},
		{codexAuto, []string{"--", "resume", sid}, ""},
	} {
		if got := resumeID(c.tool, c.args); got != c.want {
			t.Errorf("%s %q: %q", c.tool.command, c.args, got)
		}
	}
	for _, c := range []struct {
		tool    autoTool
		args    []string
		once    bool // runs once and exits
		unnamed bool // continues a conversation it doesn't name by id
	}{
		{claudeAuto, []string{"-p", "hi"}, true, false}, {claudeAuto, []string{"hi"}, false, false}, {claudeAuto, []string{"--version"}, true, false},
		{claudeAuto, []string{"--", "-p"}, false, false}, {claudeAuto, []string{"-c"}, false, true}, {claudeAuto, []string{"--model", "opus", "--resume"}, false, true},
		{claudeAuto, []string{"--resume=my session"}, false, true}, {claudeAuto, []string{"-r", sid}, false, false},
		{codexAuto, []string{"hi"}, false, false}, {codexAuto, nil, false, false}, {codexAuto, []string{"-p", "work"}, false, false},
		{codexAuto, []string{"-m", "x", "exec", "hi"}, true, false}, {codexAuto, []string{"-c", "a=1", "e", "hi"}, true, false}, {codexAuto, []string{"--help"}, true, false},
		{codexAuto, []string{"--model=x", "resume", "--last"}, false, true}, {codexAuto, []string{"fork"}, false, true}, {codexAuto, []string{"resume", sid}, false, false},
	} {
		if got := printMode(c.tool, c.args); got != c.once {
			t.Errorf("%s %q: print mode %v", c.tool.command, c.args, got)
		}
		if got := resumesUnnamed(c.tool, c.args); got != c.unnamed {
			t.Errorf("%s %q: unnamed %v", c.tool.command, c.args, got)
		}
	}
	if cmd, _ := firstCommand(codexAuto, []string{"--profile", "work", "mcp", "list"}); !codexAuto.subcommands[cmd] {
		t.Errorf("command after options: %q", cmd)
	}
}

// A session started inside another one must not pass on that session's headers.
func TestInheritedHeaders(t *testing.T) {
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Team: a\nX-Cap-Auto: outer\r\nx-cap-run: 1\nX-Other: b")
	if got := inheritedHeaders(); !reflect.DeepEqual(got, []string{"X-Team: a", "X-Other: b"}) {
		t.Errorf("%q", got)
	}
	_, env := claudeAuto.launch(&session{}, keystore.Subscription{}, proxy.Launch{Run: "inner"}, nil)
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "ANTHROPIC_CUSTOM_HEADERS="); ok && (strings.Contains(v, "outer") || strings.Count(v, proxy.HdrAuto) != 1) {
			t.Errorf("%q", v)
		}
	}
}

func TestFindAccount(t *testing.T) {
	subs := []keystore.Subscription{{ID: "claude-alt", Name: "Claude Alt", Aliases: []string{"Alt", "claude-alt"}}, {ID: "codex-alt", Name: "Codex Alt", Aliases: []string{"Alt", "codex-alt"}}, {ID: "claude", Name: "Claude", Aliases: []string{"claude"}}}
	for in, want := range map[string]string{"CLAUDE-ALT": "claude-alt", "codex alt": "codex-alt", "Claude": "claude"} {
		if s, err := FindAccount(subs, in); err != nil || s.ID != want {
			t.Errorf("%q: %q %v", in, s.ID, err)
		}
	}
	if _, err := FindAccount(subs, "alt"); err == nil || !strings.Contains(err.Error(), "claude-alt or codex-alt") {
		t.Error("ambiguous:", err)
	}
	if _, err := FindAccount(subs, "nope"); err == nil || !strings.Contains(err.Error(), "Your accounts: Claude Alt (Alt, claude-alt), Codex Alt (Alt, codex-alt), Claude (claude)") {
		t.Error("unknown:", err)
	}
	subs[1].Aliases = []string{"work", "research"}
	for _, name := range []string{"WORK", "Research", "codex-alt", "Codex Alt"} {
		if sub, err := FindAccount(subs, name); err != nil || sub.ID != "codex-alt" {
			t.Errorf("%s: %v %v", name, sub, err)
		}
	}
}

// An older proxy doesn't know the session's account and would bill the API key.
func TestStartNeedsAnswer(t *testing.T) {
	calls, answerFrom := 0, 2
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls < answerFrom {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"account":"new","spent":"used up"}`))
	}))
	defer ts.Close()
	s := &session{target: Target{BaseURL: ts.URL}}
	if in, err := startInfo(s, keystore.Subscription{ID: "new"}); err != nil || in.Spent != "used up" {
		t.Error("an account added just now:", in, err)
	}
	calls, answerFrom = 0, 100
	if _, err := startInfo(s, keystore.Subscription{ID: "alt"}); err == nil || !strings.Contains(err.Error(), "apx restart") {
		t.Error("old proxy:", err)
	}
}

func TestDetectAccounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("CAP_HOME", t.TempDir())
	put(t, "{}", home, ".claude", ".credentials.json")
	put(t, "{}", home, ".claude-alt", ".credentials.json")
	put(t, "", home, ".claude-notes", "readme.txt")               // no login in it
	put(t, "{}", home, ".claude-alt - Copy", ".credentials.json") // from Explorer
	put(t, "{}", home, ".codex", "auth.json")
	ks, err := keystore.Open(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	ids := func(ss []keystore.Subscription) (out []string) {
		for _, s := range ss {
			out = append(out, s.ID)
		}
		return
	}
	added, err := DetectAccounts(ks)
	if err != nil || !reflect.DeepEqual(ids(added), []string{"claude-alt", "claude", "codex"}) {
		t.Fatal(ids(added), err)
	}
	d := ks.Data()
	if c := d.Sub("claude-alt"); c.ID != "claude-alt" || c.Name != "Claude Alt" || len(c.Aliases) == 0 || c.Aliases[0] != "alt" {
		t.Errorf("incorrect alias for detected plan: %+v", c)
	}
	if added, _ = DetectAccounts(ks); len(added) != 0 {
		t.Errorf("added again: %q", ids(added))
	}
	// The default folder is used by leaving the variable unset.
	if v := homeVar(claudeAuto, *d.Sub("claude")); v != nil {
		t.Errorf("default folder: %q", v)
	}
	if v := homeVar(claudeAuto, *d.Sub("claude-alt")); len(v) != 1 || !strings.HasSuffix(v[0], ".claude-alt") {
		t.Errorf("alt folder: %q", v)
	}
}
