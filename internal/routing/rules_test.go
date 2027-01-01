package routing

import (
	"slices"
	"strings"
	"sync"
	"testing"
)

func load(t testing.TB, text string) *Policy {
	t.Helper()
	p, err := Parse(text, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultAndExplanation(t *testing.T) {
	active := Subscription{ID: "work", Eligible: map[string]bool{IncludedSubscriptionUsage: true}}
	other := Subscription{ID: "other", Eligible: active.Eligible}
	r1, r2 := 30., 90.
	active.Remaining, other.Remaining = &r1, &r2
	subs := []Subscription{active, other}
	p, err := Explain(Default, nil)
	if err != nil {
		t.Fatal(err)
	}
	ev := p.Begin(Request{Tool: "claude", Forecast: func(string) Forecast { t.Fatal("unexpected forecast"); return Forecast{} }})
	if id, err := ev.Start(subs, "work"); err != nil || id != "work" {
		t.Fatal(id, err)
	}
	active.Exhausted = true
	if id, err := ev.OfferOnExit(active, subs[1:]); err != nil || id != "other" {
		t.Fatal(id, err)
	}
	if got, err := ev.Live(active, &other, []Payment{{Source: Extra}, {Source: Budget, Key: "k", Budget: "b"}}); err != nil || !slices.Equal(got, []int{1}) {
		t.Fatal(got, err)
	}
	lines := strings.Join(ev.Trace, "\n")
	for _, want := range []string{"start:", "subscription_last_here", "offer_on_exit:", "live:", "[True]", "[False]", "[return]"} {
		if !strings.Contains(lines, want) {
			t.Fatal(want, lines)
		}
	}
}

func TestSandboxAndResults(t *testing.T) {
	for _, src := range []string{"", "def start(ctx):\n    pass", "load(\"file\", \"a\")\n" + Default, "open(\"secrets\")\n" + Default, strings.Replace(Default, "start(ctx)", "start()", 1), strings.Repeat(" ", MaxSize+1) + Default} {
		if _, err := Parse(src, nil); err == nil {
			t.Fatalf("accepted %.80s", src)
		}
	}
	const header = "def start(ctx): return None\ndef offer_on_exit(ctx): return None\ndef live(ctx):\n    "
	for _, body := range []string{"return [ctx.subscription]", "return [\"fake\"]", "return None", "return ctx.secret", "return ctx.subscription.eligible(\"typo\")", "ctx.included_subscription_usage.clear()\n    return []", "return live(ctx)", "return [i for i in range(100000)]"} {
		p := load(t, header+body)
		if _, err := p.Begin(Request{}).Live(Subscription{}, nil, nil); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
	p := load(t, "def start(ctx): return 'other'\ndef offer_on_exit(ctx): return ctx.subscription\ndef live(ctx): return []")
	ev := p.Begin(Request{})
	if _, err := ev.Start(nil, ""); err == nil {
		t.Fatal("invented login")
	}
	if _, err := ev.OfferOnExit(Subscription{}, nil); err == nil {
		t.Fatal("offered self")
	}
}

func TestConcurrentEvaluation(t *testing.T) {
	p := load(t, `def start(ctx): return None
def offer_on_exit(ctx): return None
def live(ctx):
    b = ctx.budget("shared")
    if b and b.usd_left >= 25:
        return [b] + ctx.api_budgets
    return []
`)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			usd := float64(i)
			ev := p.Begin(Request{})
			order, err := ev.Live(Subscription{}, nil, []Payment{{Source: Budget, Budget: "shared", Key: "first", USD: &usd}, {Source: Budget, Budget: "shared", Key: "next", USD: &usd}})
			if err != nil || len(ev.Trace) != 0 || (i < 25 && len(order) != 0) || (i >= 25 && !slices.Equal(order, []int{0, 1})) {
				t.Errorf("%d: %v %v", i, order, err)
			}
		})
	}
	wg.Wait()
}

