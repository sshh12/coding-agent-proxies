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
	Sub, Other  *keystore.Subscription
	OtherUsed   float64
	Spent, Why  string
	Trace       []string
	PolicyError error
	Payments    []Payment
	Skipped     []string
}

// paymentStep is one way to pay for a request.
type paymentStep int

const (
	stepSubscription paymentStep = iota // the session's own login, on included usage
	stepKey                             // apx's API key
	stepCredits                         // the session's own login, on paid usage credits
)

type Payment struct {
	Step  paymentStep
	Key   *keystore.Key
	Label string
}

type Session struct {
	Tool, Account, SubscriptionLastHere, Project, Model string
	App, Fast, LoginFailed, DeferOverage                bool
	Mode                                                string
	AssumeExhausted                                     bool                // preview only, after the start decision
	AssumeBudgetLeft                                    map[string]*float64 // preview only, by budget ID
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
// offer_on_exit functions see more than one login. The latter can only make an offer.
func (p *Proxy) Select(ctx context.Context, d *keystore.Data, q Session, failed map[string]string) Selection {
	now := time.Now()
	view := p.Plans.View()
	var out Selection
	if q.Mode == "" {
		q.Mode = "interactive"
	}
	var forecasts map[string]routing.Forecast
	request := routing.Request{Tool: q.Tool, Provider: string(keystore.ProviderOf(q.Tool)), Project: q.Project, Model: q.Model, Mode: q.Mode, Fast: q.Fast}
	if p.Forecasts != nil {
		request.Forecast = func(id string) routing.Forecast {
			if forecasts == nil {
				forecasts = p.Forecasts(ctx, d, q, now)
			}
			return forecasts[id]
		}
	}
	ev := d.Policy.Begin(request)
	fail := func(err error) Selection {
		return Selection{Why: "Routing policy: " + err.Error(), PolicyError: err, Trace: ev.Trace}
	}
	var funding fundingOptions
	if !q.freeReview() {
		funding = p.funding(d, q, failed, now)
	}
	out.Why = funding.why
	var subscriptions []routing.Subscription
	spent := map[string]*plan.Spent{}
	for _, sub := range d.Subs(q.Tool) {
		if q.Account == "" && !signedIn(sub, now) {
			continue
		}
		a := view.Accounts[sub.ID]
		u := a.Usage(q.Model, now)
		if q.freeReview() {
			u = plan.Usage{Remaining: number(100)}
		}
		if u.Spent != nil {
			spent[sub.ID] = u.Spent
			u.Remaining = number(0)
		}
		subscriptions = append(subscriptions, routing.Subscription{
			ID: sub.ID, Name: sub.Name, Remaining: u.Remaining, Exhausted: u.Spent != nil,
			Unknown: u.Remaining == nil, NearLimit: u.NearLimit,
			Eligible: map[string]bool{
				routing.IncludedSubscriptionUsage: !q.Fast && u.Spent == nil && u.Remaining != nil,
				routing.Credit:                    funding.ready[routing.Credit], routing.Budget: funding.ready[routing.Budget],
				routing.Extra: (u.Spent != nil || q.Fast) && a.Paid.Enabled && a.Paid.CanPay,
			},
		})
	}
	id := q.Account
	if id == "" {
		var err error
		id, err = ev.Start(subscriptions, q.SubscriptionLastHere)
		if err != nil {
			return fail(err)
		}
		if id == "" {
			return Selection{Why: "No subscription selected by start. Check your sign-ins or use --account.", Trace: ev.Trace}
		}
	}
	var own routing.Subscription
	var others []routing.Subscription
	for _, s := range subscriptions {
		if s.ID == id {
			own = s
		} else if !q.freeReview() && s.Eligible[routing.IncludedSubscriptionUsage] {
			others = append(others, s)
		}
	}
	sub := d.Sub(own.ID)
	if sub == nil {
		return Selection{Why: "No such account for " + q.Tool}
	}
	out.Sub = sub
	if q.AssumeExhausted && !q.freeReview() {
		paid := view.Accounts[id].Paid
		own.Exhausted, own.Unknown, own.NearLimit = true, false, paid.CanPay
		own.Remaining = number(0)
		own.Eligible[routing.IncludedSubscriptionUsage], own.Eligible[routing.Extra] = false, paid.Enabled && paid.CanPay
		out.Spent = "Simulating the end of included usage on " + sub.Name
	} else if sp := spent[id]; sp != nil {
		out.Spent = fmt.Sprintf("%s's %s is used up until %s", sub.Name, sp.Window, plan.When(sp.Until, now))
	}
	if q.DeferOverage || q.LoginFailed {
		own.Eligible[routing.Extra] = false
	}
	if q.LoginFailed {
		own.Eligible[routing.IncludedSubscriptionUsage] = false
	}
	var offer *routing.Subscription
	// Only check a second credential on disk if the script actually offers it.
	// Retry without stale logins, never substituting one into a live request.
	if !q.Fast && !q.freeReview() {
		for {
			selected, err := ev.OfferOnExit(own, others)
			if err != nil {
				return fail(err)
			}
			if selected == "" {
				break
			}
			i := slices.IndexFunc(others, func(s routing.Subscription) bool { return s.ID == selected })
			other := d.Sub(selected)
			if q.Account != "" && !signedIn(*other, now) {
				others = slices.Delete(others, i, i+1)
				continue
			}
			offer = &others[i]
			out.Other, out.OtherUsed = other, 100-*offer.Remaining
			break
		}
	}
	var choices []routing.Payment
	if !q.LoginFailed && !own.Exhausted && !q.Fast {
		// Unknown readings can still be tried on the session's own login.
		choices = append(choices, routing.Payment{Source: routing.IncludedSubscriptionUsage})
	} else if own.Eligible[routing.Extra] {
		choices = append(choices, routing.Payment{Source: routing.Extra})
	}
	choices = append(choices, funding.candidates...)
	order, err := ev.Live(own, offer, choices)
	if err != nil {
		return fail(err)
	}
	out.Trace = ev.Trace
	for i, c := range choices {
		if !slices.Contains(order, i) {
			label := c.Source
			if c.Key != "" {
				label = funding.labels[c.Key]
			}
			out.Skipped = append(out.Skipped, label+" excluded by live rules")
		}
	}
	for _, i := range order {
		c := choices[i]
		switch c.Source {
		case routing.IncludedSubscriptionUsage:
			out.Payments = append(out.Payments, Payment{Step: stepSubscription, Label: "included usage"})
		case routing.Extra:
			out.Payments = append(out.Payments, Payment{Step: stepCredits, Label: "paid usage credits"})
		default:
			out.Payments = append(out.Payments, Payment{Step: stepKey, Key: d.Key(c.Key), Label: funding.labels[c.Key]})
		}
	}
	if len(out.Payments) == 0 {
		if out.Why == "" {
			out.Why = "no payment source selected by live"
		}
		if q.Fast {
			out.Why = "fast mode requires API funding or enabled usage credits, " + out.Why
		}
	}
	return out
}

type fundingOptions struct {
	candidates []routing.Payment
	ready      map[string]bool
	labels     map[string]string
	why        string
}

// funding applies provider, key and budget constraints before any rules run.
// The eligibility checks and the actual fallback list use this same set.
func (p *Proxy) funding(d *keystore.Data, q Session, failed map[string]string, now time.Time) fundingOptions {
	var funding []routing.Payment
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
		c := routing.Payment{Source: routing.Budget, Key: key.ID, Budget: key.Budget}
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
