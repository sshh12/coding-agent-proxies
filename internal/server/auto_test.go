package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/proxy"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

const (
	oauthTok = "Bearer sk-ant-oat01-login"
	gptTok   = "Bearer chatgpt-login"
	antKey   = "sk-ant-api03-credits"
	oaiKey   = "sk-proj-credits"
)

// got is one request a fake provider received. by is "plan" or "key".
type got struct {
	by, host, path, body string
	h                    http.Header
}

type reply func(w http.ResponseWriter)

// provider answers from a script: one reply per request, in order, per payer.
type provider struct {
	mu   sync.Mutex
	plan []reply
	key  []reply
	got  []got
}

func (p *provider) serve(host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g := got{by: "plan", host: host, path: r.URL.RequestURI(), body: string(b), h: r.Header.Clone()}
		if r.Header.Get("X-Api-Key") == antKey || r.Header.Get("Authorization") == "Bearer "+oaiKey {
			g.by = "key"
		}
		p.mu.Lock()
		p.got = append(p.got, g)
		q := &p.plan
		if g.by == "key" {
			q = &p.key
		}
		var f reply
		if len(*q) > 0 {
			f, *q = (*q)[0], (*q)[1:]
		}
		p.mu.Unlock()
		if f == nil {
			w.WriteHeader(599)
			return
		}
		f(w)
	}
}

func (p *provider) take() []got {
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.got
	p.got = nil
	return g
}

func (p *provider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.got)
}

func by(gs []got) string {
	var s []string
	for _, g := range gs {
		s = append(s, g.by)
	}
	return strings.Join(s, ",")
}

