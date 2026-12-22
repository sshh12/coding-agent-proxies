// Package plan tracks what is left of each subscription and decides, for one request,
// what should pay for it.
//
// Facts come from two places: the rate-limit headers on every response that a
// subscription serves, and the usage endpoints the CLIs themselves use. A fact always
// carries the time its request started, and a newer fact is never replaced by an older
// one, so slow responses can't undo what is already known.
//
// Rules worth knowing, most of them learned from bugs in other tools (CLIProxyAPI,
// T3 Code, teamclaude; see NOTICE):
//   - Limits are a list, never fixed fields. A window can be absent, null or new.
//   - A model's own weekly limit (Fable, Astra) blocks that model only.
//   - "Included usage is gone" and "refused" are different: with usage credits on, a
//     used-up plan keeps answering 200 and bills. Only headers and percentages show it.
//   - A stored reset is a hint. A newer reading that shows room always wins, so early
//     resets and plan upgrades take effect at once.
//   - Nothing blocks forever: a limit without a reset time is retried after 15 minutes.
package plan

import (
	"strings"
	"time"
)

const (
	// unknownHold is how long a used-up window without a reset time is believed.
	unknownHold = 15 * time.Minute
	// modelHold is how long to believe that a plan doesn't include a model. The usage page
	// doesn't list such models, so it can't confirm or deny it.
	modelHold = time.Hour
	// maxHint is the longest reset taken from a header that names no window. Anything
	// later is a billing date, not a usage reset.
	maxHint = 7*24*time.Hour + time.Hour
	// nearFull: with usage credits on, the request that crosses 100% is already billed.
	// From here on API keys go first, and the last included bit is used after them. One
	// request is a far smaller part of a weekly limit than of a 5-hour one.
	nearFull       = 98.0
	nearFullWeekly = 99.0
)

// Window is one usage limit.
type Window struct {
	ID       string    `json:"id"`    // "5h", "7d", "model:fable", "bengalfox:7d", …
	Label    string    `json:"label"` // "Weekly, Fable"
	Match    string    `json:"match"` // model name token it applies to; "" = every model, "-" = unknown (display only)
	Used     float64   `json:"used"`  // percent; can exceed 100
	Rejected bool      `json:"rejected"`
	Reset    time.Time `json:"reset"` // zero = not stated
	Severity string    `json:"severity"`
	Seen     time.Time `json:"seen"`           // start of the request that reported it
	Held     bool      `json:"held,omitempty"` // the usage page can't know about it: keep it until Reset
	Guess    bool      `json:"-"`              // the response didn't say which limit it was
}

// Spent reports whether nothing is left in the window right now.
func (w Window) Spent(now time.Time) bool {
	if !w.Rejected && w.Used < 100 {
		return false
	}
	if w.Reset.IsZero() {
		return now.Before(w.Seen.Add(unknownHold))
	}
	return now.Before(w.Reset)
}

// Percent is the usage now: a window past its reset is empty again.
func (w Window) Percent(now time.Time) float64 {
	if !w.Reset.IsZero() && !now.Before(w.Reset) {
		return 0
	}
	if w.Rejected && w.Used < 100 {
		return 100
	}
	return w.Used
}

// Applies reports whether the window limits a model.
func (w Window) Applies(model string) bool {
	switch w.Match {
	case "":
		return true
	case "-":
		return false
	}
	return w.Match == strings.ToLower(model) || hasToken(model, w.Match)
}

// Paid is the state of an account's paid usage credits ("extra usage").
type Paid struct {
	Known     bool      `json:"known"`
	Enabled   bool      `json:"enabled"`
	CanPay    bool      `json:"can_pay"` // enabled, funded and under its own limit
	Reason    string    `json:"reason,omitempty"`
	Used      float64   `json:"used"`
	Limit     float64   `json:"limit"`
	HasLimit  bool      `json:"has_limit"`
	Unlimited bool      `json:"unlimited,omitempty"`
	Currency  string    `json:"currency,omitempty"`
	Balance   string    `json:"balance,omitempty"`
	Seen      time.Time `json:"seen"`
}

// Reading is what one response said about an account.
type Reading struct {
	Start   time.Time // when its request was sent
	Full    bool      // a complete usage report: windows it leaves out no longer exist
	Windows []Window
	Paid    *Paid
	Plan    string
	// Billed: this very response was paid from usage credits.
	Billed bool
}

var genericTokens = map[string]bool{"gpt": true, "claude": true, "codex": true, "model": true, "models": true, "latest": true}

func tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.')
	})
}

func hasToken(model, tok string) bool {
	for _, t := range tokens(model) {
		if t == tok {
			return true
		}
	}
	return false
}

func isWord(t string) bool {
	for _, r := range t {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return t != ""
}

// Family is the name token that identifies a model or a limit: "claude-fable-5-2" and
// "Fable" are both "fable", "GPT-6.3-Astra" is "astra", "gpt-6.3-codex" is "6.3".
func Family(name string) string {
	ts := tokens(name)
	for _, t := range ts {
		if isWord(t) && !genericTokens[t] {
			return t
		}
	}
	for _, t := range ts {
		if !genericTokens[t] {
			return t
		}
	}
	return strings.ToLower(name)
}

func severity(pct float64) string {
	switch {
	case pct >= 90:
		return "critical"
	case pct >= 75:
		return "warning"
	}
	return "normal"
}

func title(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
