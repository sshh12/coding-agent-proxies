package plan

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

const (
	fable = "claude-fable-5-2"
	opus  = "claude-opus-5-6"
	astra = "gpt-6-astra"
)

var (
	t0   = time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	alt  = keystore.Subscription{ID: "alt", Tool: keystore.ToolClaude, Name: "My Claude Alt", Short: "Alt"}
	main = keystore.Subscription{ID: "claude", Tool: keystore.ToolClaude, Name: "My Claude", Short: "Claude"}
	cdx  = keystore.Subscription{ID: "codex", Tool: keystore.ToolCodex, Name: "My Codex", Short: "Codex"}
)

type clock struct{ t time.Time }

func (c *clock) add(d time.Duration) time.Time { c.t = c.t.Add(d); return c.t }

func tracker(t *testing.T, rt keystore.Routing) (*Tracker, *clock) {
	t.Helper()
	c := &clock{t0}
	tr := NewTracker(func() []keystore.Subscription { return []keystore.Subscription{alt, main, cdx} },
		func() keystore.Routing { return rt }, http.DefaultClient, "")
	tr.now = func() time.Time { return c.t }
	return tr, c
}

func hdr(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func uni(kv ...string) http.Header {
	for i := 0; i < len(kv); i += 2 {
		kv[i] = "anthropic-ratelimit-unified-" + kv[i]
	}
	return hdr(kv...)
}

func unix(t time.Time) string { return fmt.Sprint(t.Unix()) }

func (t *Tracker) isSpent(id, model string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.spent(id, model, t.now()) != nil
}

func (t *Tracker) full(id string, start time.Time, paid Paid, ws ...Window) {
	paid.Known = true
	t.Apply(id, Reading{Start: start, Full: true, Windows: ws, Paid: &paid})
}

func week(used float64, reset time.Time) Window {
	return Window{ID: "7d", Label: "Weekly, all models", Used: used, Reset: reset}
}

func modelWeek(m string, used float64, reset time.Time) Window {
	return Window{ID: "model:" + m, Label: "Weekly, " + title(m), Match: m, Used: used, Reset: reset}
}

func TestClaudeRefusals(t *testing.T) {
	soon, billing, billing3 := t0.Add(30*time.Hour), t0.Add(11*24*time.Hour), t0.Add(3*24*time.Hour)
	cases := []struct {
		name        string
		h           http.Header
		model       string
		fable, opus bool // spent afterwards
		billed      bool
		until       time.Time // of the asked model; zero = not checked
	}{
		{"fable only, all headers", uni("status", "rejected", "5h-status", "allowed", "5h-utilization", "0.2", "7d-status", "allowed", "7d-utilization", "0.6",
			"7d_oi-status", "rejected", "7d_oi-utilization", "1.0", "7d_oi-reset", unix(soon), "representative-claim", "seven_day_overage_included"), fable, true, false, false, soon},
		{"fable only, no 5h headers", uni("status", "rejected", "7d-status", "allowed_warning", "7d-utilization", "0.9",
			"representative-claim", "seven_day_overage_included", "overage-status", "rejected", "overage-disabled-reason", "org_level_disabled", "reset", unix(soon)), fable, true, false, false, soon},
		{"billing date is not a reset", uni("status", "rejected", "7d-status", "allowed", "7d-utilization", "0.5",
			"representative-claim", "seven_day_overage_included", "overage-status", "rejected", "reset", unix(billing), "overage-reset", unix(billing)), fable, true, false, false, t0.Add(unknownHold)},
		{"billing date this week is not a reset either", uni("status", "rejected", "7d-status", "allowed", "7d-utilization", "0.5",
			"representative-claim", "seven_day_overage_included", "overage-status", "rejected", "reset", unix(billing3), "overage-reset", unix(billing3)), fable, true, false, false, t0.Add(unknownHold)},
		{"5h limit with overage off blocks everything", uni("status", "rejected", "5h-status", "rejected", "5h-utilization", "1", "5h-reset", unix(t0.Add(time.Hour)),
			"7d-status", "allowed", "representative-claim", "five_hour", "overage-status", "rejected", "overage-disabled-reason", "out_of_credits"), fable, true, true, false, t0.Add(time.Hour)},
		{"weekly limit", uni("status", "rejected", "7d-status", "rejected", "7d-reset", unix(soon), "representative-claim", "seven_day"), opus, true, true, false, soon},
		{"no window named", uni("status", "rejected", "reset", unix(soon)), opus, true, true, false, soon},
		{"answered but billed", uni("status", "rejected", "overage-status", "allowed", "overage-in-use", "true", "7d-status", "rejected", "7d-utilization", "1", "7d-reset", unix(soon),
			"representative-claim", "seven_day"), opus, true, true, true, soon},
		{"fable billed, others fine", uni("status", "allowed", "overage-in-use", "true", "overage-status", "allowed", "7d-status", "allowed", "7d-utilization", "0.5",
			"5h-status", "allowed", "representative-claim", "seven_day_overage_included", "reset", unix(soon)), fable, true, false, true, soon},
		{"healthy", uni("status", "allowed", "7d-status", "allowed", "7d-utilization", "0.62", "7d-reset", unix(soon)), opus, false, false, false, time.Time{}},
		{"warning is not a refusal", uni("status", "allowed_warning", "7d-status", "allowed_warning", "7d-utilization", "0.99", "7d-reset", unix(soon)), opus, false, false, false, time.Time{}},
		{"no headers", hdr("Retry-After", "5"), opus, false, false, false, time.Time{}},
		{"junk", uni("7d-utilization", "NaN", "7d-reset", "never", "5h-utilization", "-4"), opus, false, false, false, time.Time{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr, ck := tracker(t, keystore.Routing{})
			r := ClaudeReading(c.h, c.model, t0, t0)
			tr.Apply("alt", r)
			ck.add(time.Second)
			if f, o := tr.isSpent("alt", fable), tr.isSpent("alt", opus); f != c.fable || o != c.opus {
				t.Errorf("spent: fable %v opus %v, want %v %v (%+v)", f, o, c.fable, c.opus, r.Windows)
			}
			if r.Billed != c.billed {
				t.Errorf("billed = %v, want %v", r.Billed, c.billed)
			}
			if !c.until.IsZero() {
				if o := tr.Offer(alt, c.model); o.Spent == nil || !o.Spent.Until.Equal(c.until) {
					t.Errorf("until = %+v, want %v", o.Spent, c.until)
				}
			}
		})
	}
}

func TestReadingOrder(t *testing.T) {
	reset := t0.Add(48 * time.Hour)
	tr, ck := tracker(t, keystore.Routing{})

	// A slow, older refusal must not undo a newer success.
	tr.Apply("alt", ClaudeReading(uni("status", "allowed", "7d-status", "allowed", "7d-utilization", "0.1", "7d-reset", unix(reset)), opus, t0.Add(10*time.Second), t0))
	tr.Apply("alt", ClaudeReading(uni("status", "rejected", "7d-status", "rejected", "7d-reset", unix(reset)), opus, t0, t0))
	ck.add(time.Minute)
	if tr.isSpent("alt", opus) {
		t.Fatal("an older 429 replaced a newer success")
	}

	// A model's headers must not clear another window they don't mention.
	tr.full("alt", ck.t, Paid{}, week(50, reset), modelWeek("fable", 100, reset))
	tr.Apply("alt", ClaudeReading(uni("status", "allowed", "7d-status", "allowed", "7d-utilization", "0.5"), opus, ck.add(time.Second), ck.t))
	if !tr.isSpent("alt", fable) || tr.isSpent("alt", opus) {
		t.Fatal("partial reading changed a window it didn't mention")
	}

	// Early reset or upgrade: a newer full reading with room wins over the stored date.
	tr.full("alt", ck.add(time.Minute), Paid{}, week(3, reset), modelWeek("fable", 4, reset))
	if tr.isSpent("alt", fable) {
		t.Fatal("early reset not noticed")
	}
	// A downgrade can remove a window altogether.
	tr.full("alt", ck.add(time.Minute), Paid{}, week(3, reset))
	if n := len(tr.View().Accounts["alt"].Windows); n != 1 {
		t.Fatalf("%d windows after one disappeared, want 1", n)
	}

	// A usage page read before a refusal, arriving after it, must not clear it.
	started := ck.t
	tr.Apply("alt", ClaudeReading(uni("status", "rejected", "7d-status", "rejected", "7d-reset", unix(reset)), opus, ck.add(time.Second), ck.t))
	tr.full("alt", started, Paid{}, week(3, reset))
	if !tr.isSpent("alt", opus) {
		t.Fatal("a stale usage page cleared a newer refusal")
	}

	// Past its reset the window is empty, without anyone saying so.
	ck.t = reset.Add(time.Second)
	if tr.isSpent("alt", opus) {
		t.Fatal("still used up after its reset")
	}
	// A new refusal without a reset must not inherit the one that has passed.
	tr.Apply("alt", ClaudeReading(uni("status", "rejected", "7d-status", "rejected"), opus, ck.t, ck.t))
	if !tr.isSpent("alt", opus) {
		t.Fatal("a refusal without a reset was ignored")
	}
	ck.add(unknownHold)
	if tr.isSpent("alt", opus) {
		t.Fatal("a refusal without a reset blocks forever")
	}
}

func TestCodexReadings(t *testing.T) {
	reset := t0.Add(72 * time.Hour)
	tr, _ := tracker(t, keystore.Routing{})
	h := hdr("x-codex-plan-type", "pro",
		"x-codex-primary-used-percent", "24", "x-codex-primary-window-minutes", "10080", "x-codex-primary-reset-at", unix(reset), // weekly in the first slot
		"x-codex-secondary-used-percent", "0", "x-codex-secondary-window-minutes", "0",
		"x-codex-bengalfox-primary-used-percent", "100", "x-codex-bengalfox-primary-window-minutes", "300", "x-codex-bengalfox-primary-reset-at", unix(t0.Add(time.Hour)),
		"x-codex-bengalfox-limit-name", "GPT-6.3-Spark",
		"x-codex-mystery-primary-used-percent", "100", "x-codex-mystery-primary-window-minutes", "300",
		"x-codex-credits-has-credits", "false", "x-codex-credits-unlimited", "false")
	tr.Apply("codex", CodexReading(h, t0, t0))
	a := tr.View().Accounts["codex"]
	if a.Plan != "Pro" || a.Windows["7d"].Used != 24 || len(a.Windows) != 3 || a.Paid.CanPay {
		t.Fatalf("%+v", a)
	}
	for model, want := range map[string]bool{astra: false, "gpt-6.3-codex": false, "gpt-6.3-codex-spark": true} {
		if got := tr.isSpent("codex", model); got != want {
			t.Errorf("%s spent = %v, want %v", model, got, want)
		}
	}
	if w := CodexReading(hdr("x-codex-primary-used-percent", "7"), t0, t0).Windows; len(w) != 0 {
		t.Errorf("a window without a length was guessed: %+v", w)
	}
}

func TestParseUsage(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "claude-usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := ParseClaudeUsage(b, t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Windows) != 2 || r.Windows[0].Used != 61.8 || r.Windows[1].ID != "model:fable" || r.Windows[1].Used != 98.4 || !r.Windows[1].Reset.Equal(time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("windows: %+v", r.Windows)
	}
	if p := r.Paid; !p.Enabled || !p.CanPay || p.Used != 41.25 || p.Limit != 50 {
		t.Errorf("paid: %+v", p)
	}
	for name, c := range map[string]struct {
		body string
		can  bool
	}{
		"off":          {`{"extra_usage":{"is_enabled":false,"credits_can_pay":"no"}}`, false},
		"no limit":     {`{"extra_usage":{"is_enabled":true,"used_credits":100,"credits_can_pay":"yes"}}`, true},
		"at its limit": {`{"extra_usage":{"is_enabled":true,"used_credits":5000,"monthly_limit":5000}}`, false},
		"unfunded":     {`{"extra_usage":{"is_enabled":true,"credits_can_pay":"no"}}`, false},
	} {
		if r, err := ParseClaudeUsage([]byte(c.body), t0); err != nil || r.Paid.CanPay != c.can {
			t.Errorf("%s: %+v %v", name, r.Paid, err)
		}
	}
	// Older reply shape, and a kind of limit nobody has seen yet.
	r, _ = ParseClaudeUsage([]byte(`{"five_hour":{"utilization":100},"seven_day_opus":{"utilization":12},"limits":[{"kind":"lunar_cycle","percent":100}]}`), t0)
	tr, _ := tracker(t, keystore.Routing{})
	r.Windows = append(r.Windows[:0:0], r.Windows[0])
	tr.Apply("alt", r)
	if tr.isSpent("alt", opus) || r.Windows[0].Label != "Lunar cycle" {
		t.Errorf("an unknown limit must be shown and never block: %+v", r.Windows)
	}

	at := t0.Add(5 * time.Hour)
	r, err = ParseCodexUsage([]byte(fmt.Sprintf(`{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":24,"limit_window_seconds":604800,"reset_at":%d},"secondary_window":null},
		"additional_rate_limits":null,"model_usage":{"gpt-6-astra":{"available":false,"available_at":%q,"credits_would_enable":true},"gpt-6":{"available":true,"available_at":null}},"credits":{"has_credits":false,"unlimited":false,"balance":"0"}}`,
		at.Unix(), at.Format(time.RFC3339))), t0)
	if err != nil {
		t.Fatal(err)
	}
	tr.Apply("codex", r)
	if !tr.isSpent("codex", "gpt-6.2-astra") || tr.isSpent("codex", "gpt-6.3-codex") {
		t.Errorf("Astra's own limit: %+v", r.Windows)
	}
	if o := tr.Offer(cdx, astra); o.Spent == nil || o.Spent.Window != "Astra limit" || !o.Spent.Until.Equal(at) || o.Other != nil {
		t.Errorf("offer: %+v", o)
	}
	if _, err := ParseCodexUsage([]byte("<html>"), t0); err == nil {
		t.Error("an HTML page was accepted as usage")
	}
}

