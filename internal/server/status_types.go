package server

import "time"

// The status document is the one thing the widget and the dashboard's Accounts tab
// draw. It is display-ready: every percentage, label, severity and note is decided
// here, so the two views can't disagree and the widget holds no logic about plans.
//
// GET /api/status. widget/testdata/status.json is a complete example.
type statusDoc struct {
	Schema   int             `json:"schema"` // 1
	Now      time.Time       `json:"now"`
	Version  string          `json:"version"`
	Started  time.Time       `json:"started"`
	Routes   []statusRoute   `json:"routes"`   // one per tool that has a subscription
	Accounts []statusAccount `json:"accounts"` // in card order
	Events   []statusEvent   `json:"events"`   // newest first, at most 20
	Routing  statusRouting   `json:"routing"`
}

// statusRoute says what one auto command is doing.
type statusRoute struct {
	Tool        string     `json:"tool"`         // claude | codex
	Command     string     `json:"command"`      // claude-auto | codex-auto
	Current     string     `json:"current"`      // account id new sessions start on
	CurrentName string     `json:"current_name"` // its short name
	Source      string     `json:"source"`       // what paid for the latest request: plan | api | credits | none (refused) | idle (no recent request)
	SourceName  string     `json:"source_name"`  // e.g. "Work", "Side project" (an API budget), "Work usage credits"
	Model       string     `json:"model"`        // latest request's model
	LastUsed    *time.Time `json:"last_used"`    // null when it never ran
	Note        string     `json:"note"`         // one line worth reading, e.g. "Work is used up until Tue 12:00 AM. Home has room."
}

type statusAccount struct {
	ID        string      `json:"id"`
	Kind      string      `json:"kind"` // plan | budget
	Tool      string      `json:"tool"` // claude | codex | "" (a budget can serve both)
	Name      string      `json:"name"`
	Short     string      `json:"short"`
	Command   string      `json:"command"` // shown as a chip
	Plan      string      `json:"plan"`    // "Max 20x", "API budget"; "" when it adds nothing
	Current   bool        `json:"current"` // new auto sessions start here
	Status    string      `json:"status"`  // ok | stale (old numbers, shown greyed) | signin (needs a login) | error | blocked (budget reached)
	Note      string      `json:"note"`    // "" or one line
	CheckedAt *time.Time  `json:"checked_at"`
	Percent   *float64    `json:"percent"`  // headline for the tray ring and tooltip; null = unknown
	Severity  string      `json:"severity"` // of the headline: normal | warning | critical
	Rows      []statusRow `json:"rows"`
}

type statusRow struct {
	Type     string          `json:"type"` // bar | text
	ID       string          `json:"id"`
	Label    string          `json:"label"`
	Percent  *float64        `json:"percent"`   // 0..100, clamped; null = no bar fill, show Value muted
	Value    string          `json:"value"`     // right-hand text: "61%", "not reported", "off"
	Severity string          `json:"severity"`  // normal | warning | critical
	ResetsAt *time.Time      `json:"resets_at"` // the view counts down to this
	Detail   string          `json:"detail"`    // second line, left: "$12.50 of $50.00"
	Segments []statusSegment `json:"segments"`  // when set, the bar is stacked and Detail is followed by a legend
}

type statusSegment struct {
	Name  string  `json:"name"`  // Claude | Codex | Other
	Value string  `json:"value"` // "$312.40"
	Share float64 `json:"share"` // percent of the whole bar
}

type statusEvent struct {
	TS     time.Time `json:"ts"`
	Tool   string    `json:"tool"`
	Model  string    `json:"model"`
	From   string    `json:"from"` // display names
	To     string    `json:"to"`
	Reason string    `json:"reason"`
}

type statusRouting struct {
	NoAPICredits   bool `json:"no_api_credits"`
	NoUsageCredits bool `json:"no_usage_credits"`
}