func answer(status int, body string, kv ...string) reply {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i < len(kv); i += 2 {
			w.Header().Set(kv[i], kv[i+1])
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func stream(events []string, kv ...string) reply {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < len(kv); i += 2 {
			w.Header().Set(kv[i], kv[i+1])
		}
		for _, e := range events {
			fmt.Fprintf(w, "data: %s\n\n", e)
			w.(http.Flusher).Flush()
		}
	}
}

const u = "anthropic-ratelimit-unified-"

var claudeOK = []string{
	`{"type":"message_start","message":{"id":"m","model":"claude-opus-5-5","usage":{"input_tokens":1000000,"output_tokens":1}}}`,
	`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
	`{"type":"message_delta","usage":{"output_tokens":10}}`, `{"type":"message_stop"}`,
}

var codexOK = []string{
	`{"type":"response.created","response":{"id":"r"}}`,
	`{"type":"response.output_item.added","item":{"type":"message"}}`,
	`{"type":"response.completed","response":{"id":"r","model":"gpt-6.2-astra","usage":{"input_tokens":200000,"output_tokens":10}}}`,
}

func planOK() reply {
	return stream(claudeOK, u+"status", "allowed", u+"7d-status", "allowed", u+"7d-utilization", "0.5")
}

func weekGone(kv ...string) reply {
	return answer(429, `{"type":"error","error":{"type":"rate_limit_error","message":"You've hit your weekly limit"}}`,
		append([]string{u + "status", "rejected", u + "7d-status", "rejected", u + "7d-utilization", "1", u + "7d-reset", fmt.Sprint(time.Now().Add(30 * time.Hour).Unix()),
			u + "representative-claim", "seven_day"}, kv...)...)
}

type autoEnv struct {
	*env
	p *provider
}

func setupAuto(t *testing.T) *autoEnv {
	t.Helper()
	t.Setenv("CAP_HOME", t.TempDir())
	p := &provider{}
	api, chat := httptest.NewServer(p.serve("api")), httptest.NewServer(p.serve("chatgpt"))
	t.Cleanup(api.Close)
	t.Cleanup(chat.Close)
	srv, err := New(Config{Addr: "127.0.0.1:0", AnthropicUpstream: api.URL, OpenAIUpstream: api.URL, ChatGPTUpstream: chat.URL, NoPolling: true, Calendar: report.Calendar{Loc: time.UTC, FiscalStart: time.February}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.keys.Update(func(d *keystore.Data) error {
		now := time.Now()
		d.Keys = []keystore.Key{
			{ID: "ant", Provider: keystore.Anthropic, Label: "ant", Secret: antKey, CreatedAt: now, UpdatedAt: now},
			{ID: "oai", Provider: keystore.OpenAI, Label: "oai", Secret: oaiKey, CreatedAt: now, UpdatedAt: now},
		}
		d.Subscriptions = []keystore.Subscription{
			{ID: "alt", Tool: keystore.ToolClaude, Name: "My Claude Alt", Dir: t.TempDir()},
			{ID: "claude", Tool: keystore.ToolClaude, Name: "My Claude", Dir: t.TempDir()},
			{ID: "codex", Tool: keystore.ToolCodex, Name: "My Codex", Dir: t.TempDir()},
		}
		d.Budgets[0].Name = "Team"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d := srv.keys.Data()
	e := &autoEnv{&env{srv: srv, clientTok: d.Clients[0].Token, adminTok: d.AdminToken}, p}
	e.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(func() { e.ts.Close(); srv.db.Close() })
	return e
}

func (e *autoEnv) launch(sub string) proxy.Launch {
	return proxy.Launch{Token: e.clientTok, Run: "run-" + sub, Cwd: `C:\dev\x`, Client: "claude-code", Sub: sub, Ask: true}
}

func (e *autoEnv) claude(t *testing.T, body string, extra ...string) (int, string, http.Header) {
	t.Helper()
	h := map[string]string{
		"Authorization": oauthTok, "Anthropic-Beta": "claude-code-20250219,oauth-2025-04-20,context-1m-2025-08-07",
		proxy.HdrAuto: proxy.EncodeLaunch(e.launch("alt")), proxy.HdrClient: "claude-code", "X-Claude-Code-Session-Id": "sess-1",
	}
	for i := 0; i < len(extra); i += 2 {
		if h[extra[i]] = extra[i+1]; extra[i+1] == "" {
			delete(h, extra[i])
		}
	}
	resp := e.do(t, "POST", "/anthropic/v1/messages?beta=true", h, body)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func (e *autoEnv) codex(t *testing.T, body string) (int, string) {
	t.Helper()
	l := e.launch("codex")
	l.Client = "codex"
	resp := e.do(t, "POST", "/c/"+proxy.EncodeLaunch(l)+"/openai/v1/responses",
		map[string]string{"Authorization": gptTok, "Chatgpt-Account-Id": "acc", "X-Codex-Turn-State": "state", "Session_id": "sess-2"}, body)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const (
	opusBody  = `{"model":"claude-opus-5-5","metadata":{"user_id":"x"},  "messages":[{"role":"user","content":"hi"}]}`
	astraBody = `{"model":"gpt-6.2-astra","input":[{"type":"message","role":"user","content":"hi"}],"client_metadata":{"a":"b"}}`
)

func TestAutoStaysOnThePlan(t *testing.T) {
	e := setupAuto(t)
	e.p.plan = []reply{planOK()}
	st, body, _ := e.claude(t, opusBody)
	g := e.p.take()
	if st != 200 || by(g) != "plan" || !strings.Contains(body, `"text":"hi"`) {
		t.Fatalf("%d %s %s", st, by(g), body)
	}
	if g[0].body != opusBody || g[0].h.Get("Authorization") != oauthTok || g[0].path != "/v1/messages?beta=true" || !strings.Contains(g[0].h.Get("Anthropic-Beta"), "oauth-2025-04-20") {
		t.Errorf("the CLI's own request was changed: %+v", g[0])
	}
	for k := range g[0].h {
		if strings.HasPrefix(k, "X-Cap") {
			t.Errorf("%s was sent to the provider", k)
		}
	}
	r := e.rows(t)[0]
	if r.Billing != store.BillingIncluded || r.CostUSD != 0 || r.ValueUSD <= 0 || r.Account != "alt" || r.Managed || r.KeyLabel != "My Claude Alt" || r.Project != "x" {
		t.Errorf("%+v", r)
	}
	if s := e.srv.limits.Status("", time.Now()); s.SpentUSD != 0 {
		t.Errorf("plan usage counted against the API budget: %v", s.SpentUSD)
	}
}

func TestAutoMovesToAPICreditsAndBack(t *testing.T) {
	e := setupAuto(t)
	e.p.plan, e.p.key = []reply{weekGone()}, []reply{stream(claudeOK), stream(claudeOK)}
	st, body, _ := e.claude(t, opusBody)
	g := e.p.take()
	if st != 200 || by(g) != "plan,key" || !strings.Contains(body, `"text":"hi"`) {
		t.Fatalf("the switch wasn't seamless: %d %s %s", st, by(g), body)
	}
	k := g[1]
	if k.h.Get("Authorization") != "" || k.h.Get("X-Api-Key") != antKey || k.h.Get("Anthropic-Beta") != "claude-code-20250219,context-1m-2025-08-07" || k.body != opusBody {
		t.Errorf("request on the API key: %+v", k)
	}
	if e.claude(t, opusBody); by(e.p.take()) != "key" {
		t.Error("a used-up plan was asked again")
	}
	r := e.rows(t)[0]
	if r.Billing != store.BillingKey || !r.Managed || r.CostUSD <= 0 || r.KeyID != "ant" || r.Account != "alt" {
		t.Errorf("%+v", r)
	}
	if s := e.srv.limits.Status("", time.Now()); s.SpentUSD <= 0 {
		t.Error("the API budget didn't count against the budget")
	}
	// The plan resets early: the usage page says so, and the same session goes back.
	e.srv.plans.Apply("alt", plan.Reading{Start: time.Now(), Full: true, Windows: []plan.Window{{ID: "7d", Used: 1, Reset: time.Now().Add(time.Hour)}}, Paid: &plan.Paid{Known: true}})
	e.p.plan = []reply{planOK()}
	if e.claude(t, opusBody); by(e.p.take()) != "plan" {
		t.Error("didn't return to the plan after a reset")
	}
}

func TestAutoFableOnly(t *testing.T) {
	e := setupAuto(t)
	fable := strings.Replace(opusBody, "opus-5-5", "fable-5-2", 1)
	e.p.plan = []reply{answer(429, `{"type":"error","error":{"type":"rate_limit_error","message":"x"}}`, u+"status", "rejected", u+"7d-status", "allowed_warning", u+"7d-utilization", "0.8",
		u+"representative-claim", "seven_day_overage_included", u+"reset", fmt.Sprint(time.Now().Add(time.Hour).Unix())), planOK()}
	e.p.key = []reply{stream(claudeOK), stream(claudeOK)}
	e.claude(t, fable)
	e.claude(t, fable)
	e.claude(t, opusBody)
	if s := by(e.p.take()); s != "plan,key,key,plan" {
		t.Errorf("fable, fable, opus went to %s", s)
	}
}

// spend puts the API budget over its limit.
func (e *autoEnv) spend(t *testing.T) {
	t.Helper()
	lim := 0.000001
	if err := e.srv.keys.Update(func(d *keystore.Data) error { d.Budgets[0].MonthlyUSD = &lim; return nil }); err != nil {
		t.Fatal(err)
	}
	e.srv.limits.Observe(time.Now(), keystore.Fingerprint(antKey), 1)
	if !e.srv.limits.Status(keystore.Fingerprint(oaiKey), time.Now()).Blocked {
		t.Fatal("budget not reached")
	}
}

func full(on bool, used float64) plan.Reading {
	return plan.Reading{Start: time.Now(), Full: true, Paid: &plan.Paid{Known: true, Enabled: on, CanPay: on},
		Windows: []plan.Window{{ID: "7d", Label: "Weekly", Used: used, Reset: time.Now().Add(30 * time.Hour)}}}
}

func TestAutoNeverChangesSubscription(t *testing.T) {
	e := setupAuto(t)
	e.spend(t)
	e.srv.plans.Apply("alt", full(true, 100))
	e.srv.plans.Apply("claude", full(false, 10))
	st, body, _ := e.claude(t, opusBody)
	if n := len(e.p.take()); st != 400 || n != 0 || !strings.Contains(body, "Claude still has included usage") || !strings.Contains(body, "press s") {
		t.Fatalf("%d after %d requests: %s", st, n, body)
	}
	if !strings.Contains(body, "this month's API budget is used up") {
		t.Errorf("doesn't say why the API budget weren't used: %s", body)
	}
	l := e.launch("alt")
	l.Ask = false // claude-auto -p
	if _, body, _ := e.claude(t, opusBody, proxy.HdrAuto, proxy.EncodeLaunch(l)); strings.Contains(body, "press s") || !strings.Contains(body, "--account claude") {
		t.Errorf("one-off run: %s", body)
	}
	var in AutoInfo
	resp := e.do(t, "GET", "/api/auto?sub=alt&run=run-alt", map[string]string{"Authorization": "Bearer " + e.clientTok}, "")
	_ = json.NewDecoder(resp.Body).Decode(&in)
	if in.Other != "claude" || in.Session != "sess-1" || in.Spent == "" || in.Credits == "" {
		t.Errorf("%+v", in)
	}
	// With nowhere else to go, its own usage credits are the last resort.
	e.srv.plans.Apply("claude", full(false, 100))
	e.p.plan = []reply{stream(claudeOK, u+"status", "rejected", u+"overage-status", "allowed", u+"overage-in-use", "true", u+"7d-status", "rejected", u+"7d-utilization", "1")}
	if st, _, _ := e.claude(t, opusBody); st != 200 {
		t.Fatal(st)
	}
	if r := e.rows(t)[0]; r.Billing != store.BillingExtra || r.CostUSD <= 0 || r.Managed {
		t.Errorf("%+v", r)
	}
}

func TestAutoErrorsThatAreNotLimits(t *testing.T) {
	big := answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`)
	cases := []struct {
		name      string
		plan, key []reply
		status    int
		by, has   string
	}{
		{"a bad request is relayed once", []reply{big}, nil, 400, "plan", "prompt is too long"},
		{"the CLI renews its own login", []reply{answer(401, `{"error":{"type":"authentication_error","message":"expired"}}`)}, nil, 401, "plan", "expired"},
		{"overload is relayed", []reply{answer(529, `{"error":{"type":"overloaded_error","message":"busy"}}`)}, nil, 529, "plan", "busy"},
		{"message thread not found is relayed", []reply{answer(404, `{"error":{"type":"thread_not_found","message":"no"}}`)}, nil, 404, "plan", "thread_not_found"},
		{"fast mode needs credits: not a limit", []reply{answer(429, `{"error":{"type":"rate_limit_error","message":"Usage credits are required for fast mode"}}`)}, nil, 429, "plan", "fast mode"},
		{"model not in the plan", []reply{answer(400, `{"error":{"type":"invalid_request_error","message":"Usage credits are required for this model","details":{"error_code":"credits_required"}}}`)}, []reply{stream(claudeOK)}, 200, "plan,key", "hi"},
		{"short throttle is waited out", []reply{answer(429, `{"error":{"type":"rate_limit_error","message":"slow down"}}`, "Retry-After", "1"), planOK()}, nil, 200, "plan,plan", "hi"},
		{"long throttle uses the API budget once", []reply{answer(429, `{"error":{"type":"rate_limit_error","message":"slow down"}}`, "Retry-After", "60")}, []reply{stream(claudeOK)}, 200, "plan,key", "hi"},
		{"limit inside a stream", []reply{stream([]string{`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`})}, []reply{stream(claudeOK)}, 200, "plan,key", "hi"},
		{"key out of money: the plan's own refusal", []reply{weekGone()}, []reply{answer(400, `{"error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the API"}}`)}, 429, "plan,key", "weekly limit"},
		{"a rejected key never looks like a login problem", []reply{weekGone()}, []reply{answer(401, `{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`)}, 429, "plan,key", "weekly limit"},
		{"throttled key: try again, don't bill", []reply{weekGone()}, []reply{answer(429, `{"error":{"type":"rate_limit_error","message":"tokens per minute"}}`, "Retry-After", "30")}, 503, "plan,key", "Trying again"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := setupAuto(t)
			e.p.plan, e.p.key = c.plan, c.key
			st, body, h := e.claude(t, opusBody)
			if s := by(e.p.take()); st != c.status || s != c.by || !strings.Contains(body, c.has) {
				t.Errorf("%d via %s: %s", st, s, body)
			}
			if st == 503 && h.Get("Retry-After") != "30" {
				t.Errorf("Retry-After %q", h.Get("Retry-After"))
			}
			// None of these says the plan is used up, except the first refusals above.
			spent := e.srv.plans.Offer(*ptr(e.srv.keys.Data()).Sub("alt"), "claude-haiku-5-5").Spent != nil
			if want := strings.Contains(c.has, "weekly") || st == 503; spent != want {
				t.Errorf("plan used up = %v, want %v", spent, want)
			}
		})
	}
}

