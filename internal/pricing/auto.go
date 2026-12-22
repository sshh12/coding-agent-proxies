package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AutoConfig controls background price updates.
type AutoConfig struct {
	Dir      string        // data/pricing: litellm.json, litellm.prev.json, state.json
	Interval time.Duration // how often to check (default 24h)
	MinAge   time.Duration // supply-chain cool-off: only releases at least this old (default 72h)
	MaxRatio float64       // hold for review if any existing price moves more than this factor (default 2)
}

// AutoState is persisted in state.json and shown in the dashboard.
type AutoState struct {
	LastCheck  time.Time      `json:"last_check"`
	LastResult string         `json:"last_result"`
	LastError  string         `json:"last_error,omitempty"`
	Pending    *Pending       `json:"pending,omitempty"`
	Skip       string         `json:"skip,omitempty"` // a release rolled back by hand; not re-applied automatically
	History    []HistoryEntry `json:"history,omitempty"`
}

// Pending is an update that looked anomalous and waits for a human.
type Pending struct {
	Tag     string    `json:"tag"`
	Commit  string    `json:"commit"`
	SHA256  string    `json:"sha256"`
	Reasons []string  `json:"reasons"`
	Changes []Change  `json:"changes,omitempty"`
	Found   time.Time `json:"found"`
}

