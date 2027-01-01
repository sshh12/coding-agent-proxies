package proxy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/routing"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

// Selection is the same decision for a launcher preview and a real request.
// Keys and login directories stay inside the proxy.
type Selection struct {
	Sub, Other *keystore.Subscription
	OtherUsed  float64
	Spent, Why string
	Payments   []Payment
	Skipped    []string
}

// paymentStep is one way to pay for a request.
type paymentStep int

const (
	stepPlan    paymentStep = iota // the session's own login, on included usage
	stepKey                        // apx's API key
	stepCredits                    // the session's own login, on paid usage credits
)

type Payment struct {
	Step  paymentStep
	Key   *keystore.Key
	Label string
}

type Session struct {
	Tool, Account, ProjectAccount, Project, Model string
	App, Fast, LoginFailed, DeferOverage          bool
	AssumeExhausted                               bool                // preview only, after the start decision
	AssumeBudgetLeft                              map[string]*float64 // preview only, by budget ID
}

func (q Session) freeReview() bool {
	return q.Tool == keystore.ToolCodex && q.Model == store.CodexAutoReview
}

// A cached reading can outlive the local login (e.g. logout between polls).
// Expired access tokens are fine if the CLI can still refresh them.
func signedIn(s keystore.Subscription, now time.Time) bool {
	l, err := plan.ReadLogin(s.Tool, s.Dir)
	return err == nil && (l.SignInBefore.IsZero() || now.Before(l.SignInBefore))
}

func number(v float64) *float64 { return &v }

// Select keeps the user's login fixed once provided. Only the start and
// handoff sections see more than one login. The latter can only make an offer.
func (p *Proxy) Select(ctx context.Context, d *keystore.Data, q Session, failed map[string]string) Selection {
	now := time.Now()
	view := p.Plans.View()
	var out Selection
	var runway map[string]*float64
	if d.Policy.NeedsForecast() && p.Runways != nil {
		runway = p.Runways(ctx, d, q, now)
	}
	var funding fundingOptions
	if !q.freeReview() {
		funding = p.funding(d, q, failed, runway, now)
	}
	out.Why = funding.why
	var logins []routing.Candidate
	var own routing.Candidate
	var others []routing.Candidate
	for _, sub := range d.Subs(q.Tool) {
		a := view.Accounts[sub.ID]
		if q.Account == "" && !signedIn(sub, now) {
			continue
		}
		u := a.Usage(q.Model, now)
		if q.freeReview() {
			// ChatGPT reviews do not consume any plan window or paid credits.
			u = plan.Usage{Remaining: number(100)}
		}
		c := routing.Candidate{
			Source: routing.Login, ID: sub.ID, Account: sub.ID, Tool: q.Tool, Model: q.Model, LastHere: q.ProjectAccount == sub.ID, Project: q.Project,
			Unknown:   u.Spent == nil && u.Remaining == nil,
			NearLimit: u.NearLimit, Eligible: map[string]bool{
				routing.Included: !q.Fast && u.Spent == nil && u.Remaining != nil,
				routing.Credit:   funding.ready[routing.Credit], routing.Budget: funding.ready[routing.Budget],
				routing.Extra: (u.Spent != nil || q.Fast) && a.Paid.Enabled && a.Paid.CanPay,
			},
			Remaining: u.Remaining, Runway: runway["sub:"+sub.ID],
		}
		if u.Spent != nil {
			c.Remaining, c.Runway = number(0), number(0)
		}
		logins = append(logins, c)
		if sub.ID == q.Account {
			own = c
		}
	}
	if q.Account == "" {
		ranked := d.Policy.Order(routing.Start, logins)
		if len(ranked) == 0 {
			return Selection{Why: "No login matched the start rules. Check your sign-ins or use --account."}
		}
		own = ranked[0]
	}
	sub := d.Sub(own.Account)
	if sub == nil {
		return Selection{Why: "No such account for " + q.Tool}
	}
	out.Sub = sub
	if q.AssumeExhausted && !q.freeReview() {
		paid := view.Accounts[sub.ID].Paid
		own.Exhausted, own.Unknown = true, false
		own.NearLimit = paid.CanPay
		own.Remaining, own.Runway = number(0), number(0)
		own.Eligible[routing.Included], own.Eligible[routing.Extra] = false, paid.Enabled && paid.CanPay
		out.Spent = "Simulating the end of included usage on " + sub.Name
	} else if sp := view.Accounts[sub.ID].Usage(q.Model, now).Spent; sp != nil && !q.freeReview() {
		own.Exhausted = true
		out.Spent = fmt.Sprintf("%s's %s is used up until %s", sub.Name, sp.Window, plan.When(sp.Until, now))
	}
	own.PlanRemaining, own.PlanRunway = own.Remaining, own.Runway
	if !q.Fast && !q.freeReview() {
		for _, c := range logins {
			if c.ID != sub.ID && c.Eligible[routing.Included] {
				c.Exhausted = own.Exhausted
				c.PlanRemaining, c.PlanRunway = own.Remaining, own.Runway
				others = append(others, c)
			}
		}
		for _, c := range d.Policy.Order(routing.Handoff, others) {
			other := d.Sub(c.ID)
			if q.Account != "" && !signedIn(*other, now) {
				continue
			}
			out.Other = other
			out.OtherUsed = 100 - *c.Remaining
			own.Handoff = true
			break
		}
	}

	var choices []routing.Candidate
	if q.DeferOverage {
		own.Eligible[routing.Extra] = false
	}
	if q.LoginFailed {
		// Both sources share the rejected credential. Tests on API rules
		// must see the same eligibility as the next attempt.
		own.Eligible[routing.Included], own.Eligible[routing.Extra] = false, false
	} else if !own.Exhausted && !q.Fast {
		own.Source = routing.Included
		choices = append(choices, own)
	} else if own.Eligible[routing.Extra] {
		// Included and extra use the same credential. We can't force the
		// provider to spend extra while included usage is still available.
		own.Source = routing.Extra
		choices = append(choices, own)
	}
	for _, c := range funding.candidates {
		c.Account, c.Model, c.Project = own.Account, own.Model, own.Project
		c.Eligible, c.Exhausted, c.Handoff = own.Eligible, own.Exhausted, own.Handoff
		c.PlanRemaining, c.PlanRunway = own.Remaining, own.Runway
		choices = append(choices, c)
	}
	ordered := d.Policy.Order(routing.Live, choices)
	for _, candidate := range choices {
		if !slices.ContainsFunc(ordered, func(c routing.Candidate) bool { return candidate.ID == c.ID && candidate.Source == c.Source }) {
			label := candidate.Source
			if candidate.Source == routing.Budget || candidate.Source == routing.Credit {
				label = funding.labels[candidate.ID]
			}
			out.Skipped = append(out.Skipped, label+" excluded by live rules")
		}
	}
	for _, c := range ordered {
		switch c.Source {
		case routing.Included:
			out.Payments = append(out.Payments, Payment{Step: stepPlan, Label: "included usage"})
		case routing.Extra:
			out.Payments = append(out.Payments, Payment{Step: stepCredits, Label: "paid usage credits"})
		default:
			out.Payments = append(out.Payments, Payment{Step: stepKey, Key: d.Key(c.ID), Label: funding.labels[c.ID]})
		}
	}
	if len(out.Payments) == 0 {
		if out.Why == "" {
			out.Why = "no payment source matches the live rules"
		}
		if q.Fast {
			out.Why = "fast mode requires API funding or enabled usage credits, " + out.Why
		}
	}
	return out
}

