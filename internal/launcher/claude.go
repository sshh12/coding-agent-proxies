package launcher

import (
	"os"
	"strings"
)

// Claude Code management subcommands: passed straight through (no auth injection).
var claudeSubcommands = map[string]bool{
	"agents": true, "attach": true, "auth": true, "auto-mode": true, "doctor": true, "gateway": true,
	"import": true, "install": true, "logs": true, "mcp": true, "plugin": true, "plugins": true,
	"purge": true, "respawn": true, "rm": true, "setup-token": true, "stop": true, "kill": true,
	"ultrareview": true, "update": true, "upgrade": true,
}

// claudeEnvDrop are credentials/routing that would override the proxy.
var claudeEnvDrop = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_CUSTOM_HEADERS",
	"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
}

// inheritedHeaders are the user's own ANTHROPIC_CUSTOM_HEADERS. Inside another session the
// variable also holds that session's X-Cap- headers, which must not reach this one.
func inheritedHeaders() []string {
	var out []string
	for _, h := range strings.Split(os.Getenv("ANTHROPIC_CUSTOM_HEADERS"), "\n") {
		if h = strings.TrimSpace(h); h != "" && !strings.HasPrefix(strings.ToLower(h), "x-cap-") {
			out = append(out, h)
		}
	}
	return out
}
