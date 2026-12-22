package launcher

import (
	"fmt"
	"strconv"

	"github.com/sshh12/coding-agent-proxies/internal/proxy"
)

// Codex subcommands that don't talk to a model: pass through untouched.
var codexPassthrough = map[string]bool{
	"mcp": true, "completion": true, "features": true, "help": true, "apply": true, "a": true,
	"sandbox": true, "debug": true, "archive": true, "unarchive": true, "delete": true, "doctor": true,
	"migrate-rollouts": true, "update": true, "plugin": true,
}

// CodexOverrides are the -c flags that route Codex's built-in provider through the proxy.
//
// Codex threads are bound to their model provider's name, so for `codex resume` to work in
// both directions this stays on the built-in "openai" provider and only moves its address.
// The launch segment carries the client token, the folder and the run id.
func CodexOverrides(base string, l proxy.Launch) []string {
	u := fmt.Sprintf("%s/c/%s/openai/v1", base, proxy.EncodeLaunch(l))
	return []string{"-c", "openai_base_url=" + strconv.Quote(u)}
}
