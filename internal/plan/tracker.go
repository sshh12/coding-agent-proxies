package plan

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

// Account is everything known about one subscription.
type Account struct {
	Windows map[string]Window `json:"windows"`
	Paid    Paid              `json:"paid"`
	Plan    string            `json:"plan,omitempty"`
	Checked time.Time         `json:"checked"` // newest reading of any kind

	// Usage endpoint state. None of it says anything about whether the account works.
	LastPoll time.Time `json:"last_poll"`
	NextPoll time.Time `json:"next_poll"`
	Fails    int       `json:"fails,omitempty"`
	Problem  string    `json:"-"` // "", signin, idle, apikey, error
	Note     string    `json:"-"`
	SignIn   time.Time `json:"-"` // the login itself ends then
}

type keyBlock struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
	Level  int       `json:"level"`
}

// Event is a change in what pays.
type Event struct {
	TS                            time.Time
	Tool, Model, From, To, Reason string
}

// Last describes the latest request of one tool.
type Last struct {
	TS                        time.Time
	Sub, Model, Source, Label string // Source: plan | api | credits | none
}

// Run is one apx claude or apx codex session.
type Run struct {
	Sub, Model, Session string
	label               string
	Fast                bool
	Seen                time.Time
}

// Tracker holds the state of every subscription. All methods are safe for concurrent use.
type Tracker struct {
	Subs   func() []keystore.Subscription
	Client *http.Client
	Ends   Endpoints
	File   string                         // "" = keep nothing on disk
	Note   func(account string, w Window) // told about every new number, if set

	mu     sync.Mutex
	accts  map[string]*Account
	keys   map[string]*keyBlock // API key fingerprint
	last   map[string]Last      // tool
	events []Event
	runs   map[string]Run
	logins map[string]string // login fingerprint -> account
	dirty  bool
	wake   chan struct{}
	now    func() time.Time
}

// NewTracker loads the state kept in file, if any.
func NewTracker(subs func() []keystore.Subscription, client *http.Client, file string) *Tracker {
	t := &Tracker{
		Subs: subs, Client: client, Ends: DefaultEndpoints, File: file,
		accts: map[string]*Account{}, keys: map[string]*keyBlock{}, last: map[string]Last{},
		runs: map[string]Run{}, logins: map[string]string{}, wake: make(chan struct{}, 1), now: time.Now,
	}
	t.load()
	return t
}

// ---- state on disk ---------------------------------------------------------------------

type diskState struct {
	Accounts map[string]json.RawMessage `json:"accounts"`
	Keys     map[string]*keyBlock       `json:"keys"`
}

func (t *Tracker) load() {
	if t.File == "" {
		return
	}
	b, err := os.ReadFile(t.File)
	if err != nil {
		return
	}
	var d diskState
	if json.Unmarshal(b, &d) != nil {
		log.Printf("plan: %s is unreadable, starting fresh", t.File)
		return
	}
	for id, raw := range d.Accounts { // one bad record must not lose the others
		var a Account
		if json.Unmarshal(raw, &a) == nil {
			if a.Windows == nil {
				a.Windows = map[string]Window{}
			}
			t.accts[id] = &a
		}
	}
	for k, v := range d.Keys {
		if v != nil {
			t.keys[k] = v
		}
	}
}

// Save writes the state if it changed.
func (t *Tracker) Save() {
	t.mu.Lock()
	if !t.dirty || t.File == "" {
		t.mu.Unlock()
		return
	}
	t.dirty = false
	d := map[string]any{"accounts": t.accts, "keys": t.keys}
	b, err := json.MarshalIndent(d, "", " ")
	t.mu.Unlock()
	if err == nil {
		tmp := t.File + ".tmp"
		if err = os.MkdirAll(filepath.Dir(t.File), 0o700); err == nil {
			if err = os.WriteFile(tmp, b, 0o600); err == nil {
				err = os.Rename(tmp, t.File)
			}
		}
	}
	if err != nil {
		log.Printf("plan: save state: %v", err)
	}
}

func (t *Tracker) acct(id string) *Account {
	a := t.accts[id]
	if a == nil {
		a = &Account{Windows: map[string]Window{}}
		t.accts[id] = a
	}
	return a
}