func TestDecide(t *testing.T) {
	reset := t0.Add(30 * time.Hour)
	on := Paid{Enabled: true, CanPay: true}
	plan, key, credits := StepPlan, StepKey, StepCredits
	cases := []struct {
		name     string
		rt       keystore.Routing
		used     float64 // current plan, weekly
		paid     Paid
		other    float64 // the other plan, weekly
		noKey    bool
		want     []Step
		refusals string // part of the refusal, "" = none
	}{
		{name: "plan has room", used: 40, other: 10, want: []Step{plan, key}},
		{name: "plan has room, credits on", used: 40, paid: on, other: 10, want: []Step{plan, key}},
		{name: "plan has room, no key", used: 40, other: 10, noKey: true, want: []Step{plan}},
		{name: "nearly full would bill, so API budgets first", used: 99, paid: on, other: 100, want: []Step{key, plan}},
		{name: "nearly full can't bill", used: 99, other: 100, want: []Step{plan, key}},
		{name: "used up: API budgets, then usage credits", used: 100, paid: on, other: 100, want: []Step{key, credits}},
		{name: "used up, no key: usage credits", used: 100, paid: on, other: 100, noKey: true, want: []Step{credits}},
		{name: "used up, other plan free: never usage credits", used: 100, paid: on, other: 10, want: []Step{key}, refusals: "Claude still has included usage"},
		{name: "used up, no key, other plan free: stop", used: 100, paid: on, other: 10, noKey: true, refusals: "Claude still has included usage"},
		{name: "usage credits off in cap", rt: keystore.Routing{NoUsageCredits: true}, used: 100, paid: on, other: 100, want: []Step{key}, refusals: "turned off in the dashboard"},
		{name: "API budgets off", rt: keystore.Routing{NoAPICredits: true}, used: 100, paid: on, other: 100, want: []Step{credits}},
		{name: "nothing left anywhere: ask the provider", used: 100, other: 100, noKey: true, want: []Step{plan}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr, _ := tracker(t, c.rt)
			tr.full("alt", t0, c.paid, week(c.used, reset))
			tr.full("claude", t0, Paid{}, week(c.other, reset))
			d := tr.Decide(alt, opus, !c.noKey, "this month's API budget is used up")
			if !reflect.DeepEqual(d.Steps, c.want) {
				t.Errorf("steps %v, want %v", d.Steps, c.want)
			}
			if (d.Refusal == "") != (c.refusals == "") || !strings.Contains(d.Refusal, c.refusals) {
				t.Errorf("refusal %q, want %q", d.Refusal, c.refusals)
			}
		})
	}

	// Nothing known yet: just use the plan. An account that was never read is no offer.
	tr, _ := tracker(t, keystore.Routing{})
	if d := tr.Decide(alt, opus, false, ""); !reflect.DeepEqual(d.Steps, []Step{plan}) {
		t.Errorf("unknown account: %+v", d)
	}
	tr.full("alt", t0, on, week(100, reset))
	if d := tr.Decide(alt, opus, false, ""); !reflect.DeepEqual(d.Steps, []Step{credits}) {
		t.Errorf("offered an account nothing is known about: %+v", d)
	}
	// Per model: Fable is out on both, Opus is fine.
	tr.full("alt", t0.Add(time.Second), on, week(60, reset), modelWeek("fable", 100, reset))
	tr.full("claude", t0, Paid{}, week(10, reset), modelWeek("fable", 100, reset))
	if d := tr.Decide(alt, fable, true, ""); !reflect.DeepEqual(d.Steps, []Step{key, credits}) {
		t.Errorf("fable: %+v", d)
	}
	if d := tr.Decide(alt, opus, true, ""); !reflect.DeepEqual(d.Steps, []Step{plan, key}) {
		t.Errorf("opus: %+v", d)
	}
}

