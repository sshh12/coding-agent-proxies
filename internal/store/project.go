package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// Resolve nested worktrees within their checkout. Separate top-level folders
// stay distinct, even when Git links them to the same repository elsewhere.
func repository(cwd string) string {
	if !filepath.IsAbs(cwd) || strings.HasPrefix(filepath.ToSlash(cwd), "//") {
		return "" // in particular, don't probe network shares from a request header
	}
	dir := filepath.Clean(cwd)
	if root, _, ok := strings.Cut(filepath.ToSlash(dir), "/.claude/worktrees/"); ok {
		dir = filepath.FromSlash(root)
		if dir != "" {
			return filepath.Base(dir)
		}
	}
	worktree := ""
	for ; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if st, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			if st.IsDir() {
				return filepath.Base(dir)
			}
			if worktree == "" {
				worktree = filepath.Base(dir)
			}
		}
	}
	return worktree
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
		if root := p.folder(cwd); root != "" {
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
	p.folders[cwd] = repository(cwd)
	return p.folders[cwd]
}

func (p projectRoots) name(r Record) string {
	if r.Billing == BillingPlan {
		return p.sessions[r.SessionID]
	}
	return p.folder(r.Cwd)
}
