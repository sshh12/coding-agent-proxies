// Package keystore holds the real provider API keys, the monthly budgets they draw on,
// and the local tokens that clients present to the proxy.
//
// Everything lives in a single JSON file (secrets/keys.json) that the dashboard
// edits and that can also be edited by hand; the proxy notices changes on disk.
package keystore

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type Provider string

const (
	Anthropic Provider = "anthropic"
	OpenAI    Provider = "openai"
)

var Providers = []Provider{Anthropic, OpenAI}

func (p Provider) Valid() bool { return p == Anthropic || p == OpenAI }

// Key is one real provider API key.
type Key struct {
	ID        string    `json:"id"`
	Provider  Provider  `json:"provider"`
	Label     string    `json:"label,omitempty"`
	Secret    string    `json:"secret"`
	Budget    string    `json:"budget"`        // the budget its spend counts toward
	Off       bool      `json:"off,omitempty"` // kept, but never used
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Name is the human label, falling back to the ID.
func (k Key) Name() string {
	if k.Label != "" {
		return k.Label
	}
	return k.ID
}

// Budget is a monthly amount for one or more keys together.
type Budget struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	MonthlyUSD *float64 `json:"monthly_usd"` // nil = no limit; 0 = refuse everything
	Credit     *Credit  `json:"credit,omitempty"`
}

// Credit makes a budget follow the API credit that comes with a plan: MonthlyUSD is granted
// each month, on the day the plan renews, and what is left then is lost. It doesn't cover
// interactive Claude Code: requests from there are billed to the balance the account bought.
type Credit struct {
	Expires time.Time `json:"expires"` // of the grant it was set up with; later ones follow monthly
	// What the provider's website said was left, and when. Use by other programs shows up
	// nowhere else.
	LeftUSD *float64  `json:"left_usd,omitempty"`
	LeftAt  time.Time `json:"left_at,omitzero"`
	// The subscription it comes with, and the plan that was on then. Without that plan no
	// new credit comes, and the key would bill the account's own money.
	Account string `json:"account,omitempty"`
	Plan    string `json:"plan,omitempty"`
}

// Period is the grant that is current at a time. renewed counts the grants since Expires.
func (c *Credit) Period(now time.Time) (from, to time.Time, renewed int) {
	for !now.Before(addMonths(c.Expires, renewed)) {
		renewed++
	}
	return addMonths(c.Expires, renewed-1), addMonths(c.Expires, renewed), renewed
}

// addMonths keeps the day of the month, or takes the last one the month has.
func addMonths(t time.Time, n int) time.Time {
	out := t.AddDate(0, n, 0)
	if out.Day() != t.Day() {
		out = out.AddDate(0, 0, -out.Day())
	}
	return out
}

// Client is a caller allowed to have real keys injected (the launchers use "local").
type Client struct {
	Name  string `json:"name"`
	Token string `json:"token"`
}

type Data struct {
	Version       int               `json:"version"`
	Budgets       []Budget          `json:"budgets"` // never empty; the first is the default
	Keys          []Key             `json:"keys"`    // in the order they are used, per provider
	Clients       []Client          `json:"clients"`
	AdminToken    string            `json:"admin_token"`
	Retired       []RetiredKey      `json:"retired_keys,omitempty"`
	Subscriptions []Subscription    `json:"subscriptions,omitempty"` // in order of preference
	Current       map[string]string `json:"current,omitempty"`       // tool -> subscription new sessions use
	Routing       Routing           `json:"routing"`
}

// v1 is what a version 1 file had instead of budgets: named profiles that picked one key
// per provider, folders mapped to them, and one limit across all keys.
type v1 struct {
	DefaultProfile string                       `json:"default_profile"`
	Profiles       map[string]map[string]string `json:"profiles"` // name -> provider -> key id
	Limits         struct {
		MonthlyUSD *float64 `json:"monthly_usd"`
	} `json:"limits"`
}