func TestKeyBlocks(t *testing.T) {
	tr, ck := tracker(t, keystore.Routing{})
	for _, want := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, time.Hour} {
		tr.BlockKey("anthropic", "rejected", 0)
		tr.BlockKey("anthropic", "rejected", 0) // a second request that was already on its way
		ck.add(want - time.Second)
		if tr.KeyProblem("anthropic") == "" {
			t.Fatalf("released before %s", want)
		}
		ck.add(time.Second)
		if tr.KeyProblem("anthropic") != "" {
			t.Fatalf("still blocked after %s", want)
		}
	}
	tr.KeyWorked("anthropic")
	tr.BlockKey("anthropic", "rejected", 0)
	if tr.KeyProblem("openai") != "" {
		t.Error("one provider's key blocked the other's")
	}
	if ck.add(time.Minute); tr.KeyProblem("anthropic") != "" {
		t.Error("success didn't reset the pause")
	}
}

func TestRefuseAndServed(t *testing.T) {
	tr, ck := tracker(t, keystore.Routing{})
	tr.Refuse("codex", astra, "Usage limit", t0.Add(time.Hour), t0)
	if !tr.isSpent("codex", astra) || tr.isSpent("codex", "gpt-6.3-codex") {
		t.Fatal("a refusal that names no limit must block only its model")
	}
	tr.Served("codex", astra, t0.Add(-time.Second))
	if !tr.isSpent("codex", astra) {
		t.Fatal("an older success cleared a newer refusal")
	}
	tr.Served("codex", astra, ck.add(time.Second))
	if tr.isSpent("codex", astra) {
		t.Fatal("a newer success didn't clear the refusal")
	}
	tr.full("alt", t0, Paid{Enabled: true, CanPay: true}, week(100, t0.Add(time.Hour)))
	tr.NoCredits("alt", "out_of_credits", ck.t)
	if p := tr.View().Accounts["alt"].Paid; p.CanPay || !p.Enabled {
		t.Errorf("credits after running out: %+v", p)
	}
}