type fundingOptions struct {
	candidates []routing.Candidate
	ready      map[string]bool
	labels     map[string]string
	why        string
}

// funding applies provider, key and budget constraints before any rules run.
// The eligibility checks and the actual fallback list use this same set.
func (p *Proxy) funding(d *keystore.Data, q Session, failed map[string]string, runway map[string]*float64, now time.Time) fundingOptions {
	var funding []routing.Candidate
	ready := map[string]bool{}
	var reasons []string
	keys := d.KeysFor(keystore.ProviderOf(q.Tool))
	labels := map[string]string{}
	for _, key := range keys {
		fp := keystore.Fingerprint(key.Secret)
		why := failed[key.ID]
		if why == "" {
			why = p.Plans.KeyProblem(fp)
		}
		c := routing.Candidate{Source: routing.Budget, ID: key.ID, Tool: q.Tool, Budget: key.Budget,
			Runway: runway["budget:"+key.Budget]}
		labels[key.ID] = key.Name()
		if why == "" && p.Limiter != nil {
			st := p.Limiter.Status(fp, now).WithBalance(q.AssumeBudgetLeft[key.Budget])
			why = st.Problem(key.Provider, q.App)
			if st.Credit == nil && st.Blocked {
				why = fmt.Sprintf("%s API budget is used up (resets %s)", st.Name, plan.When(st.To, now))
			}
			if st.ID != key.Budget {
				why = "the key changed budgets, retry the request"
			}
			if st.Credit != nil {
				c.Source = routing.Credit
			}
			c.USD = st.SpendableUSD()
			if c.USD != nil && st.LimitUSD != nil && *st.LimitUSD > 0 {
				c.Remaining = number(100 * (*c.USD) / *st.LimitUSD)
			}
			labels[key.ID] = st.Name + " API budget"
			if st.Credit != nil {
				labels[key.ID] = st.Name
				if !strings.Contains(strings.ToLower(st.Name), "credit") {
					labels[key.ID] += " API credit"
				}
			}
		}
		if why != "" {
			if !slices.Contains(reasons, why) {
				reasons = append(reasons, why)
			}
			continue
		}
		funding = append(funding, c)
		ready[c.Source] = true
	}

	if len(keys) == 0 {
		reasons = append(reasons, "no API key is set up")
	}
	return fundingOptions{funding, ready, labels, strings.Join(reasons, " and ")}
}

func (out Selection) Refusal(ask bool) string {
	msg := "No eligible payment source"
	if out.Spent != "" {
		msg = out.Spent
	}
	if out.Why != "" {
		msg += ", " + out.Why
	}
	msg += "."
	if out.Other != nil {
		msg += " " + out.Other.Name + " still has included usage."
		if ask {
			msg += " To continue this conversation there, exit and press s."
		} else {
			msg += " To use it, run this again with --account " + out.Other.ID + "."
		}
	}
	return msg
}
