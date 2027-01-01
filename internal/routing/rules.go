package routing

import (
	"fmt"

	"go.starlark.net/starlark"
)

const (
	IncludedSubscriptionUsage = "included_subscription_usage"
	Credit                    = "api_credit"
	Budget                    = "api_budget"
	Extra                     = "usage_credits"
)

// IDs are stable configuration identifiers, never tokens or login paths.
type Subscription struct {
	ID, Name                      string
	Remaining                     *float64
	Unknown, NearLimit, Exhausted bool
	Eligible                      map[string]bool
}

type Payment struct {
	Source, Budget, Key string
	USD, Remaining      *float64
}

type Forecast struct {
	Hours          *float64
	ActiveSessions int
}

type Request struct {
	Tool, Provider, Mode, Project, Model string
	Fast                                 bool
	Forecast                             func(string) Forecast
}

// A record is an opaque, immutable capability. The interpreter can read
// attributes but only the host can create a subscription or payment.
type record struct {
	kind, label string
	fields      starlark.StringDict
	forecast    func() Forecast
}

func (v *record) Type() string          { return v.kind }
func (v *record) String() string        { return v.label }
func (*record) Truth() starlark.Bool    { return starlark.True }
func (v *record) Freeze()               { v.fields.Freeze() }
func (v *record) Hash() (uint32, error) { return starlark.String(v.label).Hash() }
func (v *record) AttrNames() []string {
	names := v.fields.Keys()
	if v.forecast != nil {
		names = append(names, "active_sessions", "runway_hours")
	}
	return names
}
func (v *record) Attr(name string) (starlark.Value, error) {
	if v.forecast != nil {
		switch name {
		case "active_sessions":
			return starlark.MakeInt(v.forecast().ActiveSessions), nil
		case "runway_hours":
			return number(v.forecast().Hours), nil
		}
	}
	return v.fields[name], nil
}

func number(x *float64) starlark.Value {
	if x == nil {
		return starlark.None
	}
	return starlark.Float(*x)
}

type evaluation struct {
	policy  *Policy
	request Request
	thread  *starlark.Thread
	Trace   []string
}

func (p *Policy) Begin(r Request) *evaluation {
	ev := &evaluation{policy: p, request: r, thread: newThread()}
	if p.lines != nil {
		ev.thread.SetLocal("evaluation", ev)
		ev.trace("%s %s  provider=%s project=%q model=%q fast=%t", r.Tool, r.Mode, r.Provider, r.Project, r.Model, r.Fast)
	}
	return ev
}

func (ev *evaluation) trace(format string, args ...any) {
	if ev.policy.lines == nil {
		return
	}
	if len(ev.Trace) < maxTrace {
		ev.Trace = append(ev.Trace, fmt.Sprintf(format, args...))
	} else if len(ev.Trace) == maxTrace {
		ev.Trace = append(ev.Trace, "Trace truncated")
	}
}

func (ev *evaluation) metrics(id string, exhausted bool) func() Forecast {
	return func() Forecast {
		var f Forecast
		if ev.request.Forecast != nil {
			f = ev.request.Forecast(id)
		}
		if exhausted {
			f.Hours = new(float64)
		}
		return f
	}
}

func (ev *evaluation) subscription(s Subscription) *record {
	var used starlark.Value = starlark.None
	if s.Remaining != nil {
		used = starlark.Float(100 - *s.Remaining)
	}
	eligible := starlark.NewBuiltin("eligible", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var source string
		if err := starlark.UnpackArgs("eligible", args, kwargs, "source", &source); err != nil {
			return nil, err
		}
		switch source {
		case IncludedSubscriptionUsage, Credit, Budget, Extra:
			return starlark.Bool(s.Eligible[source]), nil
		default:
			return nil, fmt.Errorf("unknown funding source %q", source)
		}
	})
	return &record{kind: "subscription", label: s.ID, forecast: ev.metrics("sub:"+s.ID, s.Exhausted), fields: starlark.StringDict{
		"id": starlark.String(s.ID), "name": starlark.String(s.Name),
		"remaining": number(s.Remaining), "used": used, "unknown": starlark.Bool(s.Unknown),
		"near_limit": starlark.Bool(s.NearLimit), "exhausted": starlark.Bool(s.Exhausted), "eligible": eligible,
	}}
}

func (ev *evaluation) call(fn *starlark.Function, fields starlark.StringDict) (starlark.Value, error) {
	r := ev.request
	fields["tool"] = starlark.String(r.Tool)
	fields["provider"] = starlark.String(r.Provider)
	fields["mode"] = starlark.String(r.Mode)
	fields["project"] = starlark.String(r.Project)
	fields["model"] = starlark.String(r.Model)
	fields["fast"] = starlark.Bool(r.Fast)
	ctx := &record{kind: "context", label: "ctx", fields: fields}
	ctx.Freeze()
	result, err := starlark.Call(ev.thread, fn, starlark.Tuple{ctx}, nil)
	if err != nil {
		return nil, evalError(err)
	}
	return result, nil
}