func TestBudgetIDResolvesConfiguredDisplayNames(t *testing.T) {
	// A name can match a different budget's ID. Only display names count.
	names := BudgetNames{{ID: "team", Name: "Other"}, {ID: "work", Name: "Team"}}
	const source = `TEAM = budget_id(" Team ")
def start(ctx): return None
def offer_on_exit(ctx): return None
def live(ctx):
    return [b for b in ctx.api_budgets if b.id == TEAM and b.id == budget_id(name = "TEAM")]
`
	for _, compile := range []func(string, BudgetNames) (*Policy, error){Parse, Explain} {
		snapshot := slices.Clone(names)
		p, err := compile(source, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		snapshot[1].Name = "Renamed"
		ev := p.Begin(Request{})
		payments := []Payment{{Source: Budget, Budget: "team", Key: "other"}, {Source: Budget, Budget: "work", Key: "a"}, {Source: Budget, Budget: "work", Key: "b"}}
		if order, err := ev.Live(Subscription{}, nil, payments); err != nil || !slices.Equal(order, []int{1, 2}) {
			t.Fatal(order, err)
		}
		if order, err := p.Begin(Request{}).Live(Subscription{}, nil, payments[:1]); err != nil || len(order) != 0 {
			t.Fatal(order, err)
		}
		for _, tc := range []struct {
			budgets BudgetNames
			want    string
		}{
			{nil, "unknown budget name"},
			{names[:1], "unknown budget name"},
			{BudgetNames{{ID: "one", Name: "team"}, {ID: "two", Name: "TeAm"}}, "ambiguous budget name"},
		} {
			if _, err := compile(source, tc.budgets); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "routing.star:1") {
				t.Fatal(err)
			}
		}
	}
}

func TestIncludedSubscriptionUsage(t *testing.T) {
	p := load(t, `def start(ctx): return None
def offer_on_exit(ctx): return None
def live(ctx):
    allowance = ctx.included_subscription_usage
    if allowance and allowance[0].source != "included_subscription_usage":
        fail("unexpected subscription source")
    if ctx.subscription.eligible("included_subscription_usage"):
        return allowance
    if ctx.subscription.unknown:
        return allowance + ctx.api_budgets
    return ctx.usage_credits
`)
	included := Payment{Source: IncludedSubscriptionUsage}
	api := Payment{Source: Budget, Budget: "work", Key: "key"}
	extra := Payment{Source: Extra}
	for _, tc := range []struct {
		sub     Subscription
		choices []Payment
		want    []int
	}{
		{Subscription{Eligible: map[string]bool{IncludedSubscriptionUsage: true}}, []Payment{api, included}, []int{1}},
		{Subscription{Unknown: true}, []Payment{api, included}, []int{1, 0}},
		{Subscription{Exhausted: true}, []Payment{api, extra}, []int{1}},
	} {
		order, err := p.Begin(Request{}).Live(tc.sub, nil, tc.choices)
		if err != nil || !slices.Equal(order, tc.want) {
			t.Fatalf("%+v: %v, %v", tc.sub, order, err)
		}
	}
}

func TestContextMetricsAndSourceEligibility(t *testing.T) {
	p := load(t, `def start(ctx): return None
def offer_on_exit(ctx): return None
def live(ctx):
    s = ctx.subscription
    if ctx.provider != "anthropic" or ctx.mode != "print" or ctx.tool != "claude":
        return []
    if not s.eligible("api_credit") or s.eligible("included_subscription_usage") or not s.unknown:
        return []
    grant = ctx.api_credits[0]
    if s.used == None and s.runway_hours == None and s.active_sessions == 2:
        if grant.runway_hours == 1.25 and grant.active_sessions == 3:
            return [grant]
    return []
`)
	forecasts := func(id string) Forecast {
		if id == "sub:work" {
			return Forecast{ActiveSessions: 2}
		}
		if id != "budget:grant" {
			t.Fatal(id)
		}
		h := 1.25
		return Forecast{Hours: &h, ActiveSessions: 3}
	}
	ev := p.Begin(Request{Tool: "claude", Provider: "anthropic", Mode: "print", Forecast: forecasts})
	active := Subscription{ID: "work", Unknown: true, Eligible: map[string]bool{Credit: true}}
	if order, err := ev.Live(active, nil, []Payment{{Source: Credit, Budget: "grant", Key: "test"}}); err != nil || !slices.Equal(order, []int{0}) {
		t.Fatal(order, err)
	}
}

func BenchmarkLive(b *testing.B) {
	p := load(b, Default)
	active := Subscription{ID: "work"}
	payments := []Payment{{Source: IncludedSubscriptionUsage}, {Source: Budget, Budget: "test", Key: "key"}}
	b.ReportAllocs()
	for b.Loop() {
		ev := p.Begin(Request{Tool: "claude", Project: "demo"})
		if _, err := ev.OfferOnExit(active, nil); err != nil {
			b.Fatal(err)
		}
		if _, err := ev.Live(active, nil, payments); err != nil {
			b.Fatal(err)
		}
	}
}
