package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

// Resolve nested worktrees within their checkout. Separate top-level folders
// stay distinct, even when Git links them to the same repository elsewhere.
func repositoryRoot(cwd string) string {
	if !filepath.IsAbs(cwd) || strings.HasPrefix(filepath.ToSlash(cwd), "//") {
		return "" // in particular, don't probe network shares from a request header
	}
	dir := filepath.Clean(cwd)
	if root, _, ok := strings.Cut(filepath.ToSlash(dir), "/.claude/worktrees/"); ok {
		dir = filepath.FromSlash(root)
		if dir != "" {
			return dir
		}
	}
	worktree := ""
	for ; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if st, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			if st.IsDir() {
				return dir
			}
			if worktree == "" {
				worktree = dir
			}
		}
	}
	return worktree
}

// ProjectName uses the same repository/worktree grouping as the cost chart.
// When the folder is outside a checkout, keep the recorded folder name.
func ProjectName(cwd string) string {
	return projectName(repositoryRoot(cwd), projectLabel(cwd))
}

func projectName(root, fallback string) string {
	if root != "" {
		return projectLabel(root)
	}
	return fallback
}

func projectLabel(root string) string {
	if root == "" {
		return ""
	}
	return filepath.Base(root)
}

type projectRoots struct {
	sessions map[string]string
	folders  map[string]string
}

// Claude workers keep the parent session id while changing cwd. Use its
// original checkout when known, leaving the underlying history intact.
func (d *DB) projectRoots(ctx context.Context) (projectRoots, error) {
	p := projectRoots{map[string]string{}, map[string]string{}}
	rows, err := d.db.QueryContext(ctx, "SELECT path, project FROM history_files WHERE project != ''")
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var path, cwd string
		if err := rows.Scan(&path, &cwd); err != nil {
			return p, err
		}
		id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if strings.HasPrefix(id, "rollout-") && len(id) >= 36 {
			id = id[len(id)-36:]
		}
		if root := p.projectDir(cwd); root != "" {
			if prev, seen := p.sessions[id]; seen && prev != root {
				root = "" // conversation moved between checkouts
			}
			p.sessions[id] = root
		}
	}
	return p, rows.Err()
}

func (p projectRoots) folder(cwd string) string {
	if root, ok := p.folders[cwd]; ok {
		return root
	}
	p.folders[cwd] = repositoryRoot(cwd)
	return p.folders[cwd]
}

func (p projectRoots) name(r Record) string {
	if r.Billing == BillingPlan {
		return projectLabel(p.sessions[r.SessionID])
	}
	return projectName(p.folder(r.Cwd), r.Project)
}

// projectDir keeps full paths for routing. Two checkouts with the same
// basename must not inherit each other's login.
func (p projectRoots) projectDir(cwd string) string {
	if root := p.folder(cwd); root != "" {
		return root
	}
	if filepath.IsAbs(cwd) {
		return filepath.Clean(cwd)
	}
	return ""
}

// LastAccount is called at launch only. Include successful auto sessions
// billed to API keys and sessions from the CLI logs with a known directory.
func (d *DB) LastAccount(ctx context.Context, provider, cwd string) (string, error) {
	// A bare dashboard label can name multiple checkouts.
	if !filepath.IsAbs(cwd) {
		return "", nil
	}
	p, err := d.projectRoots(ctx)
	if err != nil {
		return "", err
	}
	root := keystore.NormPath(p.projectDir(cwd))
	if root == "" {
		return "", nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT account,cwd,'',max(ts) AS recent FROM requests
 WHERE provider=?1 AND status BETWEEN 200 AND 299 AND error = '' AND account != '' AND model != '' AND model != 'codex-auto-review'
 GROUP BY cwd,account
 UNION ALL SELECT account,'',session_id,max(ts) FROM history
 WHERE provider=?1 AND model != '' AND model != 'codex-auto-review'
 GROUP BY session_id,account ORDER BY recent DESC,account`, provider)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, dir, session string
		var ts int64
		if err := rows.Scan(&id, &dir, &session, &ts); err != nil {
			return "", err
		}
		match := p.sessions[session]
		if dir != "" {
			match = p.projectDir(dir)
		}
		if id != "" && keystore.NormPath(match) == root {
			return id, nil
		}
	}
	return "", rows.Err()
}