// ---- readings --------------------------------------------------------------------------

// newer orders facts by time. A time in the future comes from a clock that was wrong.
func (t *Tracker) newer(a, b time.Time) bool {
	return a.After(b) && !a.After(t.now().Add(time.Minute))
}

// setPlan notes the plan's name. On another plan, what it includes has to be found out again.
func (a *Account) setPlan(name string) {
	if name == "" || name == a.Plan {
		return
	}
	if a.Plan != "" {
		for k, w := range a.Windows {
			if w.Held {
				delete(a.Windows, k)
			}
		}
	}
	a.Plan = name
}

// Apply merges a reading. Order is by when requests started, not when they finished.
func (t *Tracker) Apply(id string, r Reading) {
	if r.Start.IsZero() || !r.Full && len(r.Windows) == 0 && r.Paid == nil && r.Plan == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dirty = true
	r.Start = r.Start.Round(0) // wall clock only: deadlines must survive sleep and restarts
	a := t.acct(id)
	a.setPlan(r.Plan)
	next := map[string]Window{}
	for k, w := range a.Windows {
		// A full report drops what it doesn't mention.
		if !r.Full || t.newer(w.Seen, r.Start) || w.Held && t.now().Before(w.Reset) && !lists(r, w.Match) {
			next[k] = w
		}
	}
	for _, w := range r.Windows {
		w.Seen = r.Start
		if !r.Full && (w.Rejected || w.Used >= 100) && !w.Reset.IsZero() && !w.Reset.After(t.now()) {
			w.Reset = t.now().Add(time.Minute) // refused just now, so our clock is ahead: ask again soon
		}
		old, had := a.Windows[w.ID]
		if had && t.newer(old.Seen, w.Seen) {
			if r.Full { // keep the newer numbers, take the better name
				old.Label, old.Match = w.Label, w.Match
				next[w.ID] = old
			}
			continue
		}
		if had && !r.Full {
			if w.Reset.IsZero() && old.Reset.After(r.Start) {
				w.Reset = old.Reset
			}
			if old.Label != "" {
				w.Label = old.Label
			}
			if w.Match == "-" {
				w.Match = old.Match
			}
		}
		next[w.ID] = w
	}
	a.Windows = next
	if t.Note != nil {
		for _, w := range r.Windows {
			if n := next[w.ID]; n.Seen.Equal(r.Start) && !w.Guess {
				t.Note(id, n)
			}
		}
	}
	if p := r.Paid; p != nil && !t.newer(a.Paid.Seen, r.Start) {
		if !r.Full { // headers say whether credits work, not how much is left
			q := a.Paid
			q.Known, q.Seen, q.CanPay, q.Reason = true, r.Start, p.CanPay, p.Reason
			if p.Enabled {
				q.Enabled = true
			}
			q.Unlimited = p.Unlimited
			if p.Balance != "" {
				q.Balance = p.Balance
			}
			p = &q
		}
		a.Paid = *p
	}
	if !t.newer(a.Checked, r.Start) {
		a.Checked = r.Start
	}
}

// Refuse records a refusal that no header explains: model (or everything, when model is
// "") is unavailable on the account until reset. A zero reset means "try again soon".
func (t *Tracker) Refuse(id, model, label string, reset, start time.Time) {
	wid, match := "refused", ""
	if model != "" {
		match = strings.ToLower(model)
		wid = "refused:" + match
	}
	t.Apply(id, Reading{Start: start, Windows: []Window{{ID: wid, Label: label, Match: match, Used: 100, Rejected: true, Reset: reset, Severity: "critical"}}})
}

// lists reports whether a usage page has a limit for a model of its own.
func lists(r Reading, model string) bool {
	for _, w := range r.Windows {
		if w.Match != "" && w.Applies(model) {
			return true
		}
	}
	return false
}

// NotIncluded records that a plan doesn't offer a model.
func (t *Tracker) NotIncluded(id, model, label string, start time.Time) {
	match := strings.ToLower(model)
	t.Apply(id, Reading{Start: start, Windows: []Window{{ID: "refused:" + match, Label: label, Match: match, Used: 100,
		Rejected: true, Reset: start.Add(modelHold), Severity: "critical", Held: true}}})
}

