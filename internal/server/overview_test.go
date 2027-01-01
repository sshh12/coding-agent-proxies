package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/proxy"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

func TestOverviewByAccountAndBudget(t *testing.T) {
	e := setupAuto(t)
	limit := 40.0
	side := "sk-ant-api03-side"
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		id, err := d.AddBudget("Side", &limit)
		d.Keys = append(d.Keys, keystore.Key{ID: "side", Label: "side", Provider: keystore.Anthropic, Secret: side, Budget: id})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	add := func(r store.Record) {
		t.Helper()
		r.TS, r.Provider, r.Model, r.OutputTokens, r.Priced = now.Add(-time.Minute), "anthropic", "claude-opus-5-5", 10, true
		if err := e.srv.db.Insert(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	add(store.Record{Account: "alt", KeyLabel: "an old name", Billing: store.BillingIncluded, ValueUSD: 5})
	add(store.Record{Account: "alt", Managed: true, KeyID: "ant", KeyFP: keystore.Fingerprint(antKey), Billing: store.BillingKey, CostUSD: 3, ValueUSD: 3})
	add(store.Record{Managed: true, KeyID: "side", KeyFP: keystore.Fingerprint(side), Billing: store.BillingKey, CostUSD: 7, ValueUSD: 7})
	add(store.Record{KeyFP: "abcd", Billing: store.BillingExternal, CostUSD: 1, ValueUSD: 1})
	hist := store.Record{TS: now.Add(-2 * time.Minute), Provider: "openai", Account: "codex", Client: "codex", Model: "gpt-6.2-astra", ResponseID: "resp_1", OutputTokens: 5, ValueUSD: 2, Priced: true}
	if err := e.srv.db.AddHistory(context.Background(), store.LogFile{Path: "x"}, []store.Record{hist}); err != nil {
		t.Fatal(err)
	}
	e.srv.recomputeSpend()

	var o struct {
		Periods  map[string]periodView `json:"periods"`
		Accounts []accountView         `json:"accounts"`
		Budgets  []budgetView          `json:"budgets"`
		Keys     []map[string]string   `json:"keys"`
	}
	resp := e.do(t, "GET", "/api/overview", map[string]string{"X-Cap-Admin": e.adminTok}, "")
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
		t.Fatal(err)
	}
	var got []string
	sum := report.Totals{}
	for _, a := range o.Accounts {
		m := a.Periods["month"]
		got = append(got, fmt.Sprintf("%s=%s:%g/%g", a.ID, a.Name, m.CostUSD, m.ValueUSD))
		sum.Requests, sum.CostUSD, sum.ValueUSD = sum.Requests+m.Requests, sum.CostUSD+m.CostUSD, sum.ValueUSD+m.ValueUSD
	}
	want := "alt=My Claude Alt:0/5 claude=My Claude:0/0 codex=My Codex:0/2 budget:main=Team:3/3 budget:side=Side:7/7 other=Other API keys:1/1"
	if strings.Join(got, " ") != want {
		t.Errorf("%s\nwant %s", strings.Join(got, " "), want)
	}
	if m := o.Periods["month"].Total; m.Requests != sum.Requests || m.CostUSD != sum.CostUSD || m.ValueUSD != sum.ValueUSD {
		t.Errorf("accounts add up to %+v, the month is %+v", sum, m)
	}
	names := map[string]bool{}
	for _, g := range o.Periods["month"].ByKey {
		names[g.Name] = true
	}
	if !names["My Claude Alt"] || !names["My Codex"] {
		t.Errorf("accounts aren't called what they are called now: %v", names)
	}
	if len(o.Budgets) != 2 || o.Budgets[1].SpentUSD != 7 || len(o.Budgets[1].Daily) != now.Day() || o.Budgets[1].Daily[now.Day()-1] != 7 || len(o.Budgets[1].ByKey) != 1 {
		t.Errorf("%+v", o.Budgets)
	}
	if o.Keys[2]["budget"] != "side" {
		t.Errorf("%v", o.Keys)
	}
}

func TestBudgetPace(t *testing.T) {
	e := setupAuto(t)
	limit := 200.0
	e.srv.keys.Update(func(d *keystore.Data) error { d.Budgets[0].MonthlyUSD = &limit; return nil })
	e.srv.limits.Recompute()
	d := e.srv.keys.Data()
	// $10 a day for ten and a half days of December.
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var rows []store.Record
	for i := range 21 {
		rows = append(rows, store.Record{TS: time.Date(2026, 12, 1, 12*i, 0, 0, 0, time.UTC), Managed: true, KeyFP: keystore.Fingerprint(antKey), CostUSD: 5})
	}
	v := e.srv.budgetViews(&d, e.srv.limits.Budgets(now), rows, now)[0]
	spent := v.SpentUSD // the tracker knows the real clock only
	if v.Projected == nil || math.Abs(*v.Projected-spent-10*20.5) > 1 {
		t.Fatalf("projected %v", v.Projected)
	}
	if v.RunsOut == nil || math.Abs(v.RunsOut.Sub(now).Hours()/24-(limit-spent)/10) > 0.2 {
		t.Errorf("runs out %v", v.RunsOut)
	}
	if v = e.srv.budgetViews(&d, e.srv.limits.Budgets(now), nil, now)[0]; v.Projected != nil || v.RunsOut != nil || len(v.Daily) != 11 {
		t.Errorf("without spend: %+v", v)
	}
}

// Spend belongs to the secret, whatever happens to its entry in the list of keys.
func TestSpendStaysWithTheSecret(t *testing.T) {
	e := setup(t, 0)
	admin := map[string]string{"X-Cap-Admin": e.adminTok, "Content-Type": "application/json"}
	send := func(method, path, body string) {
		t.Helper()
		resp := e.do(t, method, path, admin, body)
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s %s: %d", method, path, resp.StatusCode)
		}
	}
	spent := func() string {
		e.settle()
		e.srv.recomputeSpend()
		var s []string
		for _, b := range e.srv.limits.Budgets(time.Now()) {
			s = append(s, fmt.Sprintf("%s %.0f", b.ID, b.SpentUSD))
		}
		return strings.Join(s, ", ")
	}
	send("DELETE", "/api/keys/ant-main", "")
	send("POST", "/api/keys", `{"id":"ant-fable","new_budget":{"name":"Side","monthly_usd":20}}`)
	resp := e.do(t, "POST", "/anthropic/v1/messages", map[string]string{"X-Api-Key": e.clientTok}, "{}")
	resp.Body.Close()
	if s := spent(); s != "main 0, side 24" {
		t.Fatal(s)
	}
	send("DELETE", "/api/keys/ant-fable", "")
	if s := spent(); s != "main 0, side 24" {
		t.Error("deleted:", s)
	}
	send("POST", "/api/keys", `{"provider":"anthropic","label":"again","secret":"`+e.fableSecret+`","budget":"side"}`)
	if s := spent(); s != "main 0, side 24" {
		t.Error("added again:", s)
	}
	resp = e.do(t, "POST", "/anthropic/v1/messages", map[string]string{"X-Api-Key": e.clientTok}, "{}")
	resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Error("a used-up budget paid again:", resp.StatusCode)
	}
	send("POST", "/api/keys", `{"id":"again","secret":"sk-ant-new-secret-dddddddddddd","budget":"main"}`)
	if s := spent(); s != "main 0, side 24" {
		t.Error("replaced and moved:", s)
	}
}