func (ev *evaluation) Start(subs []Subscription, last string) (string, error) {
	fields := starlark.StringDict{"subscription_last_here": starlark.None}
	choices := make([]starlark.Value, len(subs))
	for i, s := range subs {
		choices[i] = ev.subscription(s)
		if s.ID == last {
			fields["subscription_last_here"] = choices[i]
		}
	}
	fields["subscriptions"] = starlark.NewList(choices)
	return ev.choose(ev.policy.start, fields, choices, subs)
}

func (ev *evaluation) OfferOnExit(active Subscription, others []Subscription) (string, error) {
	choices := make([]starlark.Value, len(others))
	for i, s := range others {
		choices[i] = ev.subscription(s)
	}
	fields := starlark.StringDict{"subscription": ev.subscription(active), "alternative_subscriptions": starlark.NewList(choices)}
	return ev.choose(ev.policy.offerOnExit, fields, choices, others)
}

func (ev *evaluation) choose(fn *starlark.Function, fields starlark.StringDict, choices []starlark.Value, subs []Subscription) (string, error) {
	v, err := ev.call(fn, fields)
	if err != nil {
		return "", err
	}
	if v == starlark.None {
		if ev.policy.lines != nil {
			ev.trace("%s -> None", fn.Name())
		}
		return "", nil
	}
	for i, c := range choices {
		if v == c {
			if ev.policy.lines != nil {
				ev.trace("%s -> %s", fn.Name(), subs[i].ID)
			}
			return subs[i].ID, nil
		}
	}
	return "", fmt.Errorf("%s must return an offered subscription or None, got %s", fn.Name(), v.Type())
}

// Live returns indices into the host's eligible list. Membership uses object
// identity, so a script cannot invent a key or change the active credential.
func (ev *evaluation) Live(active Subscription, offer *Subscription, choices []Payment) ([]int, error) {
	fields := starlark.StringDict{"subscription": ev.subscription(active), "exit_subscription": starlark.None}
	if offer != nil {
		fields["exit_subscription"] = ev.subscription(*offer)
	}
	var included, credits, budgets, extra []starlark.Value
	index := make(map[*record]int, len(choices))
	for i, c := range choices {
		v := &record{kind: "payment", label: c.Source, fields: starlark.StringDict{"source": starlark.String(c.Source)}}
		if c.Budget != "" {
			v.label = c.Budget + "/" + c.Key
			v.fields["id"] = starlark.String(c.Budget)
			v.fields["key_id"] = starlark.String(c.Key)
			v.fields["usd_left"] = number(c.USD)
			v.fields["remaining"] = number(c.Remaining)
			v.forecast = ev.metrics("budget:"+c.Budget, false)
		}
		index[v] = i
		switch c.Source {
		case IncludedSubscriptionUsage:
			included = append(included, v)
		case Credit:
			credits = append(credits, v)
		case Budget:
			budgets = append(budgets, v)
		case Extra:
			extra = append(extra, v)
		}
	}
	fields[IncludedSubscriptionUsage] = starlark.NewList(included)
	fields["api_credits"] = starlark.NewList(credits)
	fields["api_budgets"] = starlark.NewList(budgets)
	fields["usage_credits"] = starlark.NewList(extra)
	fields["budget"] = starlark.NewBuiltin("budget", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var id string
		if err := starlark.UnpackArgs("budget", args, kwargs, "id", &id); err != nil {
			return nil, err
		}
		for _, v := range budgets {
			if v.(*record).fields["id"] == starlark.String(id) {
				return v, nil
			}
		}
		return starlark.None, nil
	})
	v, err := ev.call(ev.policy.live, fields)
	if err != nil {
		return nil, err
	}
	list, ok := v.(*starlark.List)
	if !ok {
		return nil, fmt.Errorf("live must return a list of eligible payment sources, got %s", v.Type())
	}
	order := make([]int, 0, len(choices))
	for i := 0; i < list.Len(); i++ {
		item, _ := list.Index(i).(*record)
		j, ok := index[item]
		if !ok {
			return nil, fmt.Errorf("live returned an invalid payment source at index %d", i)
		}
		if j >= 0 {
			order = append(order, j)
			index[item] = -1
		}
	}
	if ev.policy.lines != nil {
		for i, j := range order {
			c := choices[j]
			if c.Budget == "" {
				ev.trace("live[%d] -> %s", i, c.Source)
			} else {
				ev.trace("live[%d] -> %s  budget=%s key=%s usd_left=%s", i, c.Source, c.Budget, c.Key, number(c.USD))
			}
		}
		if len(order) == 0 {
			ev.trace("live -> stop")
		}
	}
	return order, nil
}