func TestAutoOnlyForTheCLIsLogin(t *testing.T) {
	e := setupAuto(t)
	// A script inside the session with its own API key keeps using that key.
	e.p.plan = []reply{stream(claudeOK), answer(200, `{"input_tokens":3}`)}
	e.claude(t, opusBody, "Authorization", "", "X-Api-Key", "sk-ant-api03-mine")
	if g := e.p.take(); len(g) != 1 || g[0].h.Get("X-Api-Key") != "sk-ant-api03-mine" {
		t.Errorf("%+v", g)
	}
	if r := e.rows(t)[0]; r.Account != "" || r.Billing != store.BillingExternal || r.CostUSD <= 0 {
		t.Errorf("%+v", r)
	}
	// Token counts go to the login even when the plan is used up: they are free.
	e.srv.plans.Apply("alt", full(false, 100))
	resp := e.do(t, "POST", "/anthropic/v1/messages/count_tokens", map[string]string{"Authorization": oauthTok, proxy.HdrAuto: proxy.EncodeLaunch(e.launch("alt"))}, opusBody)
	if g := e.p.take(); resp.StatusCode != 200 || by(g) != "plan" {
		t.Errorf("count_tokens: %d %s", resp.StatusCode, by(g))
	}
	// A wrong token is refused before anything is sent.
	l := e.launch("alt")
	l.Token = "guess"
	if st, _, _ := e.claude(t, opusBody, proxy.HdrAuto, proxy.EncodeLaunch(l)); st != 400 || len(e.p.take()) != 0 {
		t.Errorf("wrong token: %d", st)
	}
	if st, _, _ := e.claude(t, opusBody, proxy.HdrAuto, proxy.EncodeLaunch(e.launch("codex"))); st != 400 || len(e.p.take()) != 0 {
		t.Errorf("another tool's account: %d", st)
	}
}

