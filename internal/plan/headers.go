package plan

import (
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const unified = "anthropic-ratelimit-unified-"

var claudeWindowRe = regexp.MustCompile(`^anthropic-ratelimit-unified-(5h|7d|7d_[a-z0-9_]+)-(status|utilization|reset)$`)

func okStatus(s string) bool { return s == "allowed" || s == "allowed_warning" }

// ClaudeReading reads the rate-limit headers of a response served by a Claude login.
// model is the requested model: the "7d_oi" window names no model, it is simply the
// weekly limit of the model that was asked for. Adapted from CLIProxyAPI (MIT).
func ClaudeReading(h http.Header, model string, start, now time.Time) Reading {
	r := Reading{Start: start}
	byID := map[string]*Window{}
	order := []string{}
	fam := Family(model)
	get := func(name string) *Window {
		id, label, match := name, "", ""
		switch name {
		case "5h":
			label = "5-hour"
		case "7d":
			label = "Weekly, all models"
		default:
			f := strings.TrimPrefix(name, "7d_")
			if f == "oi" {
				f = fam
			}
			id, label, match = "model:"+f, "Weekly, "+title(f), f
		}
		w := byID[id]
		if w == nil {
			w = &Window{ID: id, Label: label, Match: match, Seen: start}
			byID[id] = w
			order = append(order, id)
		}
		return w
	}
	for k, vs := range h {
		m := claudeWindowRe.FindStringSubmatch(strings.ToLower(k))
		if m == nil || len(vs) == 0 {
			continue
		}
		w, v := get(m[1]), strings.TrimSpace(vs[0])
		switch m[2] {
		case "status":
			w.Rejected = v == "rejected"
		case "utilization":
			if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && !math.IsInf(f, 0) && !math.IsNaN(f) {
				w.Used = f * 100
			}
		case "reset":
			w.Reset = parseReset(v)
		}
	}
	val := func(k string) string { return strings.ToLower(strings.TrimSpace(h.Get(unified + k))) }
	status, claim := val("status"), val("representative-claim")
	overage, reason := val("overage-status"), val("overage-disabled-reason")
	inUse := val("overage-in-use") == "true"

	if okStatus(overage) || inUse {
		r.Paid = &Paid{Known: true, Enabled: true, CanPay: true, Seen: start}
	} else if overage == "rejected" {
		r.Paid = &Paid{Known: true, Reason: reason, Seen: start}
	}
	// Served from usage credits: either said outright, or "rejected" yet answered.
	r.Billed = inUse || status == "rejected" && okStatus(overage)

	named := false
	for _, w := range byID {
		named = named || w.Rejected || w.Used >= 100
	}
	if (status == "rejected" || inUse) && !named {
		// Refused (or billed) without saying which window, and none looks used up. When the
		// reason is an overage one it is the model's own limit.
		id := claimWindow(claim)
		if strings.Contains(claim, "overage") || id == "" && (overage == "rejected" || reason != "") {
			id = "7d_oi"
		}
		if id == "" {
			id = "7d"
		}
		w := get(id)
		w.Rejected, w.Guess = true, true
		if w.Reset.IsZero() {
			w.Reset = looseReset(h, claim, now)
		}
		if id == "7d_oi" && r.Billed { // perhaps this plan only offers the model on credits
			w.Held = true
			if w.Reset.IsZero() {
				w.Reset = now.Add(modelHold)
			}
		}
	}
	for _, id := range order {
		w := *byID[id]
		w.Severity = severity(w.Used)
		if w.Rejected {
			w.Severity = "critical"
		}
		r.Windows = append(r.Windows, w)
	}
	return r
}

func claimWindow(claim string) string {
	switch {
	case strings.HasPrefix(claim, "five_hour"):
		return "5h"
	case claim == "seven_day":
		return "7d"
	case strings.HasPrefix(claim, "seven_day_overage"):
		return "7d_oi"
	case strings.HasPrefix(claim, "seven_day_"):
		return "7d_" + strings.TrimPrefix(claim, "seven_day_")
	}
	return ""
}

// looseReset finds a reset for a refusal that names no window. unified-reset is ignored
// when it equals overage-reset: that is the monthly billing date.
func looseReset(h http.Header, claim string, now time.Time) time.Time {
	var best time.Time
	add := func(t time.Time) {
		if t.After(now) && t.Before(now.Add(maxHint)) && t.After(best) {
			best = t
		}
	}
	u, o := h.Get(unified+"reset"), h.Get(unified+"overage-reset")
	if !(strings.Contains(claim, "overage") && u == o) {
		add(parseReset(u))
	}
	if d := RetryAfter(h, now); d > 0 {
		add(now.Add(d))
	}
	return best
}

func parseReset(v string) time.Time {
	v = strings.TrimSpace(v)
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		if f > 0 && f < 1e11 {
			return time.Unix(int64(f), 0)
		}
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	return time.Time{}
}

// RetryAfter reads a Retry-After header (seconds or an HTTP date); 0 = absent.
func RetryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		if f <= 0 || f > 1e8 {
			return 0
		}
		return time.Duration(f * float64(time.Second))
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

var (
	codexWindowRe = regexp.MustCompile(`^x-codex-(?:(.+)-)?(primary|secondary)-(used-percent|window-minutes|reset-at|reset-after-seconds)$`)
	codexNameRe   = regexp.MustCompile(`^x-codex-(.+)-limit-name$`)
)

type codexRaw struct {
	used, minutes float64
	hasUsed       bool
	reset         time.Time
}

// CodexReading reads the x-codex-* headers of a response served by a ChatGPT login.
// "primary" and "secondary" are positions, not lengths, so windows are told apart by
// their duration. Named families are separate limits for one model.
func CodexReading(h http.Header, start, now time.Time) Reading {
	r := Reading{Start: start, Plan: PlanName(h.Get("x-codex-plan-type"))}
	raw := map[string]*codexRaw{} // family|slot
	names := map[string]string{}
	keys := []string{}
	for k, vs := range h {
		k = strings.ToLower(k)
		if len(vs) == 0 {
			continue
		}
		v := strings.TrimSpace(vs[0])
		if m := codexNameRe.FindStringSubmatch(k); m != nil {
			names[m[1]] = v
			continue
		}
		m := codexWindowRe.FindStringSubmatch(k)
		if m == nil {
			continue
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			continue
		}
		id := m[1] + "|" + m[2]
		c := raw[id]
		if c == nil {
			c = &codexRaw{}
			raw[id] = c
			keys = append(keys, id)
		}
		switch m[3] {
		case "used-percent":
			c.used, c.hasUsed = f, true
		case "window-minutes":
			c.minutes = f
		case "reset-at":
			if f > 0 {
				c.reset = time.Unix(int64(f), 0)
			}
		case "reset-after-seconds":
			if c.reset.IsZero() && f > 0 {
				c.reset = now.Add(time.Duration(f) * time.Second)
			}
		}
	}
	for _, id := range keys {
		c := raw[id]
		if !c.hasUsed || c.minutes <= 0 { // 0 minutes means "no such window"
			continue
		}
		fam, _, _ := strings.Cut(id, "|")
		r.Windows = append(r.Windows, codexWindow(fam, names[fam], c.used, c.minutes, c.reset, start))
	}
	if has, un := h.Get("x-codex-credits-has-credits"), h.Get("x-codex-credits-unlimited"); has != "" && un != "" {
		r.Paid = codexPaid(isTrue(has), isTrue(un), false, h.Get("x-codex-credits-balance"), start)
	}
	return r
}

func isTrue(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "true") || s == "1" }

