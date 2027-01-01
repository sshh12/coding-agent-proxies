// Package launcher implements apx claude and apx codex: the normal Claude Code and Codex,
// with their model traffic going through the local proxy.
package launcher

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"github.com/sshh12/coding-agent-proxies/internal/server"
)

// Target describes where the proxy is and how to authenticate to it.
type Target struct {
	BaseURL string // e.g. http://127.0.0.1:8484
	Token   string // client token presented instead of a real key
	Local   bool
}

// Resolve uses CAP_URL + CAP_TOKEN for a remote proxy, else the local one.
func Resolve() (Target, error) {
	if u := os.Getenv("CAP_URL"); u != "" {
		tok := os.Getenv("CAP_TOKEN")
		if tok == "" {
			return Target{}, errors.New("CAP_URL is set but CAP_TOKEN is empty")
		}
		return Target{BaseURL: strings.TrimRight(u, "/"), Token: tok}, nil
	}
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return Target{}, err
	}
	d := ks.Data()
	return Target{BaseURL: LocalBaseURL(), Token: d.Clients[0].Token, Local: true}, nil
}

func LocalBaseURL() string {
	addr := os.Getenv("CAP_ADDR")
	if addr == "" {
		addr = server.DefaultAddr
	}
	return "http://" + addr
}

var httpc = &http.Client{Timeout: 5 * time.Second}

type health struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	PID     int    `json:"pid"`
}

func Health(base string) (*health, error) {
	c := &http.Client{Timeout: 700 * time.Millisecond}
	resp, err := c.Get(base + "/healthz")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var h health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil || !h.OK {
		return nil, fmt.Errorf("something else is answering at %s", base)
	}
	return &h, nil
}

// EnsureServer starts the local proxy in the background if it isn't running.
func EnsureServer(t Target) (*health, error) {
	if h, err := Health(t.BaseURL); err == nil {
		return h, nil
	}
	if !t.Local {
		return nil, fmt.Errorf("can't reach the proxy at %s", t.BaseURL)
	}
	if err := StartDetached(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if h, err := Health(t.BaseURL); err == nil {
			return h, nil
		}
	}
	return nil, fmt.Errorf("the local proxy didn't start. Details are in %s", paths.LogFile())
}

// keepServer starts the local proxy again if it dies during a session, until stop is
// called. One that was stopped on purpose has removed its pid file, and stays off.
func keepServer(t Target, every time.Duration) (stop func()) {
	done := make(chan struct{})
	u, err := url.Parse(t.BaseURL)
	if err != nil || !t.Local {
		return func() {}
	}
	go func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			if c, err := net.DialTimeout("tcp", u.Host, 3*time.Second); err == nil {
				c.Close()
				continue
			}
			if _, err := os.Stat(server.PIDFile()); err == nil {
				_, _ = EnsureServer(t)
			}
		}
	}()
	return func() { close(done) }
}

// apxExe finds apx.exe next to the running binary (claude-auto.exe is a copy of it).
func apxExe() (string, []string) {
	self, _ := os.Executable()
	dir := filepath.Dir(self)
	for _, name := range []string{"apx.exe", "apx"} {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return self, []string{"CAP_MODE=apx"}
}

// StartDetached launches `apx serve` as a background process that outlives the
// terminal, logging to data/logs/cap.log.
func StartDetached() error {
	if err := os.MkdirAll(filepath.Dir(paths.LogFile()), 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(paths.LogFile(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	exe, extraEnv := apxExe()
	build := func() *exec.Cmd {
		cmd := exec.Command(exe, "serve")
		cmd.Env = append(append(os.Environ(), extraEnv...), "CAP_HOME="+paths.Root())
		cmd.Stdout, cmd.Stderr = logf, logf
		cmd.Dir = paths.Root()
		return cmd
	}
	cmd := build()
	detach(cmd)
	if err := cmd.Start(); err != nil {
		// Some terminals run inside a job object that forbids breakaway.
		cmd = build()
		detachFallback(cmd)
		if err2 := cmd.Start(); err2 != nil {
			return fmt.Errorf("couldn't start the local proxy: %w", err)
		}
	}
	return cmd.Process.Release()
}

type policyRefusal struct{ error }

func getJSON(t Target, path string, v any) error {
	req, _ := http.NewRequest("GET", t.BaseURL+path, nil)
	req.Header.Set("Authorization", "Bearer "+t.Token)
	resp, err := httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var problem struct{ Error string }
		if json.NewDecoder(resp.Body).Decode(&problem) == nil && problem.Error != "" {
			if resp.StatusCode == http.StatusConflict {
				return policyRefusal{errors.New(problem.Error)}
			}
			return errors.New(problem.Error)
		}
		return fmt.Errorf("%s: %s", req.URL.Path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func newRunID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func quiet() bool { return os.Getenv("CAP_QUIET") == "1" }

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// prog is the command being run, which is who messages are from.
var prog = "apx"

func say(format string, a ...any) {
	if quiet() || !isTerminal(os.Stderr) {
		return
	}
	fmt.Fprintf(os.Stderr, "\x1b[2m"+prog+" ▸ "+format+"\x1b[0m\n", a...)
}

// warn is like say but always shown (yellow) — it's about money.
func warn(format string, a ...any) {
	if isTerminal(os.Stderr) {
		fmt.Fprintf(os.Stderr, "\x1b[33m"+prog+" ⚠ "+format+"\x1b[0m\n", a...)
		return
	}
	fmt.Fprintf(os.Stderr, prog+" warning: "+format+"\n", a...)
}

func fail(format string, a ...any) int {
	fmt.Fprintf(os.Stderr, prog+": "+format+"\n", a...)
	return 1
}

func usd(v float64) string {
	if v > 0 && v < 0.01 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

// session is the shared plumbing for both launchers.
type session struct {
	tool     string            // "claude" | "codex"
	provider keystore.Provider // which key the tool needs
	target   Target
	runID    string
	cwd      string
	model    string
	mode     string
	resume   bool // continuing without an explicit conversation ID
}

func newSession(tool string, prov keystore.Provider, args []string) (*session, []string, error) {
	t, err := Resolve()
	if err != nil {
		return nil, nil, err
	}
	cwd, _ := os.Getwd()
	return &session{tool: tool, provider: prov, target: t, runID: newRunID(), cwd: cwd}, args, nil
}

// run executes the real CLI with inherited stdio and returns its exit code.
// Ctrl+C reaches the child directly (same console); the launcher ignores it.
func run(bin string, args, env []string) int {
	cmd := exec.Command(bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = env
	sig := make(chan os.Signal, 4)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	go func() {
		for range sig {
		}
	}()
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	default:
		return fail("%v", err)
	}
}

// findBin locates the real CLI (override with CAP_CLAUDE_BIN / CAP_CODEX_BIN).
func findBin(name, envVar string) (string, error) {
	if v := os.Getenv(envVar); v != "" {
		return v, nil
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("couldn't find %s. Install it, or set %s to its location", name, envVar)
	}
	return p, nil
}

// envWithout copies the environment minus the given names (case-insensitive on Windows).
func envWithout(drop ...string) []string {
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		skip := false
		for _, d := range drop {
			if strings.EqualFold(k, d) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}

// noProxy makes sure a corporate HTTP(S)_PROXY never intercepts loopback traffic.
func noProxy() []string {
	cur := os.Getenv("NO_PROXY")
	if cur == "" {
		cur = os.Getenv("no_proxy")
	}
	add := "127.0.0.1,localhost"
	if cur != "" {
		add = cur + "," + add
	}
	return []string{"NO_PROXY=" + add, "no_proxy=" + add}
}