func TestAutoForeignThinking(t *testing.T) {
	e := setupAuto(t)
	body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"PLAN"},{"type":"text","text":"b"}]},{"role":"user","content":"c"}]}`
	e.srv.plans.Apply("alt", full(false, 100))
	e.p.key = []reply{answer(400, "{\"error\":{\"type\":\"invalid_request_error\",\"message\":\"messages.1.content.0: Invalid `signature` in `thinking` block\"}}"), stream(claudeOK), stream(claudeOK)}
	if st, b, _ := e.claude(t, body); st != 200 {
		t.Fatalf("%d %s", st, b)
	}
	g := e.p.take()
	want := strings.Replace(body, `{"type":"thinking","thinking":"t","signature":"PLAN"},`, "", 1)
	if by(g) != "key,key" || g[0].body != body || g[1].body != want {
		t.Fatalf("%+v", g)
	}
	if e.claude(t, body); by(e.p.got) != "key" || e.p.take()[0].body != want {
		t.Error("not remembered for the next turn")
	}
	// Back on the plan, which wrote it, the block is sent again.
	e.srv.plans.Apply("alt", full(false, 1))
	e.p.plan = []reply{planOK()}
	if e.claude(t, body); e.p.take()[0].body != body {
		t.Error("the plan's own thinking was removed on the plan")
	}
}

func gptLimit(inStream bool) reply {
	e := fmt.Sprintf(`{"type":"usage_limit_reached","message":"limit","resets_at":%d}`, time.Now().Add(time.Hour).Unix())
	if inStream {
		return stream([]string{`{"type":"response.created","response":{"id":"r0"}}`, `{"type":"response.failed","response":{"error":` + strings.Replace(e, `"type"`, `"code"`, 1) + `}}`})
	}
	return answer(429, `{"error":`+e+`}`)
}

func TestAutoCodex(t *testing.T) {
	for _, inStream := range []bool{false, true} {
		t.Run(fmt.Sprint("in stream ", inStream), func(t *testing.T) {
			e := setupAuto(t)
			e.p.plan = []reply{stream(codexOK), gptLimit(inStream)}
			unknown := answer(400, `{"error":{"message":"Unknown parameter: 'client_metadata'.","type":"invalid_request_error","code":"unknown_parameter"}}`)
			e.p.key = []reply{unknown, stream(codexOK), stream(codexOK)}
			if st, _ := e.codex(t, astraBody); st != 200 {
				t.Fatal(st)
			}
			g := e.p.take()
			if by(g) != "plan" || g[0].host != "chatgpt" || g[0].path != "/backend-api/codex/responses" || g[0].body != astraBody || g[0].h.Get("Chatgpt-Account-Id") != "acc" {
				t.Fatalf("%+v", g)
			}
			st, body := e.codex(t, astraBody)
			g = e.p.take()
			if st != 200 || by(g) != "plan,key,key" || !strings.Contains(body, "response.completed") || strings.Contains(body, `"r0"`) {
				t.Fatalf("%d %s %s", st, by(g), body)
			}
			k := g[2]
			if k.host != "api" || k.path != "/v1/responses" || k.h.Get("Chatgpt-Account-Id") != "" || k.h.Get("X-Codex-Turn-State") != "" || strings.Contains(k.body, "client_metadata") {
				t.Errorf("%+v", k)
			}
			if e.codex(t, astraBody); by(e.p.take()) != "key" {
				t.Error("the limit or the unknown parameter wasn't remembered")
			}
			if r := e.rows(t)[0]; r.Billing != store.BillingKey || !r.Managed || r.CostUSD <= 0 {
				t.Errorf("%+v", r)
			}
		})
	}
}

func TestChatGPTReviewPricing(t *testing.T) {
	e := setupAuto(t)
	ctx := t.Context()
	body := strings.ReplaceAll(astraBody, "gpt-6.2-astra", store.CodexAutoReview)
	var response []string
	for _, line := range codexOK {
		response = append(response, strings.ReplaceAll(line, "gpt-6.2-astra", store.CodexAutoReview))
	}
	e.p.plan = []reply{stream(response)}
	if st, _ := e.codex(t, body); st != 200 {
		t.Fatal(st)
	}
	r := e.rows(t)[0]
	if !r.Priced || r.CostUSD != 0 || r.ValueUSD != 0 || !strings.Contains(r.PriceNote, "Free") || r.InputTokens == 0 {
		t.Fatalf("review: %+v", r)
	}
	// An older proxy estimated a positive API value for both kinds of record.
	r.Priced, r.ValueUSD, r.ResponseID = false, 12, "old-review"
	if err := e.srv.db.Insert(ctx, r); err != nil {
		t.Fatal(err)
	}
	r.ResponseID = "logged-review"
	if err := e.srv.db.AddHistory(ctx, store.LogFile{Path: "review"}, []store.Record{r}); err != nil {
		t.Fatal(err)
	}
	e.srv.repriceUnpriced()
	if u, err := e.srv.db.Unpriced(ctx); err != nil || len(u) != 0 {
		t.Fatal(u, err)
	}
	rows, err := e.srv.db.Rollup(ctx, store.Filter{History: true})
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, row := range rows {
		if row.ValueUSD != 0 || row.CostUSD != 0 || row.NUnpriced != 0 {
			t.Fatal(row)
		}
		n += row.N
	}
	if n != 3 {
		t.Fatalf("lost requests: %d", n)
	}
	if n, err := e.srv.db.PlanRequests(ctx, "codex", r.TS.Add(-time.Minute), r.TS.Add(time.Minute)); err != nil || n != 0 {
		t.Fatalf("free reviews counted against plan: %d, %v", n, err)
	}
	for _, billing := range []string{store.BillingExternal, store.BillingKey} {
		r.Billing, r.Managed = billing, billing == store.BillingKey
		e.srv.priceRecord(&r)
		if r.CostUSD <= 0 || r.Priced {
			t.Fatalf("unlisted API usage must keep its estimate: %+v", r)
		}
	}
}

func TestAutoCodexHistory(t *testing.T) {
	bad := answer(400, `{"error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"The encrypted content for item rs_1 could not be verified."}}`)
	e := setupAuto(t)
	e.srv.plans.Apply("codex", full(false, 100))
	body := `{"model":"gpt-6.2-astra","input":[{"type":"reasoning","id":"rs_1","encrypted_content":"PLAN"},{"type":"message","role":"user","content":"hi"}]}`
	e.p.key = []reply{bad, stream(codexOK)}
	if st, b := e.codex(t, body); st != 200 {
		t.Fatalf("%d %s", st, b)
	}
	if g := e.p.take(); by(g) != "key,key" || strings.Contains(g[1].body, "rs_1") || !strings.Contains(g[1].body, `"content":"hi"`) {
		t.Errorf("%+v", g)
	}
	// Compacted history is never thrown away silently. Another way to pay may still be able
	// to read it, whichever one wrote it.
	sealed := `{"model":"gpt-6.2-astra","input":[{"type":"compaction","encrypted_content":"SUMMARY"},{"type":"message","role":"user","content":"hi"}]}`
	e.p.key, e.p.plan = []reply{bad}, []reply{answer(429, `{"error":{"type":"usage_limit_reached"}}`)}
	st, b := e.codex(t, sealed)
	if g := e.p.take(); st != 400 || by(g) != "key,plan" || !strings.Contains(b, "encrypted") || strings.Contains(b, "{") {
		t.Errorf("%d %s %s", st, by(g), b)
	}
	e.srv.plans.Apply("codex", full(false, 10))
	for range 2 {
		e.p.key, e.p.plan = []reply{stream(codexOK)}, []reply{bad}
		if st, b := e.codex(t, sealed); st != 200 || by(e.p.take()) != "plan,key" {
			t.Errorf("written while the API budget paid, plan has room again: %d %s", st, b)
		}
	}
	// What a subagent said is sealed too.
	e.p.key, e.p.plan = []reply{stream(codexOK)}, []reply{bad}
	if st, b := e.codex(t, `{"model":"gpt-6.2-astra","input":[{"type":"agent_message","content":[{"type":"text","encrypted_content":"X"}]}]}`); st != 200 {
		t.Errorf("%d %s", st, b)
	}
}