func TestRecordAndView(t *testing.T) {
	tr, ck := tracker(t, keystore.Routing{})
	tr.Record(alt, opus, "plan", "Alt", "", "run1", "sess1")
	if len(tr.View().Events) != 0 {
		t.Fatal("starting on the plan is not a change")
	}
	tr.full("alt", t0, Paid{}, week(100, t0.Add(time.Hour)))
	ck.add(time.Second)
	tr.Record(alt, opus, "api", "Team", "", "run1", "")
	tr.Record(alt, opus, "api", "Team", "", "run1", "")
	v := tr.View()
	if len(v.Events) != 1 || v.Events[0].From != "Alt" || v.Events[0].To != "Team" || v.Events[0].Reason != "Alt's weekly limit is used up" {
		t.Fatalf("events: %+v", v.Events)
	}
	if r, ok := tr.Run("run1"); !ok || r.Session != "sess1" || r.Model != opus {
		t.Errorf("run: %+v", r)
	}
	v.Accounts["alt"].Windows["7d"] = Window{}
	delete(v.Last, "claude")
	if !tr.isSpent("alt", opus) || len(tr.View().Last) != 1 {
		t.Error("changing a view changed the state")
	}
	for i := range 700 {
		ck.add(time.Second)
		tr.Record(alt, opus, "plan", "Alt", "", fmt.Sprint("r", i), "s")
	}
	if _, ok := tr.Run("r699"); !ok || len(tr.runs) > 300 {
		t.Errorf("%d runs kept", len(tr.runs))
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plans.json")
	mk := func() *Tracker {
		return NewTracker(func() []keystore.Subscription { return []keystore.Subscription{alt, main} }, func() keystore.Routing { return keystore.Routing{} }, nil, file)
	}
	a := mk()
	now := time.Now()
	a.full("alt", now, Paid{}, week(100, now.Add(time.Hour)))
	a.Save()
	b, _ := os.ReadFile(file)
	bad := strings.Replace(string(b), `"accounts": {`, `"accounts": {"claude": {"windows": "broken"},`, 1)
	if err := os.WriteFile(file, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := mk(); !got.isSpent("alt", opus) || got.isSpent("claude", opus) {
		t.Error("one bad record lost the others")
	}
	_ = os.WriteFile(file, []byte("not json"), 0o600)
	if mk().isSpent("alt", opus) {
		t.Error("unreadable state should start fresh")
	}
}

func writeLogin(t *testing.T, dir string, expires, ends time.Time) {
	t.Helper()
	s := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok","refreshToken":"never-read","expiresAt":%d,"refreshTokenExpiresAt":%d,"subscriptionType":"max","rateLimitTier":"default_claude_max_20x"}}`, expires.UnixMilli(), ends.UnixMilli())
	if err := os.WriteFile(LoginFile(keystore.ToolClaude, dir), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPolling(t *testing.T) {
	var calls atomic.Int32
	status := http.StatusOK
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("authorization: %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(status)
		fmt.Fprint(w, `{"seven_day":{"utilization":12,"resets_at":"2027-01-01T00:00:00Z"}}`)
	}))
	defer ts.Close()
	dir := t.TempDir()
	sub := keystore.Subscription{ID: "alt", Tool: keystore.ToolClaude, Name: "Alt", Dir: dir}
	ck := &clock{time.Now()}
	tr := NewTracker(func() []keystore.Subscription { return []keystore.Subscription{sub} }, func() keystore.Routing { return keystore.Routing{} }, ts.Client(), "")
	tr.Ends, tr.now = Endpoints{Claude: ts.URL}, func() time.Time { return ck.t }
	want := func(n int32, what string) {
		t.Helper()
		tr.PollDue(context.Background())
		if got := calls.Load(); got != n {
			t.Fatalf("%s: %d calls, want %d", what, got, n)
		}
	}
	acct := func() Account { return tr.View().Accounts["alt"] }

	want(0, "not signed in")
	if a := acct(); a.Problem != "signin" || !strings.Contains(a.Note, "claude-auto --account alt") {
		t.Fatalf("%+v", a)
	}
	writeLogin(t, dir, ck.t.Add(-time.Hour), ck.t.Add(24*time.Hour*30))
	want(0, "expired token is never sent")
	if a := acct(); a.Problem != "idle" || a.Plan != "Max 20x" {
		t.Fatalf("%+v", a)
	}
	writeLogin(t, dir, ck.t.Add(8*time.Hour), ck.t.Add(24*time.Hour*30))
	want(1, "login came back")
	if a := acct(); a.Problem != "" || a.Windows["7d"].Used != 12 {
		t.Fatalf("%+v", a)
	}
	for range 5 { // hurrying again and again must not break the floor
		tr.Hurry("alt")
		want(1, "hurry within the floor")
	}
	ck.add(pollFloor)
	want(2, "hurry after the floor")
	ck.add(2 * pollFloor)
	want(2, "not hurried")
	ck.add(pollEvery)
	status = http.StatusTooManyRequests
	want(3, "due")
	tr.Hurry("alt")
	ck.add(pollEvery - time.Second)
	want(3, "a busy usage page is left alone, whoever asks")
	ck.add(time.Second)
	want(4, "after the pause")
	ck.add(2*pollEvery - time.Second)
	want(4, "the pause grows")
	if a := acct(); a.Windows["7d"].Used != 12 || tr.isSpent("alt", opus) {
		t.Error("a busy usage page says nothing about the account")
	}
	writeLogin(t, dir, ck.t.Add(8*time.Hour), ck.t.Add(-time.Minute))
	ck.add(time.Second)
	want(4, "ended login")
	if a := acct(); a.Problem != "signin" {
		t.Fatalf("%+v", a)
	}
}

func TestReadLoginCodex(t *testing.T) {
	dir := t.TempDir()
	put := func(s string) { _ = os.WriteFile(LoginFile(keystore.ToolCodex, dir), []byte(s), 0o600) }
	exp := t0.Add(time.Hour)
	jwt := "h." + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix()))) + ".s"
	put(`{"OPENAI_API_KEY":null,"tokens":{"access_token":"` + jwt + `","account_id":"acc"}}`)
	if l, err := ReadLogin(keystore.ToolCodex, dir); err != nil || !l.Expires.Equal(exp) || l.AccountID != "acc" {
		t.Errorf("%+v %v", l, err)
	}
	put(`{"OPENAI_API_KEY":"sk-x"}`)
	if _, err := ReadLogin(keystore.ToolCodex, dir); err != ErrAPIKey {
		t.Error(err)
	}
	put(`{}`)
	if _, err := ReadLogin(keystore.ToolCodex, dir); err != ErrNoLogin {
		t.Error(err)
	}
}