// Served records that a model's request went through on included usage, which proves an
// unexplained refusal wrong. It doesn't touch the windows the provider reports itself.
func (t *Tracker) Served(id, model string, start time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.acct(id)
	for k, w := range a.Windows {
		if strings.HasPrefix(k, "refused") && w.Applies(model) && !w.Seen.After(start) {
			delete(a.Windows, k)
			t.dirty = true
		}
	}
}

// NoCredits records that an account's usage credits can't pay any more.
func (t *Tracker) NoCredits(id, reason string, start time.Time) {
	t.Apply(id, Reading{Start: start, Paid: &Paid{Known: true, Reason: reason}})
}

// Whose finds the account a login belongs to. A session names its account, but a CLI
// started inside it inherits the session's address and may be signed in to another one.
// An unknown login counts as the named account: the login file can lag behind a renewal.
func (t *Tracker) Whose(named keystore.Subscription, token string) keystore.Subscription {
	fp := keystore.Fingerprint(token)
	t.mu.Lock()
	id, known := t.logins[fp]
	t.mu.Unlock()
	subs := t.Subs()
	if !known {
		sort.SliceStable(subs, func(i, j int) bool { return subs[i].ID == named.ID && subs[j].ID != named.ID })
		for _, s := range subs {
			if s.Tool != named.Tool {
				continue
			}
			if l, err := ReadLogin(s.Tool, s.Dir); err == nil && l.Token == token {
				id, known = s.ID, true
				break
			}
		}
		if !known {
			return named
		}
		// A new login may be another account, or another plan: read its numbers soon.
		t.mu.Lock()
		t.logins[fp] = id
		t.acct(id).Fails = 0
		t.mu.Unlock()
		t.Hurry(id)
	}
	for _, s := range subs {
		if s.ID == id {
			return s
		}
	}
	return named
}

// ---- usage limits

// Spent describes a used-up plan.
type Spent struct {
	Window string    // "weekly limit", "Fable limit"
	Until  time.Time // when all blocking windows are open again; zero = unknown
}

// spent finds what blocks a model on an account (lock held).
func (t *Tracker) spent(id, model string, now time.Time) *Spent {
	a := t.accts[id]
	if a == nil {
		return nil
	}
	return a.spent(model, now)
}

func (a Account) spent(model string, now time.Time) *Spent {
	var out *Spent
	for _, w := range a.Windows {
		if !w.Applies(model) || !w.Spent(now) {
			continue
		}
		until := w.Reset
		if until.IsZero() {
			until = w.Seen.Add(unknownHold)
		}
		if out == nil || until.After(out.Until) { // usable again when the last one opens
			out = &Spent{Window: limitName(w), Until: until}
		}
	}
	return out
}

func limitName(w Window) string {
	switch {
	case w.ID == "5h":
		return "5-hour limit"
	case w.ID == "7d":
		return "weekly limit"
	case w.Match != "" && w.Match != "-" && !strings.HasPrefix(w.ID, "refused"):
		return title(Family(w.Match)) + " limit"
	}
	return "limit"
}

// Usage summarizes just the windows that apply to this model. No reported
// window is different from a measured zero.
type Usage struct {
	Spent     *Spent
	Remaining *float64
	NearLimit bool
}

func (a Account) Usage(model string, now time.Time) Usage {
	u := Usage{Spent: a.spent(model, now)}
	for _, w := range a.Windows {
		if !w.Applies(model) || strings.HasPrefix(w.ID, "refused") && !w.Spent(now) {
			continue
		}
		used := w.Percent(now)
		if used >= 100 && !w.Spent(now) {
			continue
		} // expired refusal with no reset
		left := max(0, 100-used)
		if u.Remaining == nil || left < *u.Remaining {
			u.Remaining = &left
		}
		limit := nearFullWeekly
		if w.ID == "5h" || strings.HasSuffix(w.ID, ":5h") {
			limit = nearFull
		}
		if a.Paid.CanPay && used >= limit {
			u.NearLimit = true
		}
	}
	return u
}

