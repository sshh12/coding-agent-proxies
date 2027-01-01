// Package routing evaluates an ordered list of preferences over eligible
// logins or payment sources. Rules can narrow eligibility, never grant it.
package routing

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const Default = `start
  login by project, remaining if eligible(included) and not near_limit
  login by project, remaining if eligible(included)
  login by project if unknown
  login by project if eligible(usage_credits)
  login by project

live
  included unless near_limit
  api_credit if tool = claude
  api_budget
  included
  usage_credits unless handoff

handoff
  login by remaining if exhausted and not near_limit
`

const (
	Start   = "start"
	Live    = "live"
	Handoff = "handoff"

	Login    = "login"
	Included = "included"
	Credit   = "api_credit"
	Budget   = "api_budget"
	Extra    = "usage_credits"
)

// Candidate contains no credentials. Nil numbers mean no measurement.
type Candidate struct {
	Source, ID                   string
	Account, Tool, Budget, Model string
	Project                      string // dashboard project label
	LastHere, Unknown, NearLimit bool
	Eligible                     map[string]bool
	Exhausted, Handoff           bool     // facts about the live session
	Remaining, USD, Runway       *float64 // percent, dollars, seconds
	PlanRemaining, PlanRunway    *float64 // pinned login in live and handoff
}

type test func(Candidate) bool
type rule struct {
	source string
	by     []string
	match  test
}

// Policy is immutable after parsing, including across configuration reloads.
type Policy struct {
	stages        map[string][]rule
	needsForecast bool
}

func (p *Policy) NeedsForecast() bool { return p.needsForecast }

// Order returns each candidate once, in first matching rule order. Stable
// ties preserve API key order and the caller's deterministic login order.
func (p *Policy) Order(stage string, candidates []Candidate) []Candidate {
	var result []Candidate
	used := make([]bool, len(candidates))
	for _, r := range p.stages[stage] {
		start := len(result)
		for i, c := range candidates {
			if !used[i] && c.Source == r.source && (r.match == nil || r.match(c)) {
				used[i] = true
				result = append(result, c)
			}
		}
		if len(r.by) > 0 {
			slices.SortStableFunc(result[start:], func(a, b Candidate) int {
				for _, field := range r.by {
					if n := cmp.Compare(b.rank(field), a.rank(field)); n != 0 {
						return n
					}
				}
				return 0
			})
		}
	}
	return result
}

func (c Candidate) rank(field string) float64 {
	if field == "project" {
		if c.LastHere {
			return 1
		}
		return 0
	}
	if v := c.number(field); v != nil {
		return *v
	}
	return -1
}

func (c Candidate) number(field string) *float64 {
	switch field {
	case "plan_remaining":
		return c.PlanRemaining
	case "plan_runway":
		return c.PlanRunway
	case "remaining":
		return c.Remaining
	case "usd_left":
		return c.USD
	case "runway":
		return c.Runway
	}
	return nil
}

const MaxSize = 16 << 10

// Keep quoted project names together. A # inside quotes is part of the
// name. Quotes are literal delimiters, with no shell or variable expansion.
func ruleWords(line string) ([]string, error) {
	var words []string
	for {
		line = strings.TrimLeftFunc(line, unicode.IsSpace)
		if line == "" || line[0] == '#' {
			return words, nil
		}
		if line[0] == '"' {
			end := strings.IndexByte(line[1:], '"')
			if end < 0 {
				return nil, fmt.Errorf("missing closing quote")
			}
			words = append(words, line[:end+2])
			line = line[end+2:]
			if next, n := utf8.DecodeRuneInString(line); n > 0 && next != '#' && !unicode.IsSpace(next) {
				return nil, fmt.Errorf("expected a space after the closing quote")
			}
			continue
		}
		i := strings.IndexFunc(line, func(r rune) bool { return unicode.IsSpace(r) || r == '#' || r == '"' })
		if i < 0 {
			return append(words, line), nil
		}
		if line[i] == '"' {
			return nil, fmt.Errorf("expected a space before the opening quote")
		}
		words, line = append(words, line[:i]), line[i:]
	}
}