// upgrade turns the default profile's keys into the keys in use, on one budget with the
// old limit. Every other key is kept but off, so nothing starts being billed by itself.
func (d *Data) upgrade(old v1) {
	d.Version = 2
	d.Budgets = []Budget{{ID: "main", Name: "Main", MonthlyUSD: old.Limits.MonthlyUSD}}
	used := map[string]bool{}
	for _, id := range old.Profiles[old.DefaultProfile] {
		used[id] = true
	}
	for i := range d.Keys {
		d.Keys[i].Off = !used[d.Keys[i].ID]
	}
	sort.SliceStable(d.Keys, func(i, j int) bool { return !d.Keys[i].Off && d.Keys[j].Off })
}

// Tools a subscription can belong to.
const (
	ToolClaude = "claude"
	ToolCodex  = "codex"
)

// ProviderOf is the API provider behind a tool.
func ProviderOf(tool string) Provider {
	if tool == ToolCodex {
		return OpenAI
	}
	return Anthropic
}

// Subscription is one signed-in plan. The local proxy never stores or renews its login: Dir is the
// CLI's own config directory, and the CLI running there owns the login.
type Subscription struct {
	ID      string   `json:"id"`
	Tool    string   `json:"tool"`    // claude | codex
	Name    string   `json:"name"`    // shown on cards, e.g. "Work Claude"
	Aliases []string `json:"aliases"` // names for --account and cap use, including the stable ID
	Dir     string   `json:"dir"`     // CLAUDE_CONFIG_DIR / CODEX_HOME
}

func (s Subscription) HasAlias(name string) bool {
	return slices.ContainsFunc(s.Aliases, func(a string) bool { return strings.EqualFold(a, name) })
}

// SetCurrent chooses the subscription new sessions of a tool start on.
func (d *Data) SetCurrent(tool, id string) error {
	if s := d.Sub(id); s == nil || s.Tool != tool {
		return fmt.Errorf("no %s account called %q", tool, id)
	}
	next := map[string]string{tool: id}
	for k, v := range d.Current { // copied: callers share the map
		if k != tool {
			next[k] = v
		}
	}
	d.Current = next
	return nil
}

// LoginCommand is the command that opens the CLI on this login.
func (s Subscription) LoginCommand() string { return s.Tool + "-auto --account " + s.ID }

// Routing tunes claude-auto and codex-auto. The zero value is the default behaviour:
// plan allowance, then the API budgets, then the plan's paid usage credits.
type Routing struct {
	NoAPICredits   bool `json:"no_api_credits,omitempty"`   // never fall back to an API key
	NoUsageCredits bool `json:"no_usage_credits,omitempty"` // never spend a plan's paid usage credits
}

// Subs lists a tool's subscriptions in order of preference.
func (d *Data) Subs(tool string) []Subscription {
	var out []Subscription
	for _, s := range d.Subscriptions {
		if s.Tool == tool {
			out = append(out, s)
		}
	}
	return out
}

// Sub finds a subscription by id.
func (d *Data) Sub(id string) *Subscription {
	for i := range d.Subscriptions {
		if d.Subscriptions[i].ID == id {
			return &d.Subscriptions[i]
		}
	}
	return nil
}

// CurrentSub is the subscription new sessions of a tool start on: the chosen one, else
// the first in the list.
func (d *Data) CurrentSub(tool string) *Subscription {
	if s := d.Sub(d.Current[tool]); s != nil && s.Tool == tool {
		return s
	}
	for i := range d.Subscriptions {
		if d.Subscriptions[i].Tool == tool {
			return &d.Subscriptions[i]
		}
	}
	return nil
}

// RetiredKey remembers a secret that is no longer configured (replaced or deleted)
// so its usage history stays labelled. The secret itself is not kept.
type RetiredKey struct {
	ID        string    `json:"id"`
	Provider  Provider  `json:"provider"`
	Label     string    `json:"label,omitempty"`
	FP        string    `json:"fp"`
	Hint      string    `json:"hint"`
	Budget    string    `json:"budget,omitempty"` // what it spent this month still counts there
	CreatedAt time.Time `json:"created_at"`
	RetiredAt time.Time `json:"retired_at"`
}

// KeyInfo describes the key behind a fingerprint, active or retired.
type KeyInfo struct {
	ID       string
	Provider Provider
	Label    string
	Hint     string
	Active   bool
}