func (t *Tracker) Spent(id, model string) *Spent {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.spent(id, model, t.now())
}

// When formats a time the way people say it: "3:04 PM", "Tue 3:04 PM", "Jan 2 3:04 PM".
func When(u, now time.Time) string {
	u, now = u.Local(), now.Local()
	switch {
	case u.YearDay() == now.YearDay() && u.Year() == now.Year():
		return u.Format("3:04 PM")
	case u.Sub(now) < 6*24*time.Hour:
		return u.Format("Mon 3:04 PM")
	}
	return u.Format("Jan 2 3:04 PM")
}

// ---- API key health ----------------------------------------------------------------------

var keyLadder = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// BlockKey stops using an API key for a while. hold 0 = a growing pause.
func (t *Tracker) BlockKey(id, reason string, hold time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	b := t.keys[id]
	if b == nil {
		b = &keyBlock{}
		t.keys[id] = b
	}
	if now.Before(b.Until) { // requests already in flight count as one failure
		return
	}
	if hold == 0 {
		hold = keyLadder[min(b.Level, len(keyLadder)-1)]
		b.Level++
	}
	b.Until, b.Reason = now.Add(hold).Round(0), reason
	t.dirty = true
}

// KeyWorked clears a block.
func (t *Tracker) KeyWorked(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.keys[id] != nil {
		delete(t.keys, id)
		t.dirty = true
	}
}

// KeyProblem is the reason an API key is paused, or "".
func (t *Tracker) KeyProblem(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if b := t.keys[id]; b != nil && t.now().Before(b.Until) && b.Until.Before(t.now().Add(2*time.Hour)) {
		return b.Reason
	}
	return ""
}

// ---- what happened -------------------------------------------------------------------------

// Record notes what paid for a request. source is plan, api, credits or none.
func (t *Tracker) Record(sub keystore.Subscription, model, source, label, reason, run, session string, fast bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if reason == "" {
		if sp := t.spent(sub.ID, model, now); sp != nil {
			reason = sub.Name + "'s " + sp.Window + " is used up"
		} else if source == "plan" {
			reason = sub.Name + " has included usage"
		}
	}
	t.last[sub.Tool] = Last{TS: now, Sub: sub.ID, Model: model, Source: source, Label: label}
	if run != "" {
		r := t.runs[run]
		// An initial API payment isn't a switch. Concurrent runs on the
		// same login can deliberately use different funding sources.
		if old := r.label; old != "" && old != label && r.Sub == sub.ID && Family(r.Model) == Family(model) {
			t.events = append([]Event{{TS: now, Tool: sub.Tool, Model: model, From: old, To: label, Reason: reason}}, t.events...)
			if len(t.events) > 20 {
				t.events = t.events[:20]
			}
		}
		r.label = label
		r.Sub, r.Model, r.Seen, r.Fast = sub.ID, model, now, fast
		if session != "" {
			r.Session = session
		}
		t.runs[run] = r
		if len(t.runs) > 300 {
			t.pruneRuns()
		}
	}
}

func (t *Tracker) pruneRuns() {
	ids := make([]string, 0, len(t.runs))
	for id := range t.runs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return t.runs[ids[i]].Seen.Before(t.runs[ids[j]].Seen) })
	for _, id := range ids[:len(ids)/2] {
		delete(t.runs, id)
	}
}

// Run looks up a session by its run id.
func (t *Tracker) Run(id string) (Run, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runs[id]
	return r, ok
}

// View is a copy of the state for display.
type View struct {
	Accounts map[string]Account
	Last     map[string]Last
	Events   []Event
}

// View copies the state. It changes nothing: looking must never affect routing.
func (t *Tracker) View() View {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := View{Accounts: map[string]Account{}, Last: map[string]Last{}, Events: append([]Event(nil), t.events...)}
	for id, a := range t.accts {
		c := *a
		c.Windows = map[string]Window{}
		for k, w := range a.Windows {
			c.Windows[k] = w
		}
		v.Accounts[id] = c
	}
	for k, l := range t.last {
		v.Last[k] = l
	}
	return v
}
