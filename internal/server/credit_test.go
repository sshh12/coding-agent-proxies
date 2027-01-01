package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

const (
	inTerminal = "claude-cli/2.1.354 (external, cli)"
	inPrint    = "claude-cli/2.1.354 (external, sdk-cli)"
)

func (e *env) admin(t *testing.T, method, path, body string, out any) int {
	t.Helper()
	resp := e.do(t, method, path, map[string]string{"X-Cap-Admin": e.adminTok, "Content-Type": "application/json"}, body)
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode
}

// A plan's monthly API credit pays for `claude -p` and the Agent SDK. An interactive session
// on the same key would be billed to the account's own money.
func TestCreditOnlyPaysForWhatItCovers(t *testing.T) {
	e := setupAuto(t)
	e.srv.plans.Apply("claude", plan.Reading{Start: time.Now(), Full: true, Plan: "Max 20x"})
	expires := time.Now().Add(20 * 24 * time.Hour).UTC().Format(time.RFC3339)
	id := e.srv.keys.Data().Budgets[0].ID
	var keys struct {
		Error   string
		Budgets []struct {
			Kind   string
			Spent  float64 `json:"spent_usd"`
			Credit *struct {
				Account string `json:"account_name"`
			}
		}
		Keys []struct {
			ID, WhyNot string
			PaysFor    string `json:"pays_for"`
			Paying     bool
		}
	}
	set := func(credit string) int {
		keys.Error = ""
		return e.admin(t, "POST", "/api/budgets", `{"id":"`+id+`","monthly_usd":200,"credit":`+credit+`}`, &keys)
	}
	for _, bad := range []string{`{"expires":"2020-01-01T00:00:00Z"}`, `{"expires":"` + expires + `","left_usd":201}`, `{"expires":"` + expires + `","account":"nobody"}`, `{"expires":"2099-01-01T00:00:00Z"}`, `{}`} {
		if set(bad) != 400 || keys.Error == "" {
			t.Errorf("accepted %s", bad)
		}
	}
	if set(`{"expires":"`+expires+`","left_usd":126,"account":"claude"}`) != 200 || keys.Budgets[0].Kind != "credit" || keys.Budgets[0].Spent != 74 || keys.Budgets[0].Credit.Account != "My Claude" {
		t.Fatalf("%+v", keys)
	}
	if k := keys.Keys[0]; k.PaysFor == "" || k.Paying || k.WhyNot != "" {
		t.Errorf("%+v", k)
	}
	if e.srv.keys.Data().Budgets[0].Credit.Plan != "Max 20x" {
		t.Error("didn't note the plan")
	}

	e.srv.plans.Apply("alt", full(false, 100))
	e.srv.plans.Apply("claude", full(false, 10))
	e.p.key = []reply{stream(claudeOK), stream(claudeOK), stream(claudeOK), stream(claudeOK)}
	st, body, _ := e.claude(t, opusBody, "User-Agent", inTerminal)
	if n := len(e.p.take()); st == 200 || n != 0 || !strings.Contains(body, "credit doesn't cover interactive sessions") {
		t.Fatalf("interactive: %d after %d requests: %s", st, n, body)
	}
	if st, body, _ = e.claude(t, opusBody, "User-Agent", inPrint); st != 200 || by(e.p.take()) != "key" {
		t.Fatalf("claude -p: %d %s", st, body)
	}
	// The same for programs that use the local proxy's own token.
	direct := func(ua string) int {
		resp := e.do(t, "POST", "/anthropic/v1/messages", map[string]string{"X-Api-Key": e.clientTok, "User-Agent": ua}, opusBody)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if a, b, c := direct(inTerminal), direct("claude-cli/2.1.354 (external, sdk-ts, agent-sdk/0.3.1)"), direct("anthropic-python/1.0"); a != http.StatusPaymentRequired || b != 200 || c != 200 {
		t.Errorf("own token: %d %d %d", a, b, c)
	}
	e.p.take()
	for _, once := range []string{"", "&mode=print"} {
		var in AutoInfo
		resp := e.do(t, "GET", "/api/auto?sub=alt"+once, map[string]string{"Authorization": "Bearer " + e.clientTok}, "")
		_ = json.NewDecoder(resp.Body).Decode(&in)
		resp.Body.Close()
		if (once == "") != (len(in.Payments) == 0) || (once == "") != strings.Contains(strings.Join(in.Skipped, " "), "interactive") {
			t.Errorf("%q: %+v", once, in)
		}
	}
	// Left out, the amount left stays as entered.
	if set(`{"expires":"`+expires+`","account":"claude"}`) != 200 || *e.srv.keys.Data().Budgets[0].Credit.LeftUSD != 126 {
		t.Fatalf("%+v", keys)
	}
	// Unless that was an earlier grant.
	_ = e.srv.keys.Update(func(d *keystore.Data) error {
		c := *d.Budgets[0].Credit
		c.LeftAt = c.LeftAt.AddDate(0, 0, -20)
		d.Budgets[0].Credit = &c
		return nil
	})
	if set(`{"expires":"`+expires+`","account":"claude"}`) != 200 || e.srv.keys.Data().Budgets[0].Credit.LeftUSD != nil {
		t.Errorf("took over an old amount: %+v", e.srv.keys.Data().Budgets[0].Credit)
	}
	if e.admin(t, "POST", "/api/budgets", `{"id":"`+id+`","name":"X"}`, nil); e.srv.keys.Data().Budgets[0].Credit == nil {
		t.Error("renaming dropped the credit")
	}
	if set("null") != 200 || e.srv.keys.Data().Budgets[0].Credit != nil {
		t.Error("still a credit")
	}
}

func TestCreditAndLimitsInTheOverview(t *testing.T) {
	e := setupAuto(t)
	now := time.Now()
	left := 126.0
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		amount := 200.0
		d.Budgets[0].MonthlyUSD = &amount
		d.Budgets[0].Credit = &keystore.Credit{Expires: now.AddDate(0, 0, 25), LeftUSD: &left, LeftAt: now.Add(-24 * time.Hour)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fp := keystore.Fingerprint(antKey)
	paid := func(ago time.Duration, usd float64) store.Record {
		return store.Record{TS: now.Add(-ago), Provider: "anthropic", Model: "claude-opus-5-5", Managed: true, KeyID: "ant", KeyFP: fp, OutputTokens: 1, CostUSD: usd, Billing: store.BillingKey}
	}
	used := func(ago time.Duration, model string, usd float64) store.Record {
		return store.Record{TS: now.Add(-ago), Provider: "anthropic", Model: model, Account: "alt", OutputTokens: 1, ValueUSD: usd, Billing: store.BillingIncluded}
	}
	if err := e.srv.db.Insert(context.Background(), paid(72*time.Hour, 10), paid(time.Hour, 6),
		used(60*time.Hour, "claude-opus-5-5", 30), used(30*time.Hour, "claude-fable-5", 10), used(20*time.Hour, "claude-opus-5-5", 20)); err != nil {
		t.Fatal(err)
	}
	e.srv.recomputeSpend()
	reset := now.Add(4 * 24 * time.Hour)
	for _, at := range []struct {
		ago  time.Duration
		used float64
	}{{10 * time.Hour, 60}, {time.Minute, 72}} {
		e.srv.plans.Apply("alt", plan.Reading{Start: now.Add(-at.ago), Full: true, Plan: "Max 20x", Windows: []plan.Window{
			{ID: "5h", Label: "5-hour", Used: 1, Reset: now.Add(time.Hour)}, {ID: "model:fable", Label: "Weekly, Fable", Match: "fable", Used: 100, Reset: reset.Add(time.Second)},
			{ID: "7d", Label: "Weekly, all models", Used: at.used, Reset: reset}}})
	}
	e.srv.plans.Apply("claude", plan.Reading{Start: now, Full: true, Windows: []plan.Window{{ID: "7d", Label: "Weekly, all models"}}})
	for i := 0; i < 200; i++ {
		if r, _ := e.srv.db.LimitReadings(context.Background(), "alt", "7d", now.Add(-week)); len(r) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	var o struct {
		Budgets []budgetView
		Limits  []limitView
	}
	if e.admin(t, "GET", "/api/overview", "", &o) != 200 {
		t.Fatal("overview")
	}
	b := o.Budgets[0]
	sum := 0.0
	for _, v := range b.Daily {
		sum += v
	}
	if b.SpentUSD != 80 || sum < 79.99 || sum > 80.01 || b.Kind != "credit" || b.Projected == nil {
		t.Errorf("%+v, days add up to %v", b, sum)
	}
	if len(o.Limits) != 3 || len(o.Limits[0].Windows) != 2 || o.Limits[0].Plan != "Max 20x" {
		t.Fatalf("%+v", o.Limits)
	}
	all, fable := o.Limits[0].Windows[0], o.Limits[0].Windows[1]
	at := func(w limitWindow, ago time.Duration) (v float64) {
		for _, p := range w.Points {
			if !p.T.After(now.Add(-ago)) {
				v = p.Used
			}
		}
		return v
	}
	// 30 of the 60 used before the first reading fell on the first day, 10 on the next, 20 later.
	if all.ID != "7d" || all.Measured == nil || at(all, 50*time.Hour) != 30 || at(all, 25*time.Hour) != 40 || at(all, 5*time.Hour) != 60 || at(all, 0) != 72 {
		t.Errorf("%+v", all)
	}
	if all.Project == nil || *all.Project < 160 || all.RunsOut == nil || all.Blocked {
		t.Errorf("pace: %v %v", all.Project, all.RunsOut)
	}
	if !fable.Blocked || at(fable, 40*time.Hour) != 0 || at(fable, 25*time.Hour) != 100 || fable.Project != nil {
		t.Errorf("%+v", fable)
	}
	if w := o.Limits[1].Windows[0]; len(w.Points) != 0 || w.To != nil {
		t.Errorf("no active week: %+v", w)
	}
}
