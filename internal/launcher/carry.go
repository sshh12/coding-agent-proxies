package launcher

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

// sessionFiles finds a conversation's transcript in an account's folder. Codex starts an
// extra file when an earlier message is edited, and compresses old ones.
func sessionFiles(tool, dir, id string) []string {
	if !uuidRe.MatchString(id) {
		return nil
	}
	if tool == keystore.ToolCodex {
		return append(rollouts(dir, "sessions/*/*/*/rollout-*-"+id+".jsonl"), rollouts(dir, "sessions/*/*/*/rollout-*-"+id+"_*.jsonl")...)
	}
	m, _ := filepath.Glob(filepath.Join(dir, "projects", "*", id+".jsonl"))
	return m
}

func rollouts(dir, pattern string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, filepath.FromSlash(pattern)))
	z, _ := filepath.Glob(filepath.Join(dir, filepath.FromSlash(pattern+zst)))
	for _, f := range z {
		if !slices.Contains(m, strings.TrimSuffix(f, zst)) {
			m = append(m, f)
		}
	}
	return m
}

const zst = ".zst"

// withAncestors adds the files that Codex transcripts build on: a fork or an edited
// conversation holds only what came after, and names the file with the part before.
func withAncestors(dir string, files []string) ([]string, error) {
	for i := 0; i < len(files); i++ {
		id, err := historyBase(files[i])
		if err != nil {
			return nil, err
		}
		if id == "" {
			continue
		}
		if !uuidRe.MatchString(id) {
			return nil, fmt.Errorf("%s builds on a file with an unknown name", files[i])
		}
		m := append(rollouts(dir, "sessions/*/*/*/rollout-*"+id+".jsonl"), rollouts(dir, "archived_sessions/rollout-*"+id+".jsonl")...)
		if len(m) == 0 {
			return nil, fmt.Errorf("the conversation it was forked from (%s) is missing", id)
		}
		if !slices.Contains(files, m[0]) {
			files = append(files, m[0])
		}
	}
	return files, nil
}

