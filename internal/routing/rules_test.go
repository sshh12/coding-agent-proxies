package routing

import (
	"strings"
	"testing"
)

func TestRules(t *testing.T) {
	p, err := Parse(`# first match per candidate
start
 login by project, remaining if eligible(included)
 login by remaining
live
 api_budget by runway, usd_left if tool = claude and eligible(api_credit) and runway >= 90m and usd_left > 2
 included if plan_remaining >= 5%
 api_budget if budget = backup
 api_budget
handoff
 login by remaining if plan_runway < 1h
`)
	if err != nil || !p.NeedsForecast() {
		t.Fatal(err)
	}
	n := func(v float64) *float64 { return &v }
	budget := func(id string, run *float64) Candidate {
		return Candidate{Source: Budget, Tool: "claude", ID: id, Budget: id, Eligible: map[string]bool{Credit: true}, USD: n(4), Runway: run}
	}
	items := []Candidate{budget("backup", nil), budget("small", n(60)), budget("mid", n(5400)), budget("large", n(7200)), {Source: Included, ID: "login", PlanRemaining: n(5)}}
	ids := func() string {
		var out []string
		for _, c := range p.Order(Live, items) {
			out = append(out, c.ID)
		}
		return strings.Join(out, ",")
	}
	if got := ids(); got != "large,mid,login,backup,small" {
		t.Fatal(got)
	}
	items[3].Tool = "codex"
	items[2].Eligible[Credit] = false
	if got := ids(); got != "login,backup,small,mid,large" {
		t.Fatal(got)
	}
	if len(p.Order(Handoff, []Candidate{{Source: Login, PlanRunway: n(3500)}, {Source: Login}})) != 1 {
		t.Fatal("unknown forecast matched")
	}
}

func TestNegation(t *testing.T) {
	p, err := Parse(`start
 login
live
 usage_credits if tool = claude and not handoff
 api_budget unless runway < 1h
 api_credit if not usd_left = 0
handoff
 off`)
	if err != nil {
		t.Fatal(err)
	}
	seconds := 3600.0
	got := p.Order(Live, []Candidate{
		{Source: Extra, Tool: "codex"}, {Source: Extra, Tool: "claude", Handoff: true},
		{Source: Extra, Tool: "claude", ID: "allowed"}, {Source: Budget}, {Source: Credit},
		{Source: Budget, Runway: &seconds, ID: "known"},
	})
	if len(got) != 2 || got[0].ID != "allowed" || got[1].ID != "known" {
		t.Fatal(got)
	}
}

func TestProjectSyntax(t *testing.T) {
	for _, cond := range []string{`project = "client with no closing quote`, `project = ""`, `project = a/b`, `project = "team"oops`, `project = alpha"one"`, `key = x`} {
		if _, err := Parse("start\n login if " + cond + "\nlive\n included\nhandoff\n off"); err == nil {
			t.Fatal(cond)
		}
	}
	p, err := Parse("start\n login\nlive\n api_budget if not project = team\nhandoff\n off")
	if err != nil || len(p.Order(Live, []Candidate{{Source: Budget}})) != 0 {
		t.Fatal("missing project admitted", err)
	}
}

func TestInvalidRules(t *testing.T) {
	for _, bad := range []string{"login", "included if", "api_budget if tool = other", "included if runway > later", "usage_credits if remaining > 101%", "api_credit unless handoff and", "api_budget by bad", "included if eligible(card)", "api_credit if usd_left > NaN", "included if tool = claude or tool = codex", "included if eligible(api_credit) and typo", "api_credit if runway > 1h extra", "included unless eligible()", "api_budget if usd_left = -10", "usage_credits unless handoff and tool = claude", "included if not", "api_budget unless not eligible(included)", "included by runway", "usage_credits by remaining", "usage_credits if remaining > 10%"} {
		if _, err := Parse("start\n login\nlive\n " + bad + "\nhandoff\n off"); err == nil || !strings.Contains(err.Error(), "line 4:") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	for _, bad := range []string{"", Default + "live\n included", Default + "off", strings.Repeat("#", MaxSize+1), "start\n login\nlive\n included"} {
		if _, err := Parse(bad); err == nil {
			t.Fatal("accepted bad section or size")
		}
	}
}