// Two keys, usage credits on: whatever is wrong with one key, the other is used before
// usage credits.
func TestAutoSecondKeyBeforeUsageCredits(t *testing.T) {
	const second = "sk-ant-api03-second"
	for name, first := range map[string]reply{
		"rejected":      answer(401, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`),
		"no money":      answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`),
		"own limit":     answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"You have reached your specified API usage limits. You will regain access on 2027-01-01."}}`),
		"tier limit":    answer(429, `{"type":"error","error":{"type":"rate_limit_error","message":"Limit reached","details":{"error_code":"enforced_spend_limit_reached"}}}`),
		"disabled":      answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"This organization has been disabled."}}`),
		"rate limited":  answer(429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, "Retry-After", "60"),
		"no such model": answer(404, `{"type":"error","error":{"type":"not_found_error","message":"model: claude-opus-5-5"}}`),
	} {
		t.Run(name, func(t *testing.T) {
			e := setupAuto(t)
			if err := e.srv.keys.Update(func(d *keystore.Data) error {
				d.Keys = append(d.Keys, keystore.Key{ID: "ant2", Provider: keystore.Anthropic, Secret: second})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			e.srv.plans.Apply("alt", full(true, 100))
			e.srv.plans.Apply("claude", full(false, 100))
			e.p.key, e.p.plan = []reply{first}, []reply{stream(claudeOK), stream(claudeOK)} // the fake calls every other login "plan"
			st, body, _ := e.claude(t, opusBody)
			g := e.p.take()
			if st != 200 || len(g) != 2 || g[1].h.Get("X-Api-Key") != second {
				t.Fatalf("%d %s %s", st, by(g), body)
			}
			if r := e.rows(t)[0]; r.KeyID != "ant2" || r.Billing != store.BillingKey {
				t.Errorf("%+v", r)
			}
			// A replaced key starts clean.
			if name == "rejected" {
				e.srv.keys.Update(func(d *keystore.Data) error { d.Key("ant").Secret = "sk-ant-api03-new"; return nil })
				if e.claude(t, opusBody); e.p.take()[0].h.Get("X-Api-Key") != "sk-ant-api03-new" {
					t.Error("the replaced key is still being skipped")
				}
			}
		})
	}
}

func TestAutoKeyRateLimited(t *testing.T) {
	slow := answer(429, `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your organization's rate limit"}}`)
	e := setupAuto(t)
	// Nearly full with usage credits on: the API key goes first, but included usage is left.
	e.srv.plans.Apply("alt", full(true, 99.2))
	e.p.key, e.p.plan = []reply{slow}, []reply{planOK()}
	if st, _, _ := e.claude(t, opusBody); st != 200 || by(e.p.take()) != "key,plan" {
		t.Error("a rate-limited key kept the session off its plan")
	}
	// Used up: wait for the key at first, but not forever.
	e.srv.plans.Apply("alt", full(true, 100))
	e.srv.plans.Apply("claude", full(false, 100))
	// Requests that are limited together count as one limit, not as several.
	for range 7 {
		e.p.key = []reply{slow}
		if st, _, _ := e.claude(t, opusBody); st != 503 || by(e.p.take()) != "key" {
			t.Fatalf("limits at the same time moved the session onto usage credits: %d", st)
		}
	}
	e.srv.proxy.StrikeGap = -1 // count every one
	var got []int
	for range 7 {
		e.p.key, e.p.plan = []reply{slow}, []reply{stream(claudeOK)}
		st, _, _ := e.claude(t, opusBody)
		got = append(got, st)
	}
	if fmt.Sprint(got) != "[503 503 503 503 200 200 200]" {
		t.Error(got)
	}
}

func TestAutoFastMode(t *testing.T) {
	fast := strings.Replace(opusBody, "{", `{"speed":"fast",`, 1)
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(true, 30))
	e.p.key = []reply{stream(claudeOK)}
	if e.claude(t, fast); by(e.p.take()) != "key" {
		t.Error("fast mode is never included, so the API key goes first")
	}
	e.p.key = []reply{answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"fast mode is not available"}}`)}
	e.p.plan = []reply{stream(claudeOK, u+"status", "allowed", u+"overage-in-use", "true", u+"overage-status", "allowed", u+"representative-claim", "five_hour"), planOK()}
	e.claude(t, fast)
	if r := e.rows(t)[0]; r.Billing != store.BillingExtra {
		t.Errorf("%+v", r)
	}
	if e.claude(t, opusBody); by(e.p.take()) != "key,plan,plan" {
		t.Error("fast mode made the plan look used up")
	}
	// Its own rate limit is an ordinary one, and other errors are passed on.
	e.p.key = []reply{answer(429, `{"type":"error","error":{"type":"rate_limit_error","message":"This would exceed the rate limit for fast mode"}}`, "Retry-After", "1"), stream(claudeOK)}
	if st, _, _ := e.claude(t, fast); st != 200 || by(e.p.take()) != "key,key" {
		t.Error("a short rate limit moved fast mode onto usage credits")
	}
	e.p.key = []reply{answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`)}
	if _, body, _ := e.claude(t, fast); by(e.p.take()) != "key" || !strings.Contains(body, "too long") {
		t.Error("an ordinary error was hidden:", body)
	}
	// Being refused on usage credits says nothing about the plan.
	e.srv.plans.Apply("claude", full(false, 10))
	e.p.key = []reply{answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"fast mode is not available"}}`)}
	e.p.plan = []reply{answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"You're out of extra usage. Add more at claude.ai"}}`), planOK()}
	e.claude(t, fast)
	if st, body, _ := e.claude(t, opusBody); st != 200 || by(e.p.take()) != "key,plan,plan" {
		t.Errorf("%d %s", st, body)
	}
}