// Lookup finds the key (active first, then retired) with the given fingerprint.
func (d *Data) Lookup(fp string) (KeyInfo, bool) {
	for _, k := range d.Keys {
		if Fingerprint(k.Secret) == fp {
			return KeyInfo{ID: k.ID, Provider: k.Provider, Label: k.Name(), Hint: Mask(k.Secret), Active: true}, true
		}
	}
	for i := len(d.Retired) - 1; i >= 0; i-- {
		if r := d.Retired[i]; r.FP == fp {
			label := r.Label
			if label == "" {
				label = r.ID
			}
			return KeyInfo{ID: r.ID, Provider: r.Provider, Label: label, Hint: r.Hint}, true
		}
	}
	return KeyInfo{}, false
}

// retireMissing records every secret present in old but gone from d — whether it
// was replaced through the dashboard, deleted, or edited out of keys.json by hand.
func (d *Data) retireMissing(old *Data) {
	live := map[string]bool{}
	for _, k := range d.Keys {
		live[Fingerprint(k.Secret)] = true
	}
	known := map[string]bool{}
	for _, r := range d.Retired {
		known[r.FP] = true
	}
	now := time.Now().UTC()
	for _, k := range old.Keys {
		fp := Fingerprint(k.Secret)
		if fp == "" || live[fp] || known[fp] {
			continue
		}
		d.Retired = append(d.Retired, RetiredKey{ID: k.ID, Provider: k.Provider, Label: k.Name(), FP: fp, Hint: Mask(k.Secret), Budget: k.Budget, CreatedAt: k.CreatedAt, RetiredAt: now})
		known[fp] = true
	}
	// a secret that comes back is active again, not retired
	kept := d.Retired[:0]
	for _, r := range d.Retired {
		if !live[r.FP] {
			kept = append(kept, r)
		}
	}
	d.Retired = kept
}

// Remember adds secrets that were used under the id of a saved key but aren't known: the key
// was replaced by hand while nothing was running. used maps fingerprints to key ids. It
// reports whether anything was added.
func (d *Data) Remember(used map[string]string) bool {
	added := false
	for fp, id := range used {
		if _, known := d.Lookup(fp); known || fp == "" {
			continue
		}
		if k := d.Key(id); k != nil {
			d.Retired = append(d.Retired, RetiredKey{ID: id, Provider: k.Provider, Label: k.Name(), FP: fp, Budget: k.Budget, RetiredAt: time.Now().UTC()})
			added = true
		}
	}
	return added
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Fingerprint is a short, non-reversible identifier for a secret (safe to log).
func Fingerprint(secret string) string {
	if secret == "" {
		return ""
	}
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:4])
}

// Mask shows just enough of a secret to recognise it.
func Mask(secret string) string {
	if len(secret) <= 16 {
		return "••••"
	}
	return secret[:7] + "…" + secret[len(secret)-4:]
}

func randToken(prefix string) string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + hex.EncodeToString(b)
}

func newData() Data {
	return Data{
		Version:    2,
		Budgets:    []Budget{{ID: "main", Name: "Main"}},
		Clients:    []Client{{Name: "local", Token: randToken("cap_")}},
		AdminToken: randToken("capadm_"),
	}
}

// normalize fills in missing structure; it reports whether anything was added.
func (d *Data) normalize() bool {
	changed := false
	if d.Version != 2 {
		d.Version, changed = 2, true
	}
	if len(d.Budgets) == 0 {
		d.Budgets, changed = []Budget{{ID: "main", Name: "Main"}}, true
	}
	for i := range d.Budgets {
		if b := &d.Budgets[i]; b.Name == "" {
			b.Name, changed = b.ID, true
		}
	}
	for i := range d.Keys {
		if k := &d.Keys[i]; k.Budget == "" {
			k.Budget, changed = d.Budgets[0].ID, true
		}
	}
	for i := range d.Subscriptions {
		s := &d.Subscriptions[i]
		if !s.HasAlias(s.ID) {
			s.Aliases, changed = append(s.Aliases, s.ID), true
		}
	}
	if len(d.Clients) == 0 {
		d.Clients, changed = []Client{{Name: "local", Token: randToken("cap_")}}, true
	}
	if d.AdminToken == "" {
		d.AdminToken, changed = randToken("capadm_"), true
	}
	return changed
}

