// Package settings copies one account's settings to other accounts of the same program, so a
// conversation behaves the same wherever it goes on. Every account has its own config folder
// (CLAUDE_CONFIG_DIR, CODEX_HOME). What belongs to the login stays: credentials, history,
// memory, and the few settings that say how to sign in.
package settings

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

// layout is what counts as settings in a program's config folder.
type layout struct {
	main  string   // the settings file; compared and copied setting by setting
	files []string // copied as they are
	dirs  []string // the same, with everything in them
}

var layouts = map[string]layout{
	keystore.ToolClaude: {"settings.json", []string{"CLAUDE.md", "keybindings.json"}, []string{"agents", "commands", "output-styles", "rules", "skills"}},
	keystore.ToolCodex:  {"config.toml", []string{"AGENTS.md"}, []string{"prompts", "rules", "skills"}},
}

// BackupDir is the folder inside an account's own that keeps what Copy replaced.
const BackupDir = "settings-backup"

const maxFiles, maxBytes = 5000, 64 << 20 // of one account: more than this isn't settings

type file struct {
	b    []byte
	mode fs.FileMode
}

// Set is one account's settings as they are on disk.
type Set struct {
	tool, dir string
	files     map[string]file // slash path inside dir
	doc       map[string]any  // settings.json, nil without one
}

// Load reads an account's settings.
func Load(tool, dir string) (*Set, error) {
	l, ok := layouts[tool]
	if !ok || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("no settings folder for %q", tool)
	}
	s := &Set{tool: tool, dir: dir, files: map[string]file{}}
	size := 0
	add := func(rel, p string) error {
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			return ignoreMissing(err)
		}
		if size += int(st.Size()); size > maxBytes || len(s.files) >= maxFiles {
			return fmt.Errorf("%s has too many files to copy", filepath.Join(dir, strings.Split(rel, "/")[0]))
		}
		b, err := os.ReadFile(p)
		if err == nil {
			s.files[rel] = file{b, st.Mode().Perm()}
		}
		return ignoreMissing(err)
	}
	for _, f := range append([]string{l.main}, l.files...) {
		if err := add(f, filepath.Join(dir, f)); err != nil {
			return nil, err
		}
	}
	for _, d := range l.dirs {
		entries, err := os.ReadDir(filepath.Join(dir, d))
		if err := ignoreMissing(err); err != nil {
			return nil, err
		}
		for _, e := range entries {
			// "synced" and dotted names are the program's own: it fills them per login.
			if strings.HasPrefix(e.Name(), ".") || d == "skills" && e.Name() == "synced" {
				continue
			}
			rel, p := path.Join(d, e.Name()), filepath.Join(dir, d, e.Name())
			if st, err := os.Stat(p); err != nil || !st.IsDir() {
				if err := add(rel, p); err != nil {
					return nil, err
				}
				continue
			}
			// Skills are often links to a shared folder. DirFS looks through those.
			err := fs.WalkDir(os.DirFS(p), ".", func(in string, x fs.DirEntry, err error) error {
				switch {
				case err != nil:
					return err
				case x.IsDir() && x.Name() == ".git":
					return fs.SkipDir
				case !x.Type().IsRegular():
					return nil
				}
				return add(path.Join(rel, in), filepath.Join(p, filepath.FromSlash(in)))
			})
			if err != nil {
				return nil, err
			}
		}
	}
	if f, ok := s.files[l.main]; ok && tool == keystore.ToolClaude {
		dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(f.b, []byte("\xef\xbb\xbf"))))
		dec.UseNumber()
		if err := dec.Decode(&s.doc); err != nil || s.doc == nil {
			return nil, fmt.Errorf("%s has a mistake in it, so it can't be read", filepath.Join(dir, l.main))
		}
	}
	return s, nil
}