// The budget can run out while a request waits for a rate limited key.
func TestAutoBudgetRunsOutWhileWaiting(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(true, 100))
	e.srv.plans.Apply("claude", full(false, 100))
	e.p.key = []reply{func(w http.ResponseWriter) {
		e.spend(t)
		answer(429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, "Retry-After", "1")(w)
	}}
	e.p.plan = []reply{stream(claudeOK)}
	if st, _, _ := e.claude(t, opusBody); st != 200 || by(e.p.take()) != "key,plan" {
		t.Error("a key without budget was used again:", st)
	}
}

// ChatGPT's answers don't mention a limit that only one model has.
func TestAutoCodexModelLimitIsBilled(t *testing.T) {
	e := setupAuto(t)
	e.spend(t)
	r, err := plan.ParseCodexUsage([]byte(fmt.Sprintf(`{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":24,"limit_window_seconds":604800,"reset_at":%d}},
		"model_usage":{"gpt-6.2-astra":{"available":false,"available_at":%q,"credits_would_enable":true}},"credits":{"has_credits":true,"unlimited":false,"balance":"50"}}`,
		time.Now().Add(50*time.Hour).Unix(), time.Now().Add(20*time.Hour).Format(time.RFC3339))), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e.srv.plans.Apply("codex", r)
	e.p.plan = []reply{stream(codexOK, "X-Codex-Primary-Used-Percent", "24", "X-Codex-Primary-Window-Minutes", "10080", "X-Codex-Primary-Reset-After-Seconds", "180000")}
	if st, body := e.codex(t, astraBody); st != 200 {
		t.Fatal(st, body)
	}
	if r := e.rows(t)[0]; r.Billing != store.BillingExtra || r.CostUSD <= 0 {
		t.Errorf("%+v", r)
	}
}

// Requests that are already on their way when something is learned get repaired too.
func TestAutoParallelRepair(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("codex", full(false, 100))
	bad := answer(400, `{"error":{"type":"invalid_request_error","message":"Unknown parameter: 'client_metadata'."}}`)
	gate := make(chan struct{})
	held := func(w http.ResponseWriter) { <-gate; bad(w) }
	e.p.key = []reply{held, held, stream(codexOK), stream(codexOK)}
	out := make(chan int, 2)
	for range 2 {
		go func() {
			st, _ := e.codex(t, `{"model":"gpt-6.2-astra","client_metadata":{"a":"b"},"input":[]}`)
			out <- st
		}()
	}
	for e.p.count() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	close(gate)
	if a, b := <-out, <-out; a != 200 || b != 200 {
		t.Error(a, b)
	}
}

// The plan was reset early while it was thought to be used up: that is included usage.
func TestAutoEarlyResetIsNotBilled(t *testing.T) {
	e := setupAuto(t)
	e.spend(t)
	e.srv.plans.Apply("alt", full(true, 100))
	e.srv.plans.Apply("claude", full(false, 100))
	e.p.plan = []reply{planOK()}
	e.claude(t, opusBody)
	if r := e.rows(t)[0]; r.Billing != store.BillingIncluded || r.CostUSD != 0 {
		t.Errorf("%+v", r)
	}
}

// A program started inside a claude-auto session inherits its header.
func TestClientTokenBeatsInheritedHeader(t *testing.T) {
	e := setupAuto(t)
	e.p.key = []reply{stream(claudeOK)}
	l := e.launch("alt")
	resp := e.do(t, "POST", "/anthropic/v1/messages", map[string]string{proxy.HdrAuto: proxy.EncodeLaunch(l), "X-Api-Key": l.Token}, opusBody)
	resp.Body.Close()
	if g := e.p.take(); resp.StatusCode != 200 || by(g) != "key" {
		t.Errorf("%d %+v", resp.StatusCode, g)
	}
}

// A model without a price, and an answer that was cut off, still count.
func TestBudgetCountsEverything(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(false, 100))
	e.p.key = []reply{stream([]string{strings.Replace(claudeOK[0], "opus-5-5", "opus-9-9", 1), claudeOK[2]})}
	e.claude(t, strings.Replace(opusBody, "opus-5-5", "opus-9-9", 1))
	r := e.rows(t)[0]
	if r.CostUSD <= 0 || r.Priced || !strings.Contains(r.PriceNote, "estimated as claude-opus-") {
		t.Errorf("no price: %+v", r)
	}
	if s := e.srv.limits.Status(keystore.Fingerprint(antKey), time.Now()); s.SpentUSD != r.CostUSD {
		t.Errorf("%v isn't in the budget", r.CostUSD)
	}
	e.srv.plans.Apply("codex", full(false, 100))
	cut := []string{`{"type":"response.created","response":{"id":"r","model":"gpt-6.2-astra"}}`}
	for range 50 {
		cut = append(cut, `{"type":"response.output_text.delta","delta":"x"}`)
	}
	e.p.key = []reply{stream(cut)}
	e.codex(t, `{"model":"gpt-6.2-astra","input":[]}`)
	if r := e.rows(t)[0]; r.OutputTokens < 50 || r.CostUSD <= 0 || !strings.Contains(r.PriceNote, "cut off") {
		t.Errorf("cut off: %+v", r)
	}
}