func codexPaid(has, unlimited, limitReached bool, balance string, seen time.Time) *Paid {
	on := has || unlimited
	return &Paid{Known: true, Enabled: on, CanPay: on && !limitReached, Unlimited: unlimited, Balance: balance, Seen: seen}
}

// codexWindow names a window by its length and family. A family whose model can't be
// recognised is shown but never blocks anything.
func codexWindow(family, name string, used, minutes float64, reset, seen time.Time) Window {
	near := func(m float64) bool { return math.Abs(minutes-m) <= m/10 }
	id, label := "", ""
	switch {
	case near(300):
		id, label = "5h", "5-hour"
	case near(10080):
		id, label = "7d", "Weekly"
	case minutes >= 1440:
		d := int(math.Round(minutes / 1440))
		id, label = strconv.Itoa(d)+"d", strconv.Itoa(d)+"-day"
	default:
		hrs := int(math.Max(1, math.Round(minutes/60)))
		id, label = strconv.Itoa(hrs)+"h", strconv.Itoa(hrs)+"-hour"
	}
	w := Window{ID: id, Label: label, Used: used, Reset: reset, Severity: severity(used), Seen: seen}
	family = strings.TrimPrefix(strings.ToLower(family), "codex_")
	if family != "" && family != "codex" {
		w.ID, w.Match = family+":"+id, "-"
		if name != "" {
			w.Match = Family(name)
			w.Label = label + ", " + name
		} else {
			w.Label = label + ", " + strings.ReplaceAll(family, "-", " ")
		}
	}
	return w
}

// PlanName turns a plan id into the name people know.
func PlanName(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	switch id {
	case "":
		return ""
	case "prolite":
		return "Pro 100"
	case "promax":
		return "Pro 500"
	}
	return title(strings.ReplaceAll(id, "_", " "))
}