// Validate checks referential integrity so a bad edit never takes the proxy down.
func (d *Data) Validate() error {
	budgets := map[string]bool{}
	for _, b := range d.Budgets {
		switch {
		case !idRe.MatchString(b.ID):
			return fmt.Errorf("budget id %q must match %s", b.ID, idRe)
		case budgets[b.ID]:
			return fmt.Errorf("duplicate budget id %q", b.ID)
		case b.MonthlyUSD != nil && !(*b.MonthlyUSD >= 0 && *b.MonthlyUSD <= 1e7):
			return fmt.Errorf("budget %q: the monthly amount must be between 0 and 10,000,000 (got %v)", b.Name, *b.MonthlyUSD)
		case b.Credit != nil && (b.MonthlyUSD == nil || b.Credit.Expires.Year() < 2020 || b.Credit.Expires.Year() > 2100):
			return fmt.Errorf("budget %q: a monthly credit needs its amount and the date it expires", b.Name)
		}
		budgets[b.ID] = true
	}
	ids := map[string]bool{}
	for _, k := range d.Keys {
		if !idRe.MatchString(k.ID) {
			return fmt.Errorf("key id %q must match %s", k.ID, idRe)
		}
		if !k.Provider.Valid() {
			return fmt.Errorf("key %q: unknown provider %q", k.ID, k.Provider)
		}
		if k.Secret == "" || strings.ContainsAny(k.Secret, " \t\r\n\"") {
			return fmt.Errorf("key %q: secret is empty or contains whitespace/quotes", k.ID)
		}
		if ids[k.ID] {
			return fmt.Errorf("duplicate key id %q", k.ID)
		}
		if !budgets[k.Budget] {
			return fmt.Errorf("key %q: no budget called %q", k.ID, k.Budget)
		}
		ids[k.ID] = true
	}
	seen := map[string]bool{}
	for _, c := range d.Clients {
		if len(c.Token) < 16 {
			return fmt.Errorf("client %q token too short", c.Name)
		}
		if seen[c.Token] {
			return fmt.Errorf("duplicate client token")
		}
		seen[c.Token] = true
	}
	if len(d.AdminToken) < 16 {
		return errors.New("admin_token too short")
	}
	subs := map[string]bool{}
	dirs := map[string]string{}
	aliases := map[string]bool{}
	for _, s := range d.Subscriptions {
		switch {
		case !idRe.MatchString(s.ID):
			return fmt.Errorf("subscription id %q must match %s", s.ID, idRe)
		case subs[s.ID]:
			return fmt.Errorf("duplicate subscription id %q", s.ID)
		case s.Tool != ToolClaude && s.Tool != ToolCodex:
			return fmt.Errorf("subscription %q: tool must be claude or codex (got %q)", s.ID, s.Tool)
		case strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.Dir) == "":
			return fmt.Errorf("subscription %q needs a name and a dir", s.ID)
		}
		subs[s.ID] = true
		for _, alias := range s.Aliases {
			key := strings.ToLower(alias)
			if !idRe.MatchString(key) {
				return fmt.Errorf("alias %q must start with a letter or digit and use up to 64 letters, digits, dots, underscores or hyphens", alias)
			}
			if aliases[key] {
				return fmt.Errorf("duplicate account alias %q", alias)
			}
			for _, other := range d.Subscriptions {
				if other.ID != s.ID && (strings.EqualFold(alias, other.ID) || strings.EqualFold(alias, other.Name)) {
					return fmt.Errorf("%q is already used by account %s", alias, other.ID)
				}
			}
			aliases[key] = true
		}
		k := s.Tool + "|" + NormPath(s.Dir)
		if other, dup := dirs[k]; dup {
			return fmt.Errorf("subscriptions %q and %q use the same dir", other, s.ID)
		}
		dirs[k] = s.ID
	}
	return nil
}

func (d *Data) clone() Data {
	b, _ := json.Marshal(d)
	var c Data
	_ = json.Unmarshal(b, &c)
	return c
}

func (d *Data) Key(id string) *Key {
	for i := range d.Keys {
		if d.Keys[i].ID == id {
			return &d.Keys[i]
		}
	}
	return nil
}

// ClientByToken does a constant-time match against every client token.
func (d *Data) ClientByToken(tok string) *Client {
	if tok == "" {
		return nil
	}
	var found *Client
	for i := range d.Clients {
		if subtle.ConstantTimeCompare([]byte(d.Clients[i].Token), []byte(tok)) == 1 {
			found = &d.Clients[i]
		}
	}
	return found
}

