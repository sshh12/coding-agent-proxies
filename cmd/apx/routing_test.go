package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sshh12/coding-agent-proxies/internal/routing"
)

func TestWindowsRulesSize(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rules.txt")
	program := "start\n login\nhandoff\n off\nlive\n usage_credits unless handoff"
	for _, extra := range []int{0, 1, routing.MaxSize} {
		src := strings.Repeat("\n", routing.MaxSize-len(program)+extra) + program
		if err := os.WriteFile(file, []byte("\ufeff"+strings.ReplaceAll(src, "\n", "\r\n")), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := readRules(file)
		if extra == 0 && (err != nil || got != src) || extra > 0 && err == nil {
			t.Fatal(extra, err)
		}
	}
}
