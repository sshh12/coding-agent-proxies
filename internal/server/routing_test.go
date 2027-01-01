package server

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/limits"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/proxy"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/routing"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

func (e *autoEnv) preview(t *testing.T, query, rules string) AutoInfo {
	t.Helper()
	var in AutoInfo
	method, path, body := "GET", "/api/auto?", ""
	if rules != "" {
		b, _ := json.Marshal(ruleEdit{Rules: rules})
		method, path, body = "POST", "/api/routing/preview?", string(b)
	}
	if st := e.admin(t, method, path+query, body, &in); st != 200 {
		t.Fatalf("preview %s: %d", query, st)
	}
	return in
}

func TestProjectBillingAndEarlyCutover(t *testing.T) {
	e := setupAuto(t)
	root := t.TempDir()
	name := "client #1 and co"
	client := filepath.Join(root, name)
	worktree := filepath.Join(client, ".claude", "worktrees", "wf_abc")
	for _, dir := range []string{client, filepath.Join(root, "other", name), filepath.Join(root, "unrelated")} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		d.Budgets = append(d.Budgets, keystore.Budget{ID: "client", Name: "Client"})
		d.Keys = append(d.Keys, keystore.Key{ID: "secondary", Provider: keystore.Anthropic, Budget: "client", Secret: "sk-ant-api03-secondary"}, keystore.Key{ID: "chosen", Provider: keystore.Anthropic, Budget: "client", Secret: "sk-ant-api03-grant"})
		d.Rules = `def start(ctx):
    account = "alt" if ctx.project == "client #1 and co" else "claude"
    return [s for s in ctx.subscriptions if s.id == account][0]

def live(ctx):
    preferred = []
    fallback = []
    if ctx.project == "client #1 and co" and ctx.subscription.remaining <= 5:
        preferred = [b for b in ctx.api_budgets if b.id == "client" and b.key_id == "chosen"]
    if ctx.project == "unrelated":
        fallback = [b for b in ctx.api_budgets if b.id == "main"]
    return preferred + ctx.included_subscription_usage + fallback

def offer_on_exit(ctx):
    if ctx.subscription.remaining <= 5 and ctx.project == "client #1 and co":
        for s in ctx.alternative_subscriptions:
            if s.id == "claude":
                return s
`
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.srv.plans.Apply("claude", full(false, 8))
	e.srv.plans.Apply("alt", full(false, 95))
	for _, dir := range []string{client, worktree, filepath.Join(root, "other", name, "src"), name} {
		got := e.preview(t, "tool=claude&cwd="+url.QueryEscape(dir), "")
		if got.Project != name || got.Account != "alt" || got.Other != "claude" || strings.Join(got.Payments, ",") != "Client API budget,included usage" {
			t.Fatal(dir, got)
		}
	}
	if in := e.preview(t, "sub=claude&cwd="+url.QueryEscape(client), ""); in.Account != "claude" || strings.Join(in.Payments, ",") != "included usage" {
		t.Fatal(in)
	}
	if in := e.preview(t, "tool=claude&cwd=unrelated", ""); in.Account != "claude" || strings.Join(in.Payments, ",") != "included usage,Team API budget" {
		t.Fatal(in)
	}
	l := e.launch("alt")
	l.Cwd = worktree
	call := func(used float64, want string) {
		t.Helper()
		e.srv.plans.Apply("alt", full(false, used))
		st, _, _ := e.claude(t, opusBody, proxy.HdrAuto, proxy.EncodeLaunch(l))
		calls := e.p.take()
		if st != 200 || by(calls) != want || want == "key" && calls[0].h.Get("X-Api-Key") != "sk-ant-api03-grant" {
			t.Fatalf("at %g%%: %d, %s", used, st, by(calls))
		}
	}
	e.p.plan = []reply{planOK(), planOK(), planOK()}
	e.p.key = []reply{stream(claudeOK), stream(claudeOK)}
	call(94, "plan")
	call(95, "key")
	call(96, "key")
	call(5, "plan")
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		zero := 0.0
		d.Budget("client").MonthlyUSD = &zero
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	call(95, "plan")
	e.settle()
	rows, err := e.srv.db.Rollup(t.Context(), store.Filter{})
	if err != nil || len(rows) == 0 {
		t.Fatal(err, len(rows))
	}
	for _, r := range rows {
		if r.Project != name {
			t.Fatal("chart and policy project differ", r.Project)
		}
	}
}

func livePolicy(expression string) string {
	return `def start(ctx): return ctx.subscriptions[0]
def offer_on_exit(ctx): return None
def live(ctx): return ` + expression
}

