package main

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestLauncherAliases(t *testing.T) {
	args := []string{"--account", "work", "--model", "example", "--", "prompt with spaces", "--account", ""}
	for name, want := range map[string]string{"claude-auto": "claude", "Claude-Auto.exe": "claude", "codex-auto.exe": "codex", "codex-auto": "codex", "apx.exe": "", "cap.exe": "", "claude-auto.other": ""} {
		expected := args
		if want != "" {
			expected = append([]string{want}, args...)
		}
		if got := expandAlias(filepath.Join("bin", name), args); !slices.Equal(got, expected) {
			t.Fatalf("%s: %#v", name, got)
		}
	}
}