type HistoryEntry struct {
	At      time.Time `json:"at"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Changed int       `json:"changed"`
	Added   int       `json:"added"`
	Removed int       `json:"removed"`
	How     string    `json:"how"` // auto | accepted | rollback
}

// Human formats a duration for people ("3 days", "24h", "90m").
func Human(d time.Duration) string {
	switch {
	case d >= 48*time.Hour && d%(24*time.Hour) == 0:
		return fmt.Sprintf("%d days", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return d.Round(time.Minute).String()
}

// AutoUpdater keeps the runtime price snapshot current.
type AutoUpdater struct {
	cfg     AutoConfig
	current func() *Table
	reload  func() (*Table, error) // rebuild the table from embedded + runtime files
	apply   func(*Table)           // swap it in (and re-price unpriced rows)

	mu    sync.Mutex
	state AutoState
}

func NewAutoUpdater(cfg AutoConfig, current func() *Table, reload func() (*Table, error), apply func(*Table)) *AutoUpdater {
	if cfg.Interval <= 0 {
		cfg.Interval = 24 * time.Hour
	}
	if cfg.MinAge <= 0 {
		cfg.MinAge = 72 * time.Hour
	}
	if cfg.MaxRatio <= 1 {
		cfg.MaxRatio = 2
	}
	a := &AutoUpdater{cfg: cfg, current: current, reload: reload, apply: apply}
	if b, err := os.ReadFile(a.statePath()); err == nil {
		_ = json.Unmarshal(b, &a.state)
	}
	return a
}

func (a *AutoUpdater) Config() AutoConfig { return a.cfg }
func (a *AutoUpdater) SnapshotPath() string {
	return filepath.Join(a.cfg.Dir, "litellm.json")
}
func (a *AutoUpdater) prevPath() string  { return filepath.Join(a.cfg.Dir, "litellm.prev.json") }
func (a *AutoUpdater) statePath() string { return filepath.Join(a.cfg.Dir, "state.json") }

func (a *AutoUpdater) State() AutoState {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.state
	s.History = append([]HistoryEntry(nil), a.state.History...)
	return s
}

// NextCheck is when the background loop will next look for a release.
func (a *AutoUpdater) NextCheck() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.LastCheck.IsZero() {
		return time.Now()
	}
	return a.state.LastCheck.Add(a.cfg.Interval)
}

func (a *AutoUpdater) saveLocked() {
	if err := os.MkdirAll(a.cfg.Dir, 0o700); err != nil {
		return
	}
	if len(a.state.History) > 50 {
		a.state.History = a.state.History[len(a.state.History)-50:]
	}
	b, _ := json.MarshalIndent(a.state, "", " ")
	_ = os.WriteFile(a.statePath(), b, 0o600)
}

// Run checks on startup if a check is due, then every hour whether one is due.
func (a *AutoUpdater) Run(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if time.Now().After(a.NextCheck()) {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			if st, err := a.Check(cctx); err != nil {
				log.Printf("pricing auto-update: %v", err)
			} else {
				log.Printf("pricing auto-update: %s", st.LastResult)
			}
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Check looks for a newer eligible release and applies it unless it looks anomalous.
func (a *AutoUpdater) Check(ctx context.Context) (AutoState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state.LastCheck, a.state.LastError = time.Now().UTC(), ""
	defer a.saveLocked()
	fail := func(err error) (AutoState, error) {
		a.state.LastError = err.Error()
		a.state.LastResult = "check failed"
		return a.state, err
	}
	cur := a.current()
	tag, err := LatestEligible(ctx, a.cfg.MinAge)
	if err != nil {
		return fail(err)
	}
	if !Newer(tag, cur.Meta.Tag) {
		a.state.LastResult = fmt.Sprintf("up to date: %s in use (newest release past the %s cool-off is %s)", cur.Meta.Tag, Human(a.cfg.MinAge), tag)
		return a.state, nil
	}
	if tag == a.state.Skip {
		a.state.LastResult = fmt.Sprintf("%s was rolled back; waiting for a newer release", tag)
		return a.state, nil
	}
	if a.state.Pending != nil && a.state.Pending.Tag == tag {
		a.state.LastResult = fmt.Sprintf("%s is still held for review", tag)
		return a.state, nil
	}
	commit, err := CommitFor(ctx, tag)
	if err != nil {
		return fail(err)
	}
	snap, err := FetchCommit(ctx, tag, commit, "")
	if err != nil {
		return fail(err)
	}
	newBase, err := load(snap.JSON(), []byte(`{"models":{}}`), "", "")
	if err != nil {
		return fail(err)
	}
	changes, added, removed := Diff(cur, newBase)
	if reasons := a.anomalies(cur, newBase, changes, removed); len(reasons) > 0 {
		a.state.Pending = &Pending{Tag: tag, Commit: commit, SHA256: snap.Meta.UpstreamSHA256, Reasons: reasons, Changes: changes, Found: time.Now().UTC()}
		a.state.LastResult = fmt.Sprintf("%s held for review (%d reason(s)) — accept it in the dashboard or with `cap pricing accept`", tag, len(reasons))
		return a.state, nil
	}
	if err := a.install(snap, cur.Meta.Tag, len(changes), len(added), len(removed), "auto"); err != nil {
		return fail(err)
	}
	a.state.LastResult = fmt.Sprintf("updated %s → %s: %d price change(s), %d new model(s), %d removed", cur.Meta.Tag, tag, len(changes), len(added), len(removed))
	return a.state, nil
}

// anomalies are the reasons an update should wait for a human instead of applying.
func (a *AutoUpdater) anomalies(cur, next *Table, changes []Change, removed []string) []string {
	var reasons []string
	for _, c := range changes {
		if c.Old <= 0 || c.New <= 0 {
			if c.Old != c.New {
				reasons = append(reasons, fmt.Sprintf("%s %s: $%.4g → $%.4g per 1M", c.Key, c.Field, c.Old, c.New))
			}
			continue
		}
		if r := c.New / c.Old; r > a.cfg.MaxRatio || r < 1/a.cfg.MaxRatio || math.IsNaN(r) {
			reasons = append(reasons, fmt.Sprintf("%s %s: $%.4g → $%.4g per 1M (%.2fx)", c.Key, c.Field, c.Old, c.New, r))
		}
	}
	litellmCount := 0
	for _, m := range cur.models {
		for _, e := range m {
			if e.Source == "litellm" {
				litellmCount++
			}
		}
	}
	if litellmCount > 0 && float64(len(removed)) > 0.1*float64(litellmCount) {
		reasons = append(reasons, fmt.Sprintf("%d of %d models would disappear", len(removed), litellmCount))
	}
	return reasons
}

// install writes the snapshot (keeping the previous one for rollback) and swaps it in.
func (a *AutoUpdater) install(snap *Snapshot, from string, changed, added, removed int, how string) error {
	if err := os.MkdirAll(a.cfg.Dir, 0o700); err != nil {
		return err
	}
	path := a.SnapshotPath()
	if _, err := os.Stat(path); err == nil {
		_ = os.Rename(path, a.prevPath())
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, snap.JSON(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	t, err := a.reload()
	if err != nil {
		return err
	}
	if t.Meta.Tag != snap.Meta.Tag {
		return fmt.Errorf("installed %s but the active snapshot is %s (%v)", snap.Meta.Tag, t.Meta.Tag, t.Warnings)
	}
	a.apply(t)
	a.state.Pending, a.state.Skip = nil, ""
	a.state.History = append(a.state.History, HistoryEntry{At: time.Now().UTC(), From: from, To: snap.Meta.Tag, Changed: changed, Added: added, Removed: removed, How: how})
	return nil
}

// Accept applies the held update after re-downloading it and verifying its hash.
func (a *AutoUpdater) Accept(ctx context.Context) (AutoState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer a.saveLocked()
	p := a.state.Pending
	if p == nil {
		return a.state, errors.New("no update is waiting for review")
	}
	snap, err := FetchCommit(ctx, p.Tag, p.Commit, p.SHA256)
	if err != nil {
		return a.state, err
	}
	cur := a.current()
	newBase, _ := load(snap.JSON(), []byte(`{"models":{}}`), "", "")
	changes, added, removed := Diff(cur, newBase)
	if err := a.install(snap, cur.Meta.Tag, len(changes), len(added), len(removed), "accepted"); err != nil {
		return a.state, err
	}
	a.state.LastResult = fmt.Sprintf("accepted %s (reviewed)", snap.Meta.Tag)
	return a.state, nil
}

// Rollback restores the previous runtime snapshot (or the embedded one).
func (a *AutoUpdater) Rollback() (AutoState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer a.saveLocked()
	from := a.current().Meta.Tag
	path := a.SnapshotPath()
	if _, err := os.Stat(a.prevPath()); err == nil {
		if err := os.Rename(a.prevPath(), path); err != nil {
			return a.state, err
		}
	} else if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return a.state, err
	}
	t, err := a.reload()
	if err != nil {
		return a.state, err
	}
	a.apply(t)
	a.state.Skip = from
	a.state.History = append(a.state.History, HistoryEntry{At: time.Now().UTC(), From: from, To: t.Meta.Tag, How: "rollback"})
	a.state.LastResult = fmt.Sprintf("rolled back %s → %s", from, t.Meta.Tag)
	return a.state, nil
}