func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Key is the same for accounts with the same settings.
func (s *Set) Key() string {
	names := make([]string, 0, len(s.files))
	for n := range s.files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		b := s.files[n].b
		if n == layouts[s.tool].main {
			if b = []byte(s.mainKey()); len(b) == 0 {
				continue // an empty file is no settings
			}
		}
		fmt.Fprintf(h, "%s\x00%d\x00", n, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// mainKey is the settings file without what belongs to a login, however it is written.
func (s *Set) mainKey() string {
	if s.tool != keystore.ToolClaude {
		shared, _ := splitTOML(s.files[layouts[s.tool].main].b)
		return strings.TrimSpace(strings.ReplaceAll(shared, "\r\n", "\n"))
	}
	shared, _ := splitDoc(s.doc)
	if len(shared) == 0 {
		return ""
	}
	b, _ := json.Marshal(shared)
	return string(b)
}

// ---- what belongs to a login ----------------------------------------------------------------

var (
	loginKeys = []string{"apiKeyHelper", "awsAuthRefresh", "awsCredentialExport", "gcpAuthRefresh", "forceLoginMethod", "forceLoginOrgUUID"}
	loginEnv  = regexp.MustCompile(`^(ANTHROPIC_(API_KEY|AUTH_TOKEN|BASE_URL|CUSTOM_HEADERS)|CLAUDE_CODE_(OAUTH|USE|SKIP)_.*|CLAUDE_CONFIG_DIR|AWS_.*)$`)
	loginTOML = regexp.MustCompile(`^\s*(forced_login_method|forced_chatgpt_workspace_id|cli_auth_credentials_store|chatgpt_base_url)\s*=`)
	tableTOML = regexp.MustCompile(`^\s*\[`)
	valueTOML = regexp.MustCompile(`^\s*([A-Za-z0-9_-]+)\s*=\s*(.*?)\s*$`)
)

// splitDoc separates the settings any account can share from those about signing in.
func splitDoc(doc map[string]any) (shared, login map[string]any) {
	shared, login = map[string]any{}, map[string]any{}
	for k, v := range doc {
		env, isEnv := v.(map[string]any)
		switch {
		case slices.Contains(loginKeys, k):
			login[k] = v
		case k == "env" && isEnv:
			a, b := map[string]any{}, map[string]any{}
			for name, x := range env {
				if loginEnv.MatchString(name) {
					b[name] = x
				} else {
					a[name] = x
				}
			}
			if len(a) > 0 {
				shared[k] = a
			}
			if len(b) > 0 {
				login[k] = b
			}
		default:
			shared[k] = v
		}
	}
	return shared, login
}

// splitTOML does the same for config.toml, where those settings are lines above the first table.
func splitTOML(b []byte) (shared, login string) {
	top := true
	var a, l strings.Builder
	for _, line := range strings.SplitAfter(string(b), "\n") {
		top = top && !tableTOML.MatchString(line)
		if top && loginTOML.MatchString(line) {
			l.WriteString(strings.TrimRight(line, "\r\n") + "\n")
		} else {
			a.WriteString(line)
		}
	}
	return a.String(), l.String()
}

// mainFor is what the settings file of `to` becomes: s's, with to's own way to sign in.
func (s *Set) mainFor(to *Set) ([]byte, error) {
	name := layouts[s.tool].main
	if s.tool != keystore.ToolClaude {
		shared, _ := splitTOML(s.files[name].b)
		_, login := splitTOML(to.files[name].b)
		return []byte(login + shared), nil
	}
	shared, drop := splitDoc(s.doc)
	_, login := splitDoc(to.doc)
	if len(drop) == 0 && len(login) == 0 {
		return s.files[name].b, nil // exactly as it was written
	}
	for k, v := range login {
		env, isEnv := v.(map[string]any)
		if have, ok := shared[k].(map[string]any); ok && isEnv {
			for n, x := range env {
				have[n] = x
			}
			continue
		}
		shared[k] = v
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	err := enc.Encode(shared)
	return out.Bytes(), err
}

// ---- what would change ----------------------------------------------------------------------

// Change is one line of what Copy would do to an account.
type Change struct {
	Name string `json:"name"`
	Now  string `json:"now"`
	New  string `json:"new"`
}

const (
	notSet    = "not set"
	set       = "set"
	different = "different"
)

const restTOML = "~tables" // everything below the first [table]

var names = map[string]string{
	"permissions.defaultMode": "Permission mode", "permissions": "Permission rules", "env": "Environment variables", "effortLevel": "Effort",
	"modelSettings": "Settings per model", "enabledPlugins": "Plugins", "extraKnownMarketplaces": "Plugin marketplaces",
	"autoMemoryEnabled": "Auto memory", "alwaysThinkingEnabled": "Always think", "voiceEnabled": "Voice input", "voice": "Voice options",
	restTOML: "The rest of config.toml",
}

// shown are the settings whose text is worth showing. Others can hold paths, commands or secrets.
var shown = []string{"model", "permissions.defaultMode", "effortLevel", "theme", "outputStyle", "language", "editorMode", "autoUpdatesChannel",
	"model_reasoning_effort", "approval_policy", "sandbox_mode", "personality", "web_search"}

// title turns remoteControlAtStartup and approval_policy into words.
func title(key string) string {
	if n := names[key]; n != "" {
		return n
	}
	var b strings.Builder
	r := []rune(key)
	upper := func(i int) bool { return i >= 0 && i < len(r) && unicode.IsUpper(r[i]) }
	for i, c := range r {
		switch {
		case i == 0:
			b.WriteRune(unicode.ToUpper(c))
		case c == '_' || c == '-' || c == '.':
			b.WriteByte(' ')
		case upper(i) && !upper(i-1) && upper(i+1): // enableMCP...
			b.WriteString(" " + string(c))
		case upper(i) && (!upper(i-1) || i+1 < len(r) && !upper(i+1)):
			b.WriteString(" " + string(unicode.ToLower(c)))
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

func word(key string, v any, ok bool) string {
	if !ok {
		return notSet
	}
	switch x := v.(type) {
	case bool:
		if x {
			return "on"
		}
		return "off"
	case json.Number:
		return x.String()
	case string:
		if slices.Contains(shown, key) && len(x) <= 40 {
			return x
		}
	}
	return set
}

// flat lists settings.json's shared settings. The permission mode gets its own line: it is the
// one that changes what a session does without asking.
func (s *Set) flat() map[string]any {
	if s.tool != keystore.ToolClaude {
		out := map[string]any{}
		shared, _ := splitTOML(s.files[layouts[s.tool].main].b)
		var rest strings.Builder
		top := true
		for _, line := range strings.Split(shared, "\n") {
			if top = top && !tableTOML.MatchString(line); top {
				if m := valueTOML.FindStringSubmatch(line); m != nil {
					switch v := m[2]; v {
					case "true", "false":
						out[m[1]] = v == "true"
					default:
						out[m[1]] = strings.Trim(v, `"'`)
					}
				}
				continue
			}
			rest.WriteString(strings.TrimSpace(line) + "\n")
		}
		if t := strings.TrimSpace(rest.String()); t != "" {
			out[restTOML] = t
		}
		return out
	}
	shared, _ := splitDoc(s.doc)
	if p, ok := shared["permissions"].(map[string]any); ok {
		rules := map[string]any{}
		for k, v := range p {
			if k == "defaultMode" {
				shared["permissions.defaultMode"] = v
			} else {
				rules[k] = v
			}
		}
		if delete(shared, "permissions"); len(rules) > 0 {
			shared["permissions"] = rules
		}
	}
	return shared
}

// Diff lists what copying s's settings would change for `to`. Things only `to` has in its
// folders stay, so they aren't mentioned.
func (s *Set) Diff(to *Set) []Change {
	var out []Change
	main := layouts[s.tool].main
	if _, ok := s.files[main]; ok {
		a, b := s.flat(), to.flat()
		keys := make([]string, 0, len(a)+len(b))
		for k := range a {
			keys = append(keys, k)
		}
		for k := range b {
			if _, ok := a[k]; !ok {
				keys = append(keys, k)
			}
		}
		rank := func(k string) string { // permissions first, the rest by name
			if strings.HasPrefix(k, "permissions") || k == "approval_policy" || k == "sandbox_mode" {
				return " " + title(k)
			}
			return strings.ToLower(title(k))
		}
		sort.Slice(keys, func(i, j int) bool { return rank(keys[i]) < rank(keys[j]) })
		for _, k := range keys {
			x, inA := a[k]
			y, inB := b[k]
			if inA == inB && reflect.DeepEqual(x, y) {
				continue
			}
			c := Change{title(k), word(k, y, inB), word(k, x, inA)}
			if c.Now == c.New {
				c.New = different
			}
			out = append(out, c)
		}
	}
	for _, f := range layouts[s.tool].files {
		x, inA := s.files[f]
		y, inB := to.files[f]
		if inA && !(inB && bytes.Equal(x.b, y.b)) {
			c := Change{f, notSet, set}
			if inB {
				c = Change{f, set, different}
			}
			out = append(out, c)
		}
	}
	for _, d := range layouts[s.tool].dirs {
		added, changed := map[string]bool{}, map[string]bool{}
		have := map[string]bool{}
		for n := range to.files {
			if e, ok := entry(d, n); ok {
				have[e] = true
			}
		}
		for n, x := range s.files {
			e, ok := entry(d, n)
			if y, same := to.files[n]; !ok || same && bytes.Equal(x.b, y.b) {
				continue
			}
			if have[e] {
				changed[e] = true
			} else {
				added[e] = true
			}
		}
		if len(added)+len(changed) == 0 {
			continue
		}
		c := Change{Name: title(d), Now: notSet}
		if len(have) > 0 {
			c.Now = fmt.Sprint(len(have))
		}
		var parts []string
		if len(added) > 0 {
			parts = append(parts, fmt.Sprintf("%d added", len(added)))
		}
		if len(changed) > 0 {
			parts = append(parts, fmt.Sprintf("%d different", len(changed)))
		}
		c.New = strings.Join(parts, ", ")
		out = append(out, c)
	}
	return out
}

// entry names the skill, agent or command a file belongs to.
func entry(dir, file string) (string, bool) {
	rest, ok := strings.CutPrefix(file, dir+"/")
	e, _, _ := strings.Cut(rest, "/")
	return e, ok
}

// Missing lists what `to` still lacks after a copy and why: things that are set up per account.
func (s *Set) Missing(to *Set) (servers, plugins []string) {
	if s.tool != keystore.ToolClaude {
		return nil, nil // Codex keeps its MCP servers in config.toml
	}
	have := to.mcpServers()
	for n := range s.mcpServers() {
		if _, ok := have[n]; !ok {
			servers = append(servers, n)
		}
	}
	enabled, _ := s.doc["enabledPlugins"].(map[string]any)
	var installed struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	if b, err := os.ReadFile(filepath.Join(to.dir, "plugins", "installed_plugins.json")); err == nil {
		_ = json.Unmarshal(b, &installed)
	}
	for n, on := range enabled {
		if _, ok := installed.Plugins[n]; on == true && !ok {
			plugins = append(plugins, n)
		}
	}
	sort.Strings(servers)
	sort.Strings(plugins)
	return servers, plugins
}

// mcpServers are the ones added for all projects. They are in a file that Claude Code
// rewrites all the time, together with the login's own data, so they are only read.
func (s *Set) mcpServers() map[string]json.RawMessage {
	p := filepath.Join(s.dir, ".claude.json")
	if home, err := os.UserHomeDir(); err == nil && keystore.NormPath(s.dir) == keystore.NormPath(filepath.Join(home, ".claude")) {
		p = filepath.Join(home, ".claude.json") // the default folder's is next to it
	}
	var d struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &d)
	}
	return d.Servers
}

// ---- copying --------------------------------------------------------------------------------

// Copy gives `to` the settings of s and returns the folder with what it replaced, "" when it
// replaced nothing.
func (s *Set) Copy(to *Set, now time.Time) (string, error) {
	if s.tool != to.tool {
		return "", errors.New("these accounts belong to different programs")
	}
	next := map[string]file{}
	for n, f := range s.files {
		if n == layouts[s.tool].main {
			if s.mainKey() == to.mainKey() {
				continue // the same settings, written differently
			}
			b, err := s.mainFor(to)
			if err != nil {
				return "", err
			}
			f.b = b
		}
		if old, ok := to.files[n]; !ok || !bytes.Equal(old.b, f.b) {
			next[n] = f
		}
	}
	backup := ""
	for n := range next { // everything is safe before anything changes
		old, ok := to.files[n]
		if !ok {
			continue
		}
		if backup == "" {
			var err error
			if backup, err = newBackup(to.dir, now); err != nil {
				return "", fmt.Errorf("couldn't save the old settings, so nothing was changed: %w", err)
			}
		}
		if err := write(filepath.Join(backup, filepath.FromSlash(n)), old); err != nil {
			return "", fmt.Errorf("couldn't save the old settings, so nothing was changed: %w", err)
		}
	}
	for n, f := range next {
		dst := filepath.Join(to.dir, filepath.FromSlash(n))
		if real, err := filepath.EvalSymlinks(dst); err == nil {
			dst = real // keep a link a link
		}
		if err := write(dst, f); err != nil {
			return backup, err
		}
	}
	return backup, nil
}

func newBackup(dir string, now time.Time) (string, error) {
	base := filepath.Join(dir, BackupDir, now.Format("2006-01-02-150405"))
	for i := 1; ; i++ {
		p := base
		if i > 1 {
			p = fmt.Sprintf("%s-%d", base, i)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return "", err
		}
		if err := os.Mkdir(p, 0o700); !errors.Is(err, fs.ErrExist) || i > 50 {
			return p, err
		}
	}
}

func write(dst string, f file) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", dst, os.Getpid())
	if err := os.WriteFile(tmp, f.b, f.mode|0o600); err != nil {
		return err
	}
	err := os.Rename(tmp, dst)
	for i := 0; err != nil && i < 20; i++ { // a running session may be reading it
		time.Sleep(50 * time.Millisecond)
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
