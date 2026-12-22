package pricing

import (
	"math"
	"strings"
	"testing"

	"github.com/sshh12/coding-agent-proxies/internal/usage"
)

func table(t *testing.T) *Table {
	t.Helper()
	pt, err := Load(LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return pt
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestSnapshotIsPinned(t *testing.T) {
	pt := table(t)
	if pt.Meta.Commit == "" || len(pt.Meta.Commit) != 40 || pt.Meta.UpstreamSHA256 == "" || pt.Meta.Tag == "" {
		t.Fatalf("snapshot must record tag, commit and sha256: %+v", pt.Meta)
	}
	if pt.Count() < 50 {
		t.Fatalf("suspiciously small snapshot: %d", pt.Count())
	}
}

func TestAnthropicOpus55(t *testing.T) {
	pt := table(t)
	u := usage.Usage{Model: "claude-opus-5-5", InputTokens: 1_000_000, CacheReadTokens: 1_000_000, CacheWrite5mTokens: 1_000_000, CacheWrite1hTokens: 1_000_000, OutputTokens: 1_000_000}
	r := pt.Cost("anthropic", u)
	// $4 in + $0.20 read + $5 5m write + $8 1h write + $20 out
	if !r.OK || !near(r.USD, 4+0.2+5+8+20) {
		t.Fatalf("got %+v", r)
	}
	u.Speed = "fast"
	if r := pt.Cost("anthropic", u); !near(r.USD, 2*(4+0.2+5+8+20)) {
		t.Fatalf("fast mode: %+v", r)
	}
	u.Speed, u.InferenceGeo = "standard", "us"
	if r := pt.Cost("anthropic", u); !near(r.USD, 1.1*(4+0.2+5+8+20)) {
		t.Fatalf("us geo: %+v", r)
	}
}

func TestOverrideFable52(t *testing.T) {
	pt := table(t)
	r := pt.Cost("anthropic", usage.Usage{Model: "claude-fable-5-2", InputTokens: 1_000_000, OutputTokens: 1_000_000, WebSearchRequests: 10})
	if !r.OK || !near(r.USD, 8+40+0.1) {
		t.Fatalf("got %+v", r)
	}
}

func TestOpenAITiers(t *testing.T) {
	pt := table(t)
	base := usage.Usage{Model: "gpt-6.2-astra", InputTokens: 100_000, CacheReadTokens: 100_000, OutputTokens: 10_000}
	r := pt.Cost("openai", base)
	want := 0.1*8 + 0.1*0.4 + 0.01*40
	if !near(r.USD, want) {
		t.Fatalf("standard: %v want %v", r.USD, want)
	}
	base.ServiceTier = "priority"
	if r := pt.Cost("openai", base); !near(r.USD, 0.1*16+0.1*0.8+0.01*80) {
		t.Fatalf("priority: %+v", r)
	}
	// >272K total input switches the whole request to long-context rates.
	long := usage.Usage{Model: "gpt-6.2-astra", InputTokens: 300_000, OutputTokens: 1_000_000}
	if r := pt.Cost("openai", long); !near(r.USD, 0.3*16+60) || !strings.Contains(r.Note, "long-context") {
		t.Fatalf("long context: %+v", r)
	}
}

func TestDatedModelNamesAndUnknown(t *testing.T) {
	pt := table(t)
	if pt.Lookup("openai", "gpt-6-astra-2026-09-01") == nil {
		t.Fatal("dated openai name should resolve")
	}
	if pt.Lookup("anthropic", "claude-haiku-4-5-20251001") == nil {
		t.Fatal("dated anthropic name should resolve")
	}
	if r := pt.Cost("openai", usage.Usage{Model: "codex-auto-review", InputTokens: 10}); r.OK {
		t.Fatal("unknown model must be unpriced, not $0-priced")
	}
}

func TestRejectsCorruptPrices(t *testing.T) {
	bad := []byte(`{"_meta":{},"models":{"x":{"litellm_provider":"openai","input_cost_per_token":5,"output_cost_per_token":1e-6}}}`)
	if _, err := load(bad, []byte(`{"models":{}}`), "", ""); err == nil {
		t.Fatal("absurd price accepted")
	}
	neg := []byte(`{"_meta":{},"models":{"x":{"litellm_provider":"openai","input_cost_per_token":-1e-6,"output_cost_per_token":1e-6}}}`)
	if _, err := load(neg, []byte(`{"models":{}}`), "", ""); err == nil {
		t.Fatal("negative price accepted")
	}
	up := map[string]map[string]any{
		"good":     {"litellm_provider": "anthropic", "mode": "chat", "input_cost_per_token": 1e-6, "output_cost_per_token": 2e-6},
		"evil":     {"litellm_provider": "anthropic", "mode": "chat", "input_cost_per_token": 0.5, "output_cost_per_token": 2e-6},
		"other":    {"litellm_provider": "bedrock", "mode": "chat", "input_cost_per_token": 1e-6, "output_cost_per_token": 2e-6},
		"a/prefix": {"litellm_provider": "anthropic", "mode": "chat", "input_cost_per_token": 1e-6, "output_cost_per_token": 2e-6},
	}
	out, rejected := Filter(up)
	if len(out) != 1 || out["good"] == nil || len(rejected) != 1 {
		t.Fatalf("filter: kept %v rejected %v", out, rejected)
	}
}

func usageOut(model string, out int64) usage.Usage {
	return usage.Usage{Model: model, OutputTokens: out}
}