func TestFamily(t *testing.T) {
	for in, want := range map[string]string{fable: "fable", "Fable": "fable", "claude-opus-5-6[1m]": "opus", "GPT-6.3-Astra": "astra", astra: "astra", "gpt-6.3-codex": "6.3", "gpt-6.3-codex-spark": "spark", "claude-3-5-haiku-latest": "haiku"} {
		if got := Family(in); got != want {
			t.Errorf("Family(%q) = %q, want %q", in, got, want)
		}
	}
}

// A model the plan doesn't include is unknown to the usage page, so the page must not
// erase it, unless it does list the model or the plan changes.
func TestModelNotInPlan(t *testing.T) {
	reset := t0.Add(30 * time.Hour)
	learn := map[string]func(*Tracker){
		"refused": func(tr *Tracker) { tr.NotIncluded("alt", "fable", "Fable isn't in this plan", t0) },
		"billed": func(tr *Tracker) {
			tr.Apply("alt", ClaudeReading(uni("status", "allowed", "overage-in-use", "true", "overage-status", "allowed", "7d-status", "allowed", "7d-utilization", "0.1", "representative-claim", "seven_day_overage_included"), fable, t0, t0))
		},
	}
	for name, f := range learn {
		tr, ck := tracker(t, keystore.Routing{})
		f(tr)
		ck.add(5 * time.Minute)
		tr.full("alt", ck.t, Paid{}, week(10, reset))
		if !tr.isSpent("alt", fable) || tr.isSpent("alt", opus) {
			t.Errorf("%s: the usage page erased what we learned", name)
		}
		if ck.add(time.Hour); tr.isSpent("alt", fable) {
			t.Errorf("%s: never tried again", name)
		}
		f(tr)
		ck.t = t0.Add(5 * time.Minute)
		tr.full("alt", ck.t, Paid{}, week(10, reset), modelWeek("fable", 20, reset))
		if tr.isSpent("alt", fable) {
			t.Errorf("%s: the page lists the model with room, and wasn't believed", name)
		}
	}
	tr, _ := tracker(t, keystore.Routing{})
	tr.acct("alt").Plan = "Pro"
	learn["refused"](tr)
	tr.acct("alt").setPlan("Max 20x")
	if tr.isSpent("alt", fable) {
		t.Error("an upgrade must be noticed at once")
	}
}

