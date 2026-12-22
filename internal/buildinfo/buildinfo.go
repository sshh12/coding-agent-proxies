// Package buildinfo exposes the build identifier stamped in by scripts/install.ps1.
package buildinfo

import "runtime/debug"

// Version is set at build time via
// -ldflags "-X github.com/sshh12/coding-agent-proxies/internal/buildinfo.Version=...".
var Version = ""

// String returns the stamped version, falling back to VCS info embedded by `go build`.
func String() string {
	if Version != "" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		rev, dirty := "", false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if len(rev) > 12 {
			rev = rev[:12]
		}
		if rev != "" {
			if dirty {
				rev += "-dirty"
			}
			return rev
		}
	}
	return "dev"
}