func TestEncodingCannotBypassLiveRules(t *testing.T) {
	e := setupAuto(t)
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		d.Rules = livePolicy("ctx.api_budgets")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.p.key = []reply{stream(claudeOK)}
	if st, _, _ := e.claude(t, opusBody, "Content-Encoding", "identity"); st != 200 || by(e.p.take()) != "key" {
		t.Fatal(st)
	}
	if st, _, _ := e.claude(t, opusBody, "Content-Encoding", "zstd"); st != 400 || e.p.count() != 0 {
		t.Fatal(st)
	}
}

func TestThrottleAcrossMultipleKeys(t *testing.T) {
	e := setupAuto(t)
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		d.Keys = append(d.Keys, keystore.Key{ID: "second", Provider: keystore.Anthropic, Secret: "sk-ant-api03-grant"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.srv.plans.Apply("alt", full(true, 100))
	e.srv.plans.Apply("claude", full(false, 100))
	e.p.key = []reply{answer(429, `{"error":{"type":"rate_limit_error"}}`, "Retry-After", "30"), answer(401, `{"error":{"type":"authentication_error"}}`)}
	if st, _, h := e.claude(t, opusBody); st != 503 || h.Get("Retry-After") != "30" || by(e.p.take()) != "key,key" {
		t.Fatal("throttle became paid usage", st)
	}
}

func TestOfferOnExitThresholdIsAPreference(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(false, 100))
	e.srv.plans.Apply("claude", full(true, 99))
	if got := e.preview(t, "sub=alt", ""); got.Other != "" {
		t.Fatal(got)
	}
	custom := strings.Replace(routing.Default, "ctx.alternative_subscriptions if not s.near_limit]", "ctx.alternative_subscriptions]", 1)
	if got := e.preview(t, "sub=alt", custom); got.Other != "claude" {
		t.Fatal(got)
	}
}

func TestStartProjectAndOverride(t *testing.T) {
	e := setupAuto(t)
	now := time.Now()
	root := t.TempDir()
	a, b := filepath.Join(root, "a", "app"), filepath.Join(root, "b", "app")
	for _, dir := range []string{a, b} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	start := "tool=claude&cwd=" + url.QueryEscape(filepath.Join(a, "src"))
	e.srv.plans.Apply("alt", full(false, 65))
	e.srv.plans.Apply("claude", full(false, 25))
	if got := e.preview(t, start, ""); got.Account != "claude" {
		t.Fatal(got)
	}
	rec := store.Record{Provider: "anthropic", Model: "claude-opus", Account: "alt", Billing: store.BillingKey, Managed: true, TS: now.Add(-time.Hour), Status: 200, Cwd: filepath.Join(a, ".claude", "worktrees", "wf_1"), OutputTokens: 10}
	other := rec
	other.Cwd, other.Account, other.TS = b, "claude", now.Add(-time.Minute)
	failed := other
	failed.Cwd, failed.Status = a, 400
	streamError := failed
	streamError.Status, streamError.Error = 200, "response.failed"
	if err := e.srv.db.Insert(t.Context(), rec, other, failed, streamError); err != nil {
		t.Fatal(err)
	}
	if got := e.preview(t, start, ""); got.Account != "alt" || got.SubscriptionLastHere != "alt" {
		t.Fatal(got)
	}
	e.srv.plans.Apply("alt", full(true, 100))
	if got := e.preview(t, start, ""); got.Account != "claude" {
		t.Fatal("spent project login won", got)
	}
	if got := e.preview(t, start+"&resume=1", ""); got.Account != "alt" || got.Other != "claude" {
		t.Fatal("continue switched away from spent project owner", got)
	}
	if got := e.preview(t, start+"&sub=alt", ""); got.Account != "alt" || got.Other != "claude" {
		t.Fatal("override", got)
	}
	// Native sessions count too. A model-specific window only blocks its own family.
	other.SessionID, other.ResponseID, other.TS = "native", "native", now
	if err := e.srv.db.AddHistory(t.Context(), store.LogFile{Path: "native.jsonl", Project: a}, []store.Record{other}); err != nil {
		t.Fatal(err)
	}
	e.srv.plans.Apply("alt", full(false, 5))
	e.srv.plans.Apply("claude", plan.Reading{Start: time.Now(), Windows: []plan.Window{{ID: "model:fable", Match: "fable", Used: 100, Reset: now.Add(time.Hour)}}})
	if got := e.preview(t, start+"&model=opus", ""); got.Account != "claude" || got.SubscriptionLastHere != "claude" {
		t.Fatal(got)
	}
	if got := e.preview(t, start+"&model=fable", ""); got.Account != "alt" {
		t.Fatal(got)
	}
	if got := e.preview(t, "tool=codex", ""); got.Account != "codex" {
		t.Fatal(got)
	}
}

// Move the budget clock across midnight without changing the launch or
// the plan. Both requests use the same client, login and run ID.
type budgetClock struct {
	*limits.Tracker
	at time.Time
}

func (b *budgetClock) Status(fp string, _ time.Time) limits.Status {
	return b.Tracker.Status(fp, b.at)
}

func TestLiveClaudeMonthlyRollover(t *testing.T) {
	e := setupAuto(t)
	loc := time.FixedZone("PST", -8*3600)
	midnight := time.Date(2027, 1, 1, 0, 0, 0, 0, loc)
	amount := 100.0
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		d.Budgets[0].MonthlyUSD = &amount
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tracker := limits.New(report.Calendar{Loc: loc, FiscalStart: time.February}, e.srv.keys.Data, func(_ context.Context, from, _ time.Time) (map[string]float64, error) {
		if from.Before(midnight) {
			return map[string]float64{keystore.Fingerprint(oaiKey): amount + 1}, nil
		}
		return nil, nil
	})
	clock := &budgetClock{tracker, midnight.Add(-time.Second)}
	e.srv.proxy.Limiter = clock
	e.srv.plans.Apply("alt", full(false, 97))
	e.srv.plans.Apply("claude", full(false, 40))
	if got := e.preview(t, "sub=alt", ""); strings.Join(got.Payments, ",") != "included usage" {
		t.Fatal(got)
	}
	if got := e.preview(t, "sub=alt&exhausted=1", routing.Default); len(got.Payments) != 0 || got.Other != "claude" || !strings.Contains(got.Spent, "Simulating") {
		t.Fatal(got)
	}
	if got := e.preview(t, "sub=alt&exhausted=1", ""); got.Spent != "" || got.Payments[0] != "included usage" {
		t.Fatal("simulation leaked out of draft", got)
	}
	e.srv.plans.Apply("alt", full(false, 100))
	if st, _, _ := e.claude(t, opusBody, "User-Agent", inTerminal); st != 400 || e.p.count() != 0 {
		t.Fatal("attempted to pay before the budget reset")
	}
	clock.at = midnight
	if got := e.preview(t, "sub=alt", ""); strings.Join(got.Payments, ",") != "Team API budget" || got.Other != "claude" {
		t.Fatal(got)
	}
	e.p.key = []reply{stream(claudeOK), stream(claudeOK)}
	if st, _, _ := e.claude(t, opusBody, "User-Agent", inTerminal); st != 200 || by(e.p.take()) != "key" {
		t.Fatal("exhausted subscription did not use the renewed budget")
	}
	// If the subscription runs out after midnight, the same turn continues on the API.
	e.srv.plans.Apply("alt", full(false, 97))
	e.p.plan = []reply{weekGone()}
	if st, _, _ := e.claude(t, opusBody, "User-Agent", inTerminal); st != 200 || by(e.p.take()) != "plan,key" {
		t.Fatal("provider refusal did not fall through to the funded key")
	}
}

func TestStartAvoidsPaidBoundary(t *testing.T) {
	for _, tool := range []string{"claude", "codex"} {
		t.Run(tool, func(t *testing.T) {
			e := setupAuto(t)
			dir := t.TempDir()
			if err := e.srv.keys.Update(func(d *keystore.Data) error {
				d.Sub("alt").Tool = tool
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			d := e.srv.keys.Data()
			path := plan.LoginFile(tool, d.Sub("alt").Dir)
			if tool == "codex" {
				if err := os.WriteFile(path, []byte(`{"tokens":{"access_token":"alt"}}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			rec := store.Record{TS: time.Now(), Status: 200, Provider: string(keystore.ProviderOf(tool)), Model: "test", Account: "alt", Cwd: dir}
			if err := e.srv.db.Insert(t.Context(), rec); err != nil {
				t.Fatal(err)
			}
			e.srv.plans.Apply("alt", full(true, 99))
			e.srv.plans.Apply(tool, full(true, 20))
			query := "tool=" + tool + "&cwd=" + url.QueryEscape(dir)
			if got := e.preview(t, query, ""); got.SubscriptionLastHere != "alt" || got.Account != tool || got.Payments[0] != "included usage" {
				t.Fatal("skipped safe subscription", got)
			}
			if got := e.preview(t, query+"&sub=alt", ""); got.Account != "alt" || got.Payments[0] != "Team API budget" {
				t.Fatal("override ignored", got)
			}
			e.srv.plans.Apply(tool, full(false, 100))
			if got := e.preview(t, query, ""); got.Account != "alt" || got.Payments[0] != "Team API budget" {
				t.Fatal("near-limit login lost", got)
			}
			// Keep good cached usage but replace the login between polls.
			e.srv.plans.Apply("alt", full(false, 20))
			if err := os.WriteFile(path, []byte(`{"OPENAI_API_KEY":"test"}`), 0600); err != nil {
				t.Fatal(err)
			}
			if got := e.preview(t, query, ""); got.Account != tool || got.Other != "" {
				t.Fatal("selected a stale subscription", got)
			}
			if got := e.preview(t, query+"&sub="+tool, ""); got.Other != "" {
				t.Fatal("offered a stale subscription", got)
			}
		})
	}
}

func TestThrottleReevaluatesEligibility(t *testing.T) {
	for _, c := range []struct{ live, want string }{
		{`ctx.included_subscription_usage if ctx.subscription.eligible("included_subscription_usage") else ctx.api_budgets`, "plan,key"},
		{`ctx.api_budgets if ctx.subscription.eligible("api_budget") else ctx.included_subscription_usage`, "key,plan"},
	} {
		e := setupAuto(t)
		e.srv.plans.Apply("alt", full(false, 20))
		if err := e.srv.keys.Update(func(d *keystore.Data) error {
			d.Rules = livePolicy(c.live)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		slow := answer(429, `{"error":{"type":"rate_limit_error","message":"slow down"}}`, "Retry-After", "60")
		e.p.plan, e.p.key = []reply{slow}, []reply{stream(claudeOK)}
		if c.want == "key,plan" {
			e.p.plan, e.p.key = []reply{planOK()}, []reply{slow}
		}
		if st, _, _ := e.claude(t, opusBody); st != 200 || by(e.p.take()) != c.want {
			t.Fatal(c, st)
		}
	}
}

func TestReviewKeepsSpentPlanAndSession(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("codex", full(true, 100))
	e.p.key = []reply{stream(codexOK)}
	if st, _ := e.codex(t, astraBody); st != 200 || by(e.p.take()) != "key" {
		t.Fatal(st)
	}
	before, ok := e.srv.plans.Run("run-codex")
	if !ok || before.Model != "gpt-6.2-astra" {
		t.Fatal(before)
	}
	body := strings.ReplaceAll(astraBody, before.Model, store.CodexAutoReview)
	if in := e.preview(t, "sub=codex&model="+store.CodexAutoReview, ""); in.Spent != "" || strings.Join(in.Payments, ",") != "included usage" {
		t.Fatal(in)
	}
	e.p.plan = []reply{answer(200, `{"id":"review","model":"codex-auto-review","usage":{"input_tokens":30,"output_tokens":10}}`)}
	if st, _ := e.codex(t, body); st != 200 || by(e.p.take()) != "plan" {
		t.Fatal(st)
	}
	if after, _ := e.srv.plans.Run("run-codex"); after != before || e.srv.plans.Spent("codex", before.Model) == nil {
		t.Fatal(after)
	}
	if r := e.rows(t)[0]; r.Billing != store.BillingIncluded || r.Managed || r.CostUSD != 0 {
		t.Fatal(r)
	}
	e.p.plan = []reply{answer(429, `{"error":{"code":"usage_limit_reached"}}`)}
	if st, _ := e.codex(t, body); st != 429 || by(e.p.take()) != "plan" {
		t.Fatal("retried review on API", st)
	}
}

func TestProviderEligibilityAndCreditFirst(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(true, 100))
	e.srv.plans.Apply("claude", full(false, 100))
	e.srv.plans.Apply("codex", full(false, 100))
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		amount := 100.0
		d.Budgets = append(d.Budgets, keystore.Budget{ID: "grant", Name: "Grant", MonthlyUSD: &amount, Credit: &keystore.Credit{Expires: time.Now().Add(24 * time.Hour)}})
		// Put the credit last and deliberately point a Codex key at it too.
		d.Keys = append(d.Keys, keystore.Key{ID: "grant", Provider: keystore.Anthropic, Budget: "grant", Secret: "sk-ant-api03-grant"})
		d.Key("oai").Budget = "grant"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	draft := livePolicy(`ctx.api_budgets + ctx.api_credits if ctx.subscription.eligible("api_credit") else []`)
	for _, c := range []struct{ query, rules, want string }{
		{"sub=alt&mode=print", "", "Grant API credit,Team API budget,paid usage credits"},
		{"sub=alt", "", "Team API budget,paid usage credits"},
		{"sub=alt&mode=print", draft, "Team API budget,Grant API credit"},
		{"sub=alt", draft, ""},
		{"tool=codex", draft, ""},
		{"tool=codex", "", ""},
	} {
		if in := e.preview(t, c.query, c.rules); strings.Join(in.Payments, ",") != c.want {
			t.Errorf("%s: %+v", c.query, in)
		}
	}
	e.p.key = []reply{stream(claudeOK), stream(claudeOK)}
	for ua, want := range map[string]string{inPrint: "sk-ant-api03-grant", inTerminal: antKey} {
		st, body, _ := e.claude(t, opusBody, "User-Agent", ua)
		got := e.p.take()
		if st != 200 || len(got) != 1 || got[0].h.Get("X-Api-Key") != want {
			t.Fatalf("wrong funding for %s: %d %s", ua, st, body)
		}
	}
	if st, _ := e.codex(t, astraBody); st != 400 || len(e.p.take()) != 0 {
		t.Fatal("Claude credit paid for Codex")
	}
}

func TestAPIThenSubscription(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(false, 10))
	e.srv.plans.Apply("codex", full(false, 10))
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		amount := 100.0
		d.Budgets = append(d.Budgets, keystore.Budget{ID: "grant", Name: "Grant", MonthlyUSD: &amount, Credit: &keystore.Credit{Expires: time.Now().Add(24 * time.Hour)}})
		d.Keys = append(d.Keys, keystore.Key{ID: "grant", Provider: keystore.Anthropic, Budget: "grant", Secret: "sk-ant-api03-grant"})
		d.Rules = `def start(ctx): return max(ctx.subscriptions, key = lambda s: s.remaining)
def live(ctx): return ctx.api_credits + ctx.api_budgets + ctx.included_subscription_usage + ctx.usage_credits
def offer_on_exit(ctx):
    if ctx.subscription.exhausted and ctx.alternative_subscriptions:
        return max(ctx.alternative_subscriptions, key = lambda s: s.remaining)
`
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, want string }{
		{"sub=alt&mode=print", "Grant API credit,Team API budget,included usage"},
		{"sub=alt", "Team API budget,included usage"},
		{"tool=codex", "Team API budget,included usage"},
	} {
		if got := e.preview(t, tc.query, ""); strings.Join(got.Payments, ",") != tc.want {
			t.Fatal(tc, got)
		}
	}
	// A monthly grant can also outrank the subscription while ordinary API usage stays last.
	draft := strings.Replace(e.srv.keys.Data().Rules, "ctx.api_budgets + ctx.included_subscription_usage", "ctx.included_subscription_usage + ctx.api_budgets", 1)
	if got := e.preview(t, "sub=alt&mode=print", draft); strings.Join(got.Payments, ",") != "Grant API credit,included usage,Team API budget" {
		t.Fatal(got)
	}
	// A healthy subscription is still available on the same request if API funding fails.
	rejected := answer(401, `{"error":{"type":"authentication_error","message":"invalid key"}}`)
	e.p.key = []reply{stream(claudeOK), rejected, rejected, rejected}
	e.p.plan = []reply{planOK(), stream(codexOK)}
	if st, _, _ := e.claude(t, opusBody, "User-Agent", inPrint); st != 200 {
		t.Fatal(st)
	}
	if got := e.p.take(); by(got) != "key" || got[0].h.Get("X-Api-Key") != "sk-ant-api03-grant" {
		t.Fatal("grant was not first")
	}
	if st, _, _ := e.claude(t, opusBody, "User-Agent", inPrint); st != 200 {
		t.Fatal(st)
	}
	if got := e.p.take(); by(got) != "key,key,plan" || got[0].h.Get("X-Api-Key") != "sk-ant-api03-grant" || got[1].h.Get("X-Api-Key") != antKey || got[2].h.Get("Authorization") != oauthTok {
		t.Fatal("unexpected fallback", by(got))
	}
	if st, _ := e.codex(t, astraBody); st != 200 || by(e.p.take()) != "key,plan" {
		t.Fatal("codex fallback", st)
	}
}

func TestRoutingEditsAndLivePolicy(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(false, 30))
	e.srv.plans.Apply("claude", full(false, 40))
	source := `def start(ctx):
    return [s for s in ctx.subscriptions if s.id == "claude" or ctx.tool == "codex"][0]
def live(ctx):
    if ctx.tool == "codex":
        return ctx.included_subscription_usage
    return ctx.api_budgets if ctx.model == "claude-opus-5-5" else []
def offer_on_exit(ctx):
    if ctx.subscription.remaining != None and ctx.subscription.remaining < 75 and ctx.alternative_subscriptions:
        return ctx.alternative_subscriptions[0]
`
	if in := e.preview(t, "tool=claude", source); in.Account != "claude" || len(in.Payments) != 0 {
		t.Fatal(in)
	}
	if e.srv.keys.Data().Rules != routing.Default {
		t.Fatal("preview persisted")
	}
	if in := e.preview(t, "tool=claude&sub=alt&model=claude-opus-5-5", source); in.Account != "alt" || in.Other != "claude" || len(in.Payments) != 1 {
		t.Fatal(in)
	}
	write := func(edit ruleEdit) int {
		b, _ := json.Marshal(edit)
		return e.admin(t, "POST", "/api/routing", string(b), nil)
	}
	e.p.plan = []reply{planOK()}
	if st, _, _ := e.claude(t, opusBody); st != 200 || by(e.p.take()) != "plan" {
		t.Fatal("first request")
	}
	if write(ruleEdit{Rules: source}) != 200 {
		t.Fatal("save")
	}
	stale := routing.Default
	if write(ruleEdit{Rules: stale, Previous: &stale}) != 400 || write(ruleEdit{Rules: "invalid"}) != 400 {
		t.Fatal("stale or invalid write accepted")
	}
	if e.srv.keys.Data().Rules != source {
		t.Fatal("failed write changed rules")
	}
	e.p.key = []reply{stream(claudeOK)}
	if st, _, _ := e.claude(t, opusBody); st != 200 || by(e.p.take()) != "key" {
		t.Fatal("rules ignored in existing session")
	}
	if st, _, _ := e.claude(t, strings.ReplaceAll(opusBody, "opus", "haiku")); st != 400 || len(e.p.take()) != 0 {
		t.Fatal("implicit fallback")
	}
	if got := e.preview(t, "tool=codex", ""); len(got.Payments) != 1 || got.Payments[0] != "included usage" {
		t.Fatal(got)
	}
	if st := e.admin(t, "GET", "/api/auto?tool=codex&sub=alt", "", nil); st != 404 {
		t.Fatal("accepted mismatched override")
	}
}

func TestRoutingRunway(t *testing.T) {
	e := setupAuto(t)
	now := time.Now()
	reset := now.Add(3 * 24 * time.Hour)
	for _, x := range []struct {
		id         string
		used, prev float64
	}{{"alt", 40, 10}, {"claude", 70, 69}} {
		e.srv.plans.Apply(x.id, plan.Reading{Start: now, Windows: []plan.Window{{ID: "7d", Label: "Weekly", Reset: reset, Used: x.used}}})
		err := e.srv.db.AddLimitReading(t.Context(), x.id, "7d", store.LimitReading{TS: now.Add(-4 * time.Hour), Resets: reset, Used: x.prev})
		if err != nil {
			t.Fatal(err)
		}
	}
	draft := `def start(ctx):
    long = [s for s in ctx.subscriptions if s.runway_hours != None and s.runway_hours > 4]
    if long:
        return max(long, key = lambda s: s.runway_hours)
    return max(ctx.subscriptions, key = lambda s: s.remaining)
def live(ctx):
    if ctx.subscription.runway_hours < 4:
        return ctx.api_budgets + ctx.included_subscription_usage
    return ctx.included_subscription_usage
def offer_on_exit(ctx):
    if ctx.subscription.runway_hours < 4 and ctx.alternative_subscriptions:
        return ctx.alternative_subscriptions[0]
`
	if in := e.preview(t, "tool=claude", draft); in.Account != "claude" || in.Other != "" {
		t.Fatal(in)
	}
	if in := e.preview(t, "sub=alt", draft); in.Other != "claude" || len(in.Payments) != 2 || in.Payments[0] != "Team API budget" {
		t.Fatal(in)
	}
}

func TestPreviewBudgetBalances(t *testing.T) {
	e := setupAuto(t)
	now := time.Now()
	amount, grant := 2000.0, 100.0
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		d.Budgets[0].MonthlyUSD = &amount
		d.Budgets = append(d.Budgets, keystore.Budget{ID: "grant", Name: "Grant", MonthlyUSD: &grant,
			Credit: &keystore.Credit{Expires: now.Add(24 * time.Hour)}}, keystore.Budget{ID: "other", Name: "Other"})
		d.Keys = append(d.Keys, keystore.Key{ID: "grant", Provider: keystore.Anthropic, Budget: "grant", Secret: "sk-ant-api03-grant"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fp := keystore.Fingerprint(antKey)
	e.srv.limits.Observe(now, fp, amount+2)
	e.srv.forecasts.at = now
	e.srv.forecasts.rates = map[string]float64{"budget:main": 500}
	rules := `def start(ctx):
    if ctx.subscriptions[0].eligible("api_budget"):
        return ctx.subscriptions[0]
    return ctx.subscriptions[1]
def live(ctx):
    credit = [b for b in ctx.api_credits if b.usd_left >= 10]
    budgets = [b for b in ctx.api_budgets if b.remaining >= 50 and b.usd_left >= 1000 and b.runway_hours >= 2]
    return credit + budgets
def offer_on_exit(ctx): return None
`
	const path = "/api/routing/preview?tool=claude&exhausted=1"
	preview := func(query string, left, credit float64, wantSub, wantPay string) {
		t.Helper()
		input := RoutingPreview{Rules: rules, BudgetLeft: map[string]*float64{"main": &left, "grant": &credit}}
		body, _ := json.Marshal(input)
		var out AutoInfo
		if st := e.admin(t, "POST", path+query, string(body), &out); st != 200 || out.Account != wantSub ||
			strings.Join(out.Payments, ",") != wantPay || out.BudgetLeft["main"] == nil || *out.BudgetLeft["main"] != left {
			t.Fatalf("preview %g/%g: %d %+v", left, credit, st, out)
		}
	}
	preview("", 1000, 11, "alt", "Team API budget")
	preview("&mode=print", 1000, 11, "alt", "Grant API credit,Team API budget")
	preview("&mode=print", 999.99, 10.99, "alt", "")
	preview("&mode=print", 0, 11, "claude", "Grant API credit")
	e.srv.plans.BlockKey(fp, "paused", time.Minute)
	preview("", 2000, 0, "claude", "")
	e.srv.plans.KeyWorked(fp)
	if got := e.preview(t, "tool=claude&exhausted=1", rules); got.Account != "claude" || len(got.Payments) != 0 {
		t.Fatal("preview leaked into later decisions", got)
	}
	if st := e.srv.limits.Status(fp, time.Now()); !st.Blocked || st.SpentUSD != amount+2 || e.srv.keys.Data().Rules != routing.Default || e.p.count() != 0 {
		t.Fatal("preview changed live state or sent a request", st)
	}
	for _, value := range []string{`{"main":2001}`, `{"main":-1}`, `{"main":null}`, `{"missing":1}`, `{"other":50}`} {
		body := `{"rules":"def start(ctx): return None\ndef live(ctx): return ctx.included_subscription_usage\ndef offer_on_exit(ctx): return None","budget_left":` + value + "}"
		if st := e.admin(t, "POST", path, body, nil); st != 400 {
			t.Fatal("invalid simulated balance accepted", value, st)
		}
	}
	if st := e.admin(t, "POST", "/api/routing", `{"rules":"def start(ctx): return None\ndef live(ctx): return ctx.included_subscription_usage\ndef offer_on_exit(ctx): return None","budget_left":{"main":99}}`, nil); st != 400 {
		t.Fatal("save accepted preview settings")
	}
}

func TestSpentRunwayAndFastExit(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(false, 100))
	e.srv.plans.Apply("claude", full(false, 20))
	draft := strings.Replace(routing.Default, "if not ctx.subscription.exhausted:", "if ctx.subscription.runway_hours == None or ctx.subscription.runway_hours >= 0.5:", 1)
	if got := e.preview(t, "sub=alt", draft); got.Other != "claude" {
		t.Fatal(got)
	}
	e.p.key = []reply{stream(claudeOK)}
	if st, _, _ := e.claude(t, strings.Replace(opusBody, "{", `{"speed":"fast",`, 1)); st != 200 {
		t.Fatal(st)
	}
	if got := e.preview(t, "sub=alt&run=run-alt", draft); got.Other != "" || got.Session == "" {
		t.Fatal(got)
	}
}

func TestBudgetForecastAndKeyHealth(t *testing.T) {
	e := setupAuto(t)
	now := time.Now()
	if now.UTC().Day() == 1 && now.UTC().Hour() < 2 {
		t.Skip("not enough time in the new month for a two-hour reading")
	}
	amount := 100.0
	if err := e.srv.keys.Update(func(d *keystore.Data) error { d.Budgets[0].MonthlyUSD = &amount; return nil }); err != nil {
		t.Fatal(err)
	}
	fp := keystore.Fingerprint(antKey)
	r := store.Record{TS: now.Add(-time.Hour), Provider: "anthropic", KeyFP: fp, KeyID: "ant", Managed: true, Account: "alt", Model: "claude-opus", Billing: store.BillingKey, CostUSD: 50, OutputTokens: 1}
	if err := e.srv.db.Insert(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	e.srv.recomputeSpend()
	e.srv.plans.Apply("alt", full(false, 100))
	draft := livePolicy(`[b for b in ctx.api_budgets if b.usd_left >= 45 and b.remaining >= 50 and 1 < b.runway_hours and b.runway_hours < 3]`)
	if in := e.preview(t, "sub=alt", draft); len(in.Payments) != 1 {
		t.Fatal(in)
	}
	e.srv.plans.BlockKey(fp, "temporarily paused", time.Minute)
	if in := e.preview(t, "sub=alt", draft); len(in.Payments) != 0 || !strings.Contains(strings.Join(in.Skipped, " "), "paused") {
		t.Fatal(in)
	}
	e.srv.plans.KeyWorked(fp)
	e.srv.limits.Observe(now, fp, 10)
	if in := e.preview(t, "sub=alt", draft); len(in.Payments) != 0 {
		t.Fatal("cached rate hid newer spend", in)
	}
}

func TestOfferOnExitAndPaidOverage(t *testing.T) {
	e := setupAuto(t)
	e.spend(t)
	e.srv.plans.Apply("alt", full(true, 100))
	e.srv.plans.Apply("claude", full(false, 5))
	if in := e.preview(t, "sub=alt", ""); in.Other != "claude" || len(in.Payments) != 0 {
		t.Fatal(in)
	}
	draft := strings.Replace(routing.Default, "if not ctx.subscription.exhausted:", "if True:", 1)
	if in := e.preview(t, "sub=alt", draft); in.Other != "" || strings.Join(in.Payments, ",") != "paid usage credits" {
		t.Fatal(in)
	}
	e.srv.plans.Apply("claude", full(false, 100))
	if in := e.preview(t, "tool=claude", ""); in.Account != "alt" || in.Other != "" || len(in.Payments) != 1 {
		t.Fatal(in)
	}
	e.srv.plans.NoCredits("alt", "out_of_credits", time.Now())
	if in := e.preview(t, "sub=alt", draft); len(in.Payments) != 0 {
		t.Fatal(in)
	}
}

func TestExplainAndRuntimeIsolation(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(false, 20))
	for _, tc := range []struct{ tool, mode string }{{"claude", "sdk"}, {"claude", "print"}, {"codex", "exec"}, {"codex", "interactive"}} {
		policy := livePolicy(`ctx.api_budgets if ctx.mode == "` + tc.mode + `" else []`)
		b, _ := json.Marshal(RoutingPreview{Rules: policy, Explain: true})
		var out AutoInfo
		if st := e.admin(t, "POST", "/api/routing/preview?tool="+tc.tool+"&mode="+tc.mode, string(b), &out); st != 200 || len(out.Payments) != 1 || !strings.Contains(strings.Join(out.Trace, " "), "[True]") {
			t.Fatal(st, out)
		}
	}
	// Deliberately declining to launch must still explain the decision.
	b, _ := json.Marshal(RoutingPreview{Rules: "def start(ctx): return None\ndef offer_on_exit(ctx): return None\ndef live(ctx): return []", Explain: true})
	var declined AutoInfo
	if st := e.admin(t, "POST", "/api/routing/preview?tool=claude", string(b), &declined); st != 200 || declined.Account != "" || !strings.Contains(strings.Join(declined.Trace, " "), "start -> None") || len(declined.Skipped) == 0 {
		t.Fatal(st, declined)
	}
	// A runtime error must never fall back to a paid source automatically.
	if err := e.srv.keys.Update(func(d *keystore.Data) error { d.Rules = livePolicy("ctx.api_budgets[99]"); return nil }); err != nil {
		t.Fatal(err)
	}
	if st, body, _ := e.claude(t, opusBody); st != 400 || !strings.Contains(body, "routing.star") || e.p.count() != 0 {
		t.Fatal(st, body)
	}
}

func BenchmarkLiveDecision(b *testing.B) {
	for _, tc := range []struct {
		name     string
		used     float64
		payments int
		offer    bool
	}{
		{"included_subscription_usage", 25, 2, false},
		{"exhausted", 100, 1, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			e := setupAuto(b)
			e.srv.plans.Apply("alt", full(false, tc.used))
			e.srv.plans.Apply("claude", full(false, 35))
			q := proxy.Session{Tool: "claude", Account: "alt", Project: "demo", Model: "claude-opus-5-6", App: true}
			b.ReportAllocs()
			for b.Loop() {
				d := e.srv.keys.Data()
				got := e.srv.proxy.Select(b.Context(), &d, q, nil)
				if len(got.Payments) != tc.payments || (got.Other != nil) != tc.offer || len(got.Trace) > 0 {
					b.Fatal(got)
				}
			}
		})
	}
}