func TestDecideFast(t *testing.T) {
	on := Paid{Enabled: true, CanPay: true}
	for _, c := range []struct {
		name string
		rt   keystore.Routing
		paid Paid
		key  bool
		want []Step
	}{
		{"API budgets, then usage credits", keystore.Routing{}, on, true, []Step{StepKey, StepCredits}},
		{"no usage credits", keystore.Routing{}, Paid{}, true, []Step{StepKey}},
		{"usage credits turned off here", keystore.Routing{NoUsageCredits: true}, on, true, []Step{StepKey}},
		{"nothing: the provider explains", keystore.Routing{}, Paid{}, false, []Step{StepPlan}},
		{"nothing allowed: we explain", keystore.Routing{NoUsageCredits: true}, on, false, nil},
	} {
		tr, _ := tracker(t, c.rt)
		tr.full("alt", t0, c.paid, week(10, t0.Add(time.Hour)))
		d := tr.DecideFast(alt, c.key, "no API key is set up")
		if !reflect.DeepEqual(d.Steps, c.want) || (d.Refusal != "") != (c.want == nil) {
			t.Errorf("%s: %+v", c.name, d)
		}
	}
}

func TestWrongClock(t *testing.T) {
	reset := t0.Add(30 * time.Hour)
	tr, ck := tracker(t, keystore.Routing{})
	ck.add(6 * time.Hour) // the clock is ahead, then gets corrected
	tr.full("alt", ck.t, Paid{}, week(100, reset))
	tr.BlockKey("k", "rejected", 0)
	tr.acct("alt").NextPoll = ck.t.Add(pollEvery)
	ck.t = t0
	tr.full("alt", ck.t, Paid{}, week(10, reset))
	if tr.isSpent("alt", opus) || tr.KeyProblem("k") != "" {
		t.Error("facts from the future outlived the wrong clock")
	}
	// A clock that is a little ahead: refused now, although the reset seems to be over.
	tr.Apply("alt", ClaudeReading(uni("status", "rejected", "5h-status", "rejected", "5h-utilization", "1", "5h-reset", unix(t0.Add(-time.Minute))), opus, t0, t0))
	if !tr.isSpent("alt", opus) {
		t.Error("a refusal was ignored")
	}
	if ck.add(2 * time.Minute); tr.isSpent("alt", opus) {
		t.Error("the plan wasn't tried again")
	}
}