func TestAutoCodexWebSocketAndLists(t *testing.T) {
	e := setupAuto(t)
	base := "/c/" + proxy.EncodeLaunch(e.launch("codex")) + "/openai/v1"
	h := map[string]string{"Authorization": gptTok, "Chatgpt-Account-Id": "acc"}
	resp := e.do(t, "GET", base+"/responses", map[string]string{"Authorization": gptTok, "Chatgpt-Account-Id": "acc", "Connection": "Upgrade", "Upgrade": "websocket"}, "")
	if resp.StatusCode != http.StatusUpgradeRequired || len(e.p.take()) != 0 {
		t.Errorf("websocket: %d", resp.StatusCode)
	}
	e.p.plan = []reply{answer(200, `{"models":[]}`)}
	resp = e.do(t, "GET", base+"/models?client_version=1", h, "")
	if g := e.p.take(); resp.StatusCode != 200 || g[0].host != "chatgpt" || g[0].path != "/backend-api/codex/models?client_version=1" {
		t.Errorf("models: %d %+v", resp.StatusCode, g)
	}
}

func TestCodexZeroWeekWithLocalActivity(t *testing.T) {
	e := setupAuto(t)
	ctx := t.Context()
	now := time.Now().Truncate(time.Millisecond)
	from := now.Add(-time.Hour)
	a := plan.Account{Windows: map[string]plan.Window{}}
	row := func(reset time.Time, used float64) statusRow {
		a.Windows["7d"] = plan.Window{ID: "7d", Label: "Weekly", Reset: reset, Used: used}
		return e.srv.planCard(ctx, keystore.Subscription{ID: "codex", Tool: keystore.ToolCodex}, a, true, now).Rows[0]
	}
	reset := from.Add(week)
	if got := row(reset, 0); got.Detail != "" {
		t.Fatal(got)
	}
	for _, r := range []store.Record{
		{Account: "codex", TS: from, Billing: store.BillingIncluded},
		{Account: "codex", TS: from.Add(-time.Millisecond), Billing: store.BillingIncluded},
		{Account: "codex", TS: from, Billing: store.BillingKey, Managed: true},
		{Account: "codex", TS: from, Billing: store.BillingExtra},
		{Account: "other", TS: from, Billing: store.BillingIncluded},
	} {
		r.Provider, r.Model, r.OutputTokens = "openai", "gpt-6", 1
		if err := e.srv.db.Insert(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if got := row(reset, 0); got.Detail != "1 request on this PC since reset" {
		t.Fatal(got)
	}
	r := store.Record{Account: "codex", TS: now.Add(-time.Minute), ResponseID: "resp_local", Model: "gpt-6", OutputTokens: 1}
	if err := e.srv.db.AddHistory(ctx, store.LogFile{Path: "test"}, []store.Record{r}); err != nil {
		t.Fatal(err)
	}
	if got := row(reset, 0); *got.Percent != 0 || got.Value != "0%" || got.Detail != "2 requests on this PC since reset" {
		t.Fatal(got)
	}
	if row(reset, 1).Detail != "" || row(now, 0).Detail != "" || row(time.Time{}, 0).Detail != "" {
		t.Fatal("unexpected detail outside an active zero-percent week")
	}
}

func TestStatusAPI(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("alt", full(true, 100))
	e.srv.plans.Apply("claude", full(false, 10))
	e.p.key = []reply{stream(claudeOK)}
	e.claude(t, opusBody)
	e.settle()

	view := map[string]string{"Authorization": "Bearer " + e.srv.viewTok}
	get := func(method, path string, h map[string]string, body string) (int, statusDoc) {
		t.Helper()
		resp := e.do(t, method, path, h, body)
		defer resp.Body.Close()
		var d statusDoc
		_ = json.NewDecoder(resp.Body).Decode(&d)
		return resp.StatusCode, d
	}
	st, d := get("GET", "/api/status", view, "")
	if st != 200 || len(d.Accounts) != 4 || len(d.Routes) != 2 {
		t.Fatalf("%d %+v", st, d)
	}
	r := d.Routes[0]
	if r.Tool != "claude" || r.Current != "alt" || r.Source != "api" || r.SourceName != "Team" || !strings.Contains(r.Note, "Claude has room") {
		t.Errorf("route: %+v", r)
	}
	if a := d.Accounts[0]; a.ID != "alt" || !a.Current || a.Rows[0].Value != "no active window" || *a.Percent != 100 {
		t.Errorf("card: %+v", a)
	}
	api := d.Accounts[3]
	if api.ID != "budget:main" || api.Kind != "budget" || api.Name != "Team" || len(api.Rows) != 1 || api.Rows[0].Segments[0].Name != "Claude" || api.Rows[0].Segments[0].Value == "$0.00" || !strings.Contains(api.Rows[0].Detail, "today") {
		t.Errorf("budget card: %+v", api)
	}
	if len(d.Events) != 1 || d.Events[0].To != "Team" {
		t.Errorf("events: %+v", d.Events)
	}

	if st, d = get("POST", "/api/routing", view, `{"current":{"claude":"claude"}}`); st != 200 || d.Routes[0].Current != "claude" {
		t.Errorf("switching accounts from the widget: %d", st)
	}
	if st, _ = get("POST", "/api/routing", view, `{"current":{"claude":"codex"}}`); st != 400 {
		t.Errorf("a Codex account for Claude: %d", st)
	}
	if st, _ = get("POST", "/api/routing", view, `{"no_api_credits":true}`); st != 401 {
		t.Errorf("the widget changed a spending switch: %d", st)
	}
	admin := map[string]string{"X-Cap-Admin": e.adminTok}
	if st, d = get("POST", "/api/routing", admin, `{"no_api_credits":true}`); st != 200 || !d.Routing.NoAPICredits {
		t.Errorf("the dashboard couldn't: %d", st)
	}
	// The widget's token opens nothing else.
	for _, p := range []string{"/api/keys", "/api/usage", "/api/limits", "/api/recent"} {
		if st, _ := get("GET", p, view, ""); st != 401 && st != 404 {
			t.Errorf("%s with the widget token: %d", p, st)
		}
	}
	if st, _ := get("GET", "/api/status", nil, ""); st != 401 {
		t.Errorf("status without a token: %d", st)
	}
	if st, _ := get("POST", "/anthropic/v1/messages", view, opusBody); st == 200 {
		t.Error("the widget token can spend the API budget")
	}
}