// Parse accepts one section or rule per line. Comments and whitespace
// survive round trips because the original source is stored separately.
func Parse(text string) (*Policy, error) {
	if len(text) > MaxSize {
		return nil, fmt.Errorf("routing rules exceed %d bytes", MaxSize)
	}
	p := &Policy{stages: map[string][]rule{}}
	stage := ""
	for i, line := range strings.Split(text, "\n") {
		words, err := ruleWords(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		if len(words) == 0 {
			continue
		}
		switch strings.Join(words, " ") {
		case Start, Live, Handoff:
			stage = words[0]
			if _, ok := p.stages[stage]; ok {
				return nil, fmt.Errorf("line %d: duplicate %s section", i+1, stage)
			}
			p.stages[stage] = nil
			continue
		}
		if stage == "" {
			return nil, fmt.Errorf("line %d: expected start, live or handoff", i+1)
		}
		if stage == Handoff && len(words) == 1 && words[0] == "off" && len(p.stages[stage]) == 0 {
			p.stages[stage] = []rule{{source: "off"}}
			continue
		}
		if stage == Handoff && len(p.stages[stage]) > 0 && p.stages[stage][0].source == "off" {
			return nil, fmt.Errorf("line %d: off must be the only handoff rule", i+1)
		}
		r, err := parseRule(stage, words)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		p.needsForecast = p.needsForecast || slices.Contains(r.by, "runway") || slices.Contains(words, "runway") || slices.Contains(words, "plan_runway")
		p.stages[stage] = append(p.stages[stage], r)
	}
	for _, stage := range []string{Start, Live, Handoff} {
		if len(p.stages[stage]) == 0 {
			return nil, fmt.Errorf("missing or empty %s section", stage)
		}
	}
	return p, nil
}

func parseRule(stage string, words []string) (rule, error) {
	r := rule{source: words[0]}
	api := r.source == Credit || r.source == Budget
	if stage == Live {
		if !api && r.source != Included && r.source != Extra {
			return r, fmt.Errorf("live accepts included, api_credit, api_budget or usage_credits")
		}
	} else if r.source != Login {
		return r, fmt.Errorf("%s expects login", stage)
	}
	words = words[1:]
	if len(words) > 0 && words[0] == "by" {
		if stage == Live && !api {
			return r, fmt.Errorf("%s has one candidate, remove by", r.source)
		}
		end := 1
		for end < len(words) && words[end] != "if" && words[end] != "unless" {
			end++
		}
		for _, name := range strings.Split(strings.Join(words[1:end], " "), ",") {
			field := strings.TrimSpace(name)
			if !(field == "project" && stage == Start || field == "usd_left" && api || field == "remaining" || field == "runway") || slices.Contains(r.by, field) {
				return r, fmt.Errorf("invalid sort field %q for %s", field, r.source)
			}
			r.by = append(r.by, field)
		}
		words = words[end:]
	}
	if len(words) == 0 {
		return r, nil
	}
	if words[0] != "if" && words[0] != "unless" {
		return r, fmt.Errorf("expected by, if or unless before %q", words[0])
	}
	unless := words[0] == "unless"
	if unless && slices.Contains(words, "and") {
		return r, fmt.Errorf("unless takes one test. Use if A and not B to combine tests")
	}
	var tests []test
	for {
		words = words[1:]
		end := slices.Index(words, "and")
		if end < 0 {
			end = len(words)
		}
		w := words[:end]
		negate := unless
		if !unless && len(w) > 0 && w[0] == "not" {
			negate, w = true, w[1:]
		}
		if len(w) > 0 && r.source == Extra && (w[0] == "remaining" || w[0] == "runway") {
			return r, fmt.Errorf("usage_credits has no measured %s. Use plan_%s to check included usage", w[0], w[0])
		}
		check, err := condition(stage, api, w)
		if err != nil {
			return r, err
		}
		if negate {
			// Missing measurements fail comparisons in either direction.
			field := w[0]
			numeric := slices.Contains([]string{"remaining", "plan_remaining", "usd_left", "runway", "plan_runway"}, field)
			tests = append(tests, func(c Candidate) bool {
				return (!numeric || c.number(field) != nil) && (field != "project" || c.Project != "") && !check(c)
			})
		} else {
			tests = append(tests, check)
		}
		if end == len(words) {
			break
		}
		words = words[end:]
	}
	r.match = func(c Candidate) bool {
		for _, f := range tests {
			if !f(c) {
				return false
			}
		}
		return true
	}
	return r, nil
}

func condition(stage string, api bool, w []string) (test, error) {
	if len(w) == 1 {
		if name, ok := strings.CutPrefix(w[0], "eligible("); ok && strings.HasSuffix(name, ")") {
			source := strings.TrimSuffix(name, ")")
			if !slices.Contains([]string{Included, Credit, Budget, Extra}, source) {
				return nil, fmt.Errorf("unknown source %q", source)
			}
			return func(c Candidate) bool { return c.Eligible[source] }, nil
		}
		switch w[0] {
		case "unknown":
			if !api {
				return func(c Candidate) bool { return c.Unknown }, nil
			}
		case "near_limit":
			if !api {
				return func(c Candidate) bool { return c.NearLimit }, nil
			}
		case "exhausted":
			if stage != Start {
				return func(c Candidate) bool { return c.Exhausted }, nil
			}
		case "handoff":
			if stage == Live {
				return func(c Candidate) bool { return c.Handoff }, nil
			}
		}
	}
	if len(w) != 3 {
		return nil, fmt.Errorf("invalid %s condition %q", stage, strings.Join(w, " "))
	}
	field, op, value := w[0], w[1], w[2]
	if field == "project" {
		if strings.HasPrefix(value, "\"") {
			value = value[1 : len(value)-1]
		}
		if op != "=" || value == "" || strings.ContainsAny(value, "/\\") {
			return nil, fmt.Errorf("use project = \"name\" with the name from the Usage chart")
		}
		return func(c Candidate) bool { return c.Project == value }, nil
	}
	if strings.HasPrefix(value, "\"") {
		return nil, fmt.Errorf("only project names take quotes")
	}
	if field == "model" || field == "account" || field == "tool" || (field == "budget" || field == "key") && api {
		if op != "=" {
			return nil, fmt.Errorf("use = for %s", field)
		}
		if field == "tool" && value != "claude" && value != "codex" {
			return nil, fmt.Errorf("unknown tool %q", value)
		}
		return func(c Candidate) bool {
			switch field {
			case "model":
				return c.Model == value
			case "account":
				return c.Account == value
			case "key":
				return c.ID == value
			case "tool":
				return c.Tool == value
			default:
				return c.Budget == value
			}
		}, nil
	}
	var n float64
	var err error
	switch {
	case field == "runway" || field == "plan_runway" && stage != Start:
		var d time.Duration
		d, err = time.ParseDuration(value)
		n = d.Seconds()
	case (field == "remaining" || field == "plan_remaining" && stage != Start) && strings.HasSuffix(value, "%"):
		n, err = strconv.ParseFloat(strings.TrimSuffix(value, "%"), 64)
		if n > 100 {
			return nil, fmt.Errorf("remaining cannot exceed 100%%")
		}
	case field == "usd_left" && api:
		n, err = strconv.ParseFloat(value, 64)
	default:
		return nil, fmt.Errorf("invalid comparison %q (try remaining >= 10%% or runway > 2h)", strings.Join(w, " "))
	}
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil, fmt.Errorf("invalid %s value %q", field, value)
	}
	if !slices.Contains([]string{"<", "<=", "=", ">=", ">"}, op) {
		return nil, fmt.Errorf("unknown comparison %q", op)
	}
	return func(c Candidate) bool {
		v := c.number(field)
		if v == nil {
			return false
		}
		switch op {
		case "<":
			return *v < n
		case "<=":
			return *v <= n
		case "=":
			return *v == n
		case ">=":
			return *v >= n
		default:
			return *v > n
		}
	}, nil
}