func TestVersionOnlyModelNames(t *testing.T) {
	r, err := ParseCodexUsage([]byte(`{"plan_type":"pro","model_usage":{"gpt-6":{"available":false}}}`), t0)
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := tracker(t, keystore.Routing{})
	tr.Apply("codex", r)
	if !tr.isSpent("codex", "gpt-6") || tr.isSpent("codex", "gpt-6-astra") {
		t.Error("gpt-6 being out says nothing about gpt-6-astra")
	}
}

func TestWhoseLogin(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	write := func(dir, tok string) {
		os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"`+tok+`"}}`), 0o600)
	}
	write(a, "tok-a")
	write(b, "tok-b")
	one, two := keystore.Subscription{ID: "one", Tool: "claude", Dir: a}, keystore.Subscription{ID: "two", Tool: "claude", Dir: b}
	tr := NewTracker(func() []keystore.Subscription { return []keystore.Subscription{one, two} }, func() keystore.Routing { return keystore.Routing{} }, http.DefaultClient, "")
	for tok, want := range map[string]string{"tok-a": "one", "tok-b": "two", "just-renewed": "one"} {
		if got := tr.Whose(one, tok).ID; got != want {
			t.Errorf("%s belongs to %s, want %s", tok, got, want)
		}
	}
	tr.acct("one").Fails, tr.acct("one").NextPoll = 3, time.Now().Add(time.Hour)
	write(a, "tok-c") // signed in to something else
	if tr.Whose(one, "tok-c"); tr.acct("one").NextPoll.After(time.Now().Add(time.Second)) {
		t.Error("a new login must be read soon")
	}
}
