// Package paths resolves where cap keeps its secrets, database and logs.
//
// Layout (relative to the install root, normally the repo checkout):
//
//	bin/       cap.exe, claude-auto.exe, codex-auto.exe
//	secrets/   keys.json  (API keys + local tokens; gitignored)
//	data/      usage.db, logs, generated CLI settings (gitignored)
package paths

import (
	"os"
	"path/filepath"
	"strings"
)

// Root is $CAP_HOME if set, otherwise the parent of the executable's directory when
// that directory is named "bin", otherwise the executable's directory.
func Root() string {
	if v := os.Getenv("CAP_HOME"); v != "" {
		return filepath.Clean(v)
	}
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	dir := filepath.Dir(exe)
	if strings.EqualFold(filepath.Base(dir), "bin") {
		return filepath.Dir(dir)
	}
	return dir
}

func BinDir() string     { return filepath.Join(Root(), "bin") }
func DataDir() string    { return filepath.Join(Root(), "data") }
func SecretsDir() string { return filepath.Join(Root(), "secrets") }
func KeysFile() string   { return filepath.Join(SecretsDir(), "keys.json") }
func DBFile() string     { return filepath.Join(DataDir(), "usage.db") }
func LogFile() string    { return filepath.Join(DataDir(), "logs", "cap.log") }

// PricingDir holds the auto-updated LiteLLM snapshot and the updater's state.
func PricingDir() string { return filepath.Join(DataDir(), "pricing") }

// PricingOverridesFile is an optional, hand-edited file layered over the embedded
// pricing tables without a rebuild.
func PricingOverridesFile() string { return filepath.Join(DataDir(), "pricing-overrides.json") }