// historyBase is the id of the file a Codex transcript builds on, from its first line.
// Compressed files can't be looked into, so their chain ends there.
func historyBase(file string) (string, error) {
	if strings.HasSuffix(file, zst) {
		return "", nil
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	var meta struct {
		Payload struct {
			Base *struct {
				ID string `json:"thread_id"`
			} `json:"history_base"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &meta) != nil || meta.Payload.Base == nil {
		return "", nil
	}
	return meta.Payload.Base.ID, nil
}

// CarrySession copies a conversation from one account's folder to another's, so the CLI
// can resume it there. The original is only read. A copy that already exists is brought
// up to date only when it is an earlier version of the same conversation. It reports
// whether the transcript there changed.
func CarrySession(tool, from, to, id string) (bool, error) {
	if !filepath.IsAbs(to) {
		return false, fmt.Errorf("the other account has no folder (%q)", to)
	}
	files := sessionFiles(tool, from, id)
	if len(files) == 0 {
		return false, fmt.Errorf("conversation %s isn't in %s", id, from)
	}
	own := len(files)
	if tool == keystore.ToolCodex {
		var err error
		if files, err = withAncestors(from, files); err != nil {
			return false, err
		}
	}
	changed := false
	for i := len(files) - 1; i >= 0; i-- { // what a file builds on goes first
		rel, err := filepath.Rel(from, files[i])
		if err != nil {
			return changed, err
		}
		wrote, err := extend(files[i], filepath.Join(to, rel))
		if err != nil && !(i >= own && errors.Is(err, errCompressed)) { // of an older part, any copy will do
			return changed, err
		}
		changed = changed || wrote
		if tool == keystore.ToolClaude { // subagent transcripts and saved tool results
			side := filepath.Join(filepath.Dir(rel), id)
			if err := copyTree(filepath.Join(from, side), filepath.Join(to, side)); err != nil {
				return changed, err
			}
		}
	}
	if tool == keystore.ToolClaude { // file checkpoints, for /rewind
		if err := copyTree(filepath.Join(from, "file-history", id), filepath.Join(to, "file-history", id)); err != nil {
			return changed, err
		}
		if changed {
			return true, copyTasks(filepath.Join(from, "tasks", id), filepath.Join(to, "tasks", id))
		}
	}
	return changed, nil
}

var (
	errDiverged   = errors.New("both accounts have their own version of this conversation")
	errCompressed = errors.New("a copy is compressed, so they can't be compared")
)

// extend brings dst up to date with src when dst is missing or an earlier version of it.
func extend(src, dst string) (bool, error) {
	other := dst + zst
	if strings.HasSuffix(dst, zst) {
		other = strings.TrimSuffix(dst, zst)
	}
	if _, err := os.Stat(other); err == nil {
		return false, fmt.Errorf("%w: %s", errCompressed, other)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return false, err
	}
	old, err := os.ReadFile(dst)
	switch {
	case err == nil && strings.HasSuffix(dst, zst) && !bytes.Equal(old, b):
		return false, fmt.Errorf("%w: %s", errCompressed, dst)
	case err == nil && bytes.HasPrefix(old, b): // same, or already further along
		return false, nil
	case err == nil && !bytes.HasPrefix(b, old):
		return false, fmt.Errorf("%w: %s", errDiverged, dst)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	if err := writeNew(dst, b); err != nil {
		return false, err
	}
	if st, err := os.Stat(src); err == nil { // "the latest conversation" goes by these times
		_ = os.Chtimes(dst, st.ModTime(), st.ModTime())
	}
	return true, nil
}

var sessionIDRe = regexp.MustCompile(`[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`)

// refreshSessions brings conversations that this account has, but that went on under
// another one, up to date: the CLI is about to offer or open its latest.
func refreshSessions(t autoTool, subs []keystore.Subscription, sub keystore.Subscription) {
	pattern := "projects/*/*.jsonl"
	if t.tool == keystore.ToolCodex {
		pattern = "sessions/*/*/*/rollout-*.jsonl"
	}
	files, _ := filepath.Glob(filepath.Join(sub.Dir, filepath.FromSlash(pattern)))
	for _, f := range files {
		rel, err := filepath.Rel(sub.Dir, f)
		if err != nil {
			continue
		}
		for _, o := range subs {
			if o.ID == sub.ID || !larger(filepath.Join(o.Dir, rel), f) {
				continue
			}
			id := sessionIDRe.FindString(filepath.Base(f))
			if _, err := CarrySession(t.tool, o.Dir, sub.Dir, id); err != nil && !errors.Is(err, errDiverged) {
				warn("couldn't bring conversation %s up to date from %s: %v", id, o.ShortName(), err)
			}
		}
	}
}

func larger(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && x.Size() > y.Size()
}

// copyTasks makes dst the same task list as src. Its files are rewritten and deleted as
// work goes on, so they only make sense as a set.
func copyTasks(src, dst string) error {
	files, err := os.ReadDir(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, f := range files {
		if !f.Type().IsRegular() || strings.HasSuffix(f.Name(), ".lock") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, f.Name()))
		if err != nil {
			return err
		}
		if err := writeNew(filepath.Join(dst, f.Name()), b); err != nil {
			return err
		}
		keep[f.Name()] = true
	}
	old, _ := filepath.Glob(filepath.Join(dst, "*.json"))
	for _, f := range old {
		if !keep[filepath.Base(f)] {
			if err := os.Remove(f); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeNew(dst string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", dst, os.Getpid())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	err := os.Rename(tmp, dst)
	for i := 0; err != nil && i < 20; i++ { // the local proxy may be reading dst
		time.Sleep(100 * time.Millisecond)
		err = os.Rename(tmp, dst)
	}
	return err
}

// copyTree adds files missing from dst, and longer versions of append-only transcripts.
func copyTree(src, dst string) error {
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if _, err := extend(p, filepath.Join(dst, rel)); err != nil && !errors.Is(err, errDiverged) {
			return err
		}
		return nil
	})
}
