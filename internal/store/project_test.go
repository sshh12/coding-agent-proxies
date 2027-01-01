package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectRoots(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"app", "app-data", "app-web"} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(p, ".git"), 0755); err != nil {
			t.Fatal(err)
		}
		if got := ProjectName(filepath.Join(p, "out", "tmp")); got != name {
			t.Fatal(got)
		}
	}
	wt := filepath.Join(root, "app", "out", "work", "worker")
	if err := os.MkdirAll(wt, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: ../../.git/worktrees/worker"), 0600); err != nil {
		t.Fatal(err)
	}
	if ProjectName(wt) != "app" || ProjectName(filepath.Join(root, "gone", ".claude", "worktrees", "wf_123")) != "gone" {
		t.Fatal("worktree root lost")
	}
}