// NormPath canonicalises a directory for prefix matching (case-insensitive on Windows).
func NormPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = filepath.ToSlash(filepath.Clean(p))
	if runtime.GOOS == "windows" || (len(p) >= 2 && p[1] == ':') {
		p = strings.ToLower(p)
	}
	return strings.TrimSuffix(p, "/")
}

// KeysFor lists the keys in use for a provider, in order.
func (d *Data) KeysFor(prov Provider) []*Key {
	var out []*Key
	for i := range d.Keys {
		if k := &d.Keys[i]; k.Provider == prov && !k.Off {
			out = append(out, k)
		}
	}
	return out
}

func (d *Data) Budget(id string) *Budget {
	for i := range d.Budgets {
		if d.Budgets[i].ID == id {
			return &d.Budgets[i]
		}
	}
	return nil
}

// BudgetOf is the budget that spend on a secret counts toward, given its fingerprint. A
// secret that was replaced or deleted stays with the budget it had. Spend from before keys
// were remembered counts toward the first.
func (d *Data) BudgetOf(fp string) string {
	for i := range d.Keys {
		if k := &d.Keys[i]; Fingerprint(k.Secret) == fp {
			return k.Budget
		}
	}
	for i := len(d.Retired) - 1; i >= 0; i-- {
		if r := d.Retired[i]; r.FP == fp && r.Budget != "" {
			return r.Budget
		}
	}
	return d.Budgets[0].ID
}

// AddBudget creates a budget and returns its id.
func (d *Data) AddBudget(name string, monthly *float64) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("the budget needs a name")
	}
	taken := map[string]bool{}
	for _, b := range d.Budgets {
		if strings.EqualFold(b.Name, name) {
			return "", fmt.Errorf("there is already a budget called %q", b.Name)
		}
		taken[b.ID] = true
	}
	for _, r := range d.Retired {
		taken[r.Budget] = true
	}
	id := unique(name, "budget", func(id string) bool { return taken[id] })
	d.Budgets = append(d.Budgets, Budget{ID: id, Name: name, MonthlyUSD: monthly})
	return id, nil
}

// UniqueKeyID derives an unused id from a base string. Ids of deleted keys stay taken:
// what those keys spent is still counted under them.
func (d *Data) UniqueKeyID(base string) string {
	return unique(base, "key", func(id string) bool {
		if d.Key(id) != nil {
			return true
		}
		for _, r := range d.Retired {
			if r.ID == id {
				return true
			}
		}
		return false
	})
}

func unique(base, fallback string, taken func(string) bool) string {
	if base = Slug(base); base == "" {
		base = fallback
	}
	id := base
	for n := 2; taken(id); n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	return id
}

var slugRe = regexp.MustCompile(`[^a-z0-9._-]+`)