// The same when keys.json was edited while nothing was running.
func TestSpendOfAKeyReplacedWhileStopped(t *testing.T) {
	e := setup(t, 0)
	limit := 200.0
	row := store.Record{TS: time.Now(), Provider: "anthropic", Model: "claude-opus-5-5", OutputTokens: 1, Managed: true, KeyID: "ant-main", KeyFP: "0ld5ecre", CostUSD: 200}
	if err := e.srv.db.Insert(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.keys.Update(func(d *keystore.Data) error {
		id, err := d.AddBudget("Side", &limit)
		d.Key("ant-main").Budget = id
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.srv.rememberKeys()
	e.srv.recomputeSpend()
	if b := e.srv.limits.Budgets(time.Now()); b[0].SpentUSD != 0 || b[1].SpentUSD != 200 || !b[1].Blocked {
		t.Errorf("%+v", b)
	}
}

// Editing a key while requests are being routed must not lock up the proxy.
func TestEditKeysWhileRouting(t *testing.T) {
	e := setupAuto(t)
	stop := make(chan struct{})
	d := e.srv.keys.Data()
	for range 4 {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					e.srv.proxy.Select(context.Background(), &d, proxy.Session{Tool: "claude", Account: "alt", Model: "claude-opus-5-5"}, nil)
				}
			}
		}()
	}
	done := make(chan bool)
	go func() {
		for i := range 60 {
			e.do(t, "POST", "/api/keys", map[string]string{"X-Cap-Admin": e.adminTok, "Content-Type": "application/json"}, fmt.Sprintf(`{"id":"ant","label":"n%d"}`, i)).Body.Close()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Error("stuck")
	}
	close(stop)
}