// Slug turns a name into a valid id.
func Slug(s string) string {
	s = slugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-")
	s = strings.Trim(s, "-._")
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// Store is the file-backed, concurrency-safe keystore.
type Store struct {
	path      string
	mu        sync.RWMutex
	data      Data
	mtime     time.Time
	size      int64
	lastCheck time.Time
	loadErr   error
}

// Open loads the keystore, creating it (with fresh tokens) if it does not exist.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	err := s.load()
	if errors.Is(err, os.ErrNotExist) {
		s.data = newData()
		return s, s.save()
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Path() string { return s.path }

func (s *Store) load() error {
	b, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	st, err := os.Stat(s.path)
	if err != nil {
		return err
	}
	// Read the former short name once, then save only the canonical aliases.
	var file struct {
		Data
		Subscriptions []struct {
			Subscription
			Short string `json:"short"`
		} `json:"subscriptions"`
	}
	if err := json.Unmarshal(b, &file); err != nil {
		return fmt.Errorf("parse %s: %w", s.path, err)
	}
	d := file.Data
	migrated := false
	for _, row := range file.Subscriptions {
		sub := row.Subscription
		if name := strings.TrimSpace(row.Short); name != "" {
			if !strings.EqualFold(name, sub.ID) && !sub.HasAlias(name) {
				sub.Aliases = append(sub.Aliases, name)
			}
			migrated = true
		}
		d.Subscriptions = append(d.Subscriptions, sub)
	}
	var old v1
	upgraded := d.Version < 2 && json.Unmarshal(b, &old) == nil && old.Profiles != nil
	if upgraded {
		d.upgrade(old)
	}
	if d.Version >= 2 && len(d.Budgets) == 0 { // else a typo would remove every limit
		return fmt.Errorf("%s: \"budgets\" is missing", s.path)
	}
	changed := d.normalize() || upgraded || migrated
	if err := d.Validate(); err != nil {
		return fmt.Errorf("%s: %w", s.path, err)
	}
	if upgraded { // the version before can't read the new file
		if err := os.WriteFile(s.path+".v1", b, 0o600); err != nil {
			return err
		}
	}
	s.data, s.mtime, s.size = d, st.ModTime(), st.Size()
	if changed {
		return s.save()
	}
	return nil
}

func (s *Store) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	if st, err := os.Stat(s.path); err == nil {
		s.mtime, s.size = st.ModTime(), st.Size()
	}
	return nil
}

// maybeReload picks up hand edits at most once a second. A broken edit is reported
// via LoadError and the last good config keeps serving.
func (s *Store) maybeReload() {
	s.mu.RLock()
	fresh := time.Since(s.lastCheck) < time.Second
	s.mu.RUnlock()
	if fresh {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reload()
}

// reload reads the file if it changed (lock held).
func (s *Store) reload() {
	s.lastCheck = time.Now()
	st, err := os.Stat(s.path)
	if err != nil || (st.ModTime().Equal(s.mtime) && st.Size() == s.size) {
		return
	}
	old := s.data
	if err := s.load(); err != nil {
		s.data, s.loadErr = old, err
		s.mtime, s.size = st.ModTime(), st.Size() // don't retry the same broken file every second
		return
	}
	s.loadErr = nil
	before := len(s.data.Retired)
	s.data.retireMissing(&old)
	if len(s.data.Retired) != before {
		_ = s.save() // a secret was edited out by hand: remember it as retired
	}
}

// LoadError reports a hand edit that failed validation (nil when healthy).
func (s *Store) LoadError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadErr
}

// Data returns a private copy of the current configuration.
func (s *Store) Data() Data {
	s.maybeReload()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.clone()
}

// Update applies fn to a copy, validates it and persists it atomically.
func (s *Store) Update(fn func(d *Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reload() // another program may have written it a moment ago
	if s.loadErr != nil {
		return fmt.Errorf("nothing was changed, because the keys file has a mistake. Fix it first: %w", s.loadErr)
	}
	d := s.data.clone()
	if err := fn(&d); err != nil {
		return err
	}
	d.retireMissing(&s.data)
	d.normalize()
	if err := d.Validate(); err != nil {
		return err
	}
	old := s.data
	s.data = d
	if err := s.save(); err != nil {
		s.data = old
		return err
	}
	return nil
}

// ParseEnv reads KEY=VALUE lines (quotes and `export` allowed).
func ParseEnv(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out, sc.Err()
}

// envProviders maps well-known variable names to providers.
var envProviders = map[string]Provider{
	"ANTHROPIC_API_KEY": Anthropic,
	"OPENAI_API_KEY":    OpenAI,
}

// ImportEnv adds keys from an env file, skipping secrets already present. They are used
// after the keys that are already there, on the first budget. Returns the ids added.
func (s *Store) ImportEnv(path string) ([]string, error) {
	vars, err := ParseEnv(path)
	if err != nil {
		return nil, err
	}
	var added []string
	err = s.Update(func(d *Data) error {
		names := make([]string, 0, len(vars))
		for k := range vars {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			prov, ok := envProviders[name]
			if !ok || vars[name] == "" {
				continue
			}
			secret := vars[name]
			dup := false
			for _, k := range d.Keys {
				if k.Secret == secret {
					dup = true
				}
			}
			if dup {
				continue
			}
			now := time.Now().UTC()
			id := d.UniqueKeyID(string(prov) + "-default")
			d.Keys = append(d.Keys, Key{ID: id, Provider: prov, Label: string(prov) + " (imported)", Secret: secret, CreatedAt: now, UpdatedAt: now})
			added = append(added, id)
		}
		return nil
	})
	return added, err
}
