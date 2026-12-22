// Package pricing turns token usage into dollars.
//
// Prices come from a vendored, filtered snapshot of LiteLLM's
// model_prices_and_context_window.json, pinned to a specific release commit
// (data/litellm.json, refreshed only by `cap pricing update`), plus hand-maintained
// overrides (data/overrides.json) for models the pinned snapshot predates. Nothing
// is fetched at runtime; the JSON is only ever parsed as data.
package pricing

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/sshh12/coding-agent-proxies/internal/usage"
)

//go:embed data/litellm.json
var snapshotJSON []byte

//go:embed data/overrides.json
var overridesJSON []byte

// Meta describes where a price table came from.
type Meta struct {
	Source         string `json:"source"`
	Tag            string `json:"tag,omitempty"`
	Commit         string `json:"commit,omitempty"`
	URL            string `json:"url,omitempty"`
	UpstreamSHA256 string `json:"upstream_sha256,omitempty"`
	FetchedAt      string `json:"fetched_at,omitempty"`
	Note           string `json:"note,omitempty"`
}

type file struct {
	Meta   Meta                      `json:"_meta"`
	Models map[string]map[string]any `json:"models"`
}

// Entry is one model's parsed rates (USD per token unless noted).
type Entry struct {
	Name       string
	Provider   string
	Source     string // "litellm" or "override"
	Rates      map[string]float64
	Mult       map[string]float64 // provider_specific_entry multipliers, e.g. {"fast":2,"us":1.1}
	PerSearch  float64            // USD per web search request
	thresholds []int64            // long-context thresholds in k tokens, descending
}

type Table struct {
	Meta      Meta // the LiteLLM snapshot in use
	Overrides Meta
	Base      string                       // "embedded" (vendored in the binary) or "auto-update" (data/pricing)
	Warnings  []string                     // e.g. a runtime snapshot that failed validation and was ignored
	models    map[string]map[string]*Entry // provider -> lower(model) -> entry
}

// Bounds reject obviously corrupted data: nothing costs more than $1000 per 1M tokens.
const maxPerToken = 1e-3

var thresholdRe = regexp.MustCompile(`^input_cost_per_token_above_(\d+)k_tokens$`)

func parseEntry(name string, raw map[string]any, source string) (*Entry, error) {
	prov, _ := raw["litellm_provider"].(string)
	if prov != "anthropic" && prov != "openai" {
		return nil, fmt.Errorf("%s: unsupported provider %q", name, prov)
	}
	e := &Entry{Name: name, Provider: prov, Source: source, Rates: map[string]float64{}, Mult: map[string]float64{}}
	for k, v := range raw {
		switch {
		case k == "provider_specific_entry":
			m, _ := v.(map[string]any)
			for mk, mv := range m {
				f, ok := mv.(float64)
				if !ok || f < 1 || f > 10 {
					return nil, fmt.Errorf("%s: multiplier %s=%v out of bounds", name, mk, mv)
				}
				e.Mult[mk] = f
			}
		case k == "search_context_cost_per_query":
			var f float64
			switch sv := v.(type) {
			case float64:
				f = sv
			case map[string]any:
				f, _ = sv["search_context_size_medium"].(float64)
			}
			if f < 0 || f > 1 {
				return nil, fmt.Errorf("%s: search cost %v out of bounds", name, f)
			}
			e.PerSearch = f
		case strings.Contains(k, "cost_per_token") || strings.HasSuffix(k, "_token_cost") || strings.Contains(k, "_token_cost_"):
			f, ok := v.(float64)
			if !ok || f < 0 || f > maxPerToken || math.IsNaN(f) {
				return nil, fmt.Errorf("%s: %s=%v out of bounds", name, k, v)
			}
			e.Rates[k] = f
			if m := thresholdRe.FindStringSubmatch(k); m != nil {
				n, _ := strconv.ParseInt(m[1], 10, 64)
				e.thresholds = append(e.thresholds, n)
			}
		}
	}
	if _, ok := e.Rates["input_cost_per_token"]; !ok {
		return nil, fmt.Errorf("%s: missing input_cost_per_token", name)
	}
	if _, ok := e.Rates["output_cost_per_token"]; !ok {
		return nil, fmt.Errorf("%s: missing output_cost_per_token", name)
	}
	sort.Slice(e.thresholds, func(i, j int) bool { return e.thresholds[i] > e.thresholds[j] })
	return e, nil
}

func (t *Table) add(f file, source string) error {
	for name, raw := range f.Models {
		if strings.HasPrefix(name, "_") {
			continue
		}
		e, err := parseEntry(name, raw, source)
		if err != nil {
			return err
		}
		if t.models[e.Provider] == nil {
			t.models[e.Provider] = map[string]*Entry{}
		}
		t.models[e.Provider][strings.ToLower(name)] = e
	}
	return nil
}

// LoadOptions names the optional files layered over the embedded data.
type LoadOptions struct {
	// RuntimeSnapshot is the auto-updated LiteLLM snapshot (data/pricing/litellm.json).
	// It replaces the embedded snapshot only if it is a strictly newer release and
	// passes full validation.
	RuntimeSnapshot string
	// RuntimeOverrides is a hand-edited overrides file (data/pricing-overrides.json).
	RuntimeOverrides string
}

// Load builds the table: newest valid LiteLLM snapshot, then the embedded
// overrides, then the runtime overrides. Missing optional files are fine.
func Load(o LoadOptions) (*Table, error) {
	return load(snapshotJSON, overridesJSON, o.RuntimeSnapshot, o.RuntimeOverrides)
}

func snapshotTag(b []byte) string {
	var f struct {
		Meta Meta `json:"_meta"`
	}
	_ = json.Unmarshal(b, &f)
	return f.Meta.Tag
}

func load(snapshot, overrides []byte, runtimeSnapshot, runtimeOverrides string) (*Table, error) {
	t := &Table{models: map[string]map[string]*Entry{}, Base: "embedded"}
	if runtimeSnapshot != "" {
		b, err := os.ReadFile(runtimeSnapshot)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			t.Warnings = append(t.Warnings, "runtime pricing snapshot unreadable: "+err.Error())
		case Newer(snapshotTag(b), snapshotTag(snapshot)):
			if _, verr := load(b, []byte(`{"models":{}}`), "", ""); verr != nil {
				t.Warnings = append(t.Warnings, "ignoring invalid runtime pricing snapshot: "+verr.Error())
			} else {
				snapshot, t.Base = b, "auto-update"
			}
		}
	}
	var snap file
	if err := json.Unmarshal(snapshot, &snap); err != nil {
		return nil, fmt.Errorf("pricing snapshot: %w", err)
	}
	t.Meta = snap.Meta
	if err := t.add(snap, "litellm"); err != nil {
		return nil, fmt.Errorf("pricing snapshot: %w", err)
	}
	var ov file
	if err := json.Unmarshal(overrides, &ov); err != nil {
		return nil, fmt.Errorf("pricing overrides: %w", err)
	}
	t.Overrides = ov.Meta
	if err := t.add(ov, "override"); err != nil {
		return nil, fmt.Errorf("pricing overrides: %w", err)
	}
	if runtimeOverrides != "" {
		b, err := os.ReadFile(runtimeOverrides)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return nil, err
		default:
			var rf file
			if err := json.Unmarshal(b, &rf); err != nil {
				return nil, fmt.Errorf("%s: %w", runtimeOverrides, err)
			}
			if err := t.add(rf, "local-override"); err != nil {
				return nil, fmt.Errorf("%s: %w", runtimeOverrides, err)
			}
		}
	}
	return t, nil
}

func (t *Table) Count() int {
	n := 0
	for _, m := range t.models {
		n += len(m)
	}
	return n
}

var dateSuffix = regexp.MustCompile(`-(\d{4}-\d{2}-\d{2}|\d{8})$`)

// Lookup finds the entry for a model as reported by the provider, tolerating
// dated snapshot names (gpt-5.4-2026-03-05, claude-haiku-4-5-20251001).
func (t *Table) Lookup(provider, model string) *Entry {
	m := t.models[provider]
	if m == nil || model == "" {
		return nil
	}
	name := strings.ToLower(strings.TrimSpace(model))
	name = strings.TrimPrefix(name, provider+"/")
	for _, cand := range []string{name, dateSuffix.ReplaceAllString(name, ""), strings.TrimSuffix(name, "-latest")} {
		if e := m[cand]; e != nil {
			return e
		}
	}
	return nil
}

// nearest finds the model whose name is most like a new one's: claude-opus-5-5 for
// claude-opus-5-6. Between equals the dearer one is chosen, so that spending on a model
// without a price can't slip past a budget.
func (t *Table) nearest(provider, model string) (*Entry, string) {
	model = strings.ToLower(model)
	var best *Entry
	var name string
	var score [2]int
	for cand, e := range t.models[provider] {
		n := min(len(cand), len(model))
		pre, suf := 0, 0
		for pre < n && cand[pre] == model[pre] {
			pre++
		}
		for suf < n-pre && cand[len(cand)-1-suf] == model[len(model)-1-suf] {
			suf++
		}
		s, price := [2]int{pre + suf, pre}, e.Rates["output_cost_per_token"]
		switch c := slices.Compare(s[:], score[:]); {
		case best == nil, c > 0:
		case c == 0 && price > best.Rates["output_cost_per_token"]:
		case c == 0 && price == best.Rates["output_cost_per_token"] && cand < name:
		default:
			continue
		}
		best, name, score = e, cand, s
	}
	return best, name
}

// Result is the priced outcome for one request. Without OK the price is a guess.
type Result struct {
	USD   float64
	OK    bool
	Entry string
	Note  string
}

func tierSuffix(provider, tier string) string {
	if provider != "openai" {
		return ""
	}
	switch strings.ToLower(tier) {
	case "priority", "fast": // OpenAI renamed Priority to Fast in Jul 2026
		return "_priority"
	case "flex":
		return "_flex"
	case "ultrafast":
		return "_ultrafast"
	}
	return ""
}

// Cost prices one request. Long-context tiers apply to the whole request once
// total input crosses the threshold, matching both providers' published rules.
func (t *Table) Cost(provider string, u usage.Usage) Result {
	e := t.Lookup(provider, u.Model)
	known := e != nil
	var notes []string
	if !known {
		like := ""
		if e, like = t.nearest(provider, u.Model); e == nil {
			return Result{Note: fmt.Sprintf("no price for %s/%s", provider, u.Model)}
		}
		notes = append(notes, "no price yet, estimated as "+like)
	}
	above := ""
	for _, th := range e.thresholds {
		if u.TotalInput() > th*1000 {
			above = fmt.Sprintf("_above_%dk_tokens", th)
			break
		}
	}
	tier := tierSuffix(provider, u.ServiceTier)
	tierMissing := false
	rate := func(base string) (float64, bool) {
		cands := []string{base + above + tier, base + tier, base + above, base}
		for i, k := range cands {
			if v, ok := e.Rates[k]; ok {
				if tier != "" && i >= 2 {
					tierMissing = true
				}
				return v, true
			}
		}
		return 0, false
	}
	in, _ := rate("input_cost_per_token")
	out, _ := rate("output_cost_per_token")
	cr, ok := rate("cache_read_input_token_cost")
	if !ok {
		cr = in
	}
	cw5, ok := rate("cache_creation_input_token_cost")
	if !ok {
		cw5 = in
		if provider == "anthropic" {
			cw5 = in * 1.25
		}
	}
	var cw1h float64
	if provider == "anthropic" {
		if cw1h, ok = rate("cache_creation_input_token_cost_above_1hr"); !ok {
			cw1h = in * 2
		}
	} else if cw1h, ok = rate("cache_creation_input_token_cost_above_12hr"); !ok {
		cw1h = cw5
	}
	if tierMissing {
		notes = append(notes, "no "+strings.TrimPrefix(tier, "_")+" rate; used standard")
	}
	mult := 1.0
	if provider == "anthropic" {
		if strings.EqualFold(u.Speed, "fast") {
			if m, ok := e.Mult["fast"]; ok {
				mult *= m
			} else {
				notes = append(notes, "fast mode multiplier unknown")
			}
		}
		if strings.EqualFold(u.InferenceGeo, "us") {
			if m, ok := e.Mult["us"]; ok {
				mult *= m
			}
		}
	}
	tokens := in*float64(u.InputTokens) +
		cr*float64(u.CacheReadTokens) +
		cw5*float64(u.CacheWrite5mTokens) +
		cw1h*float64(u.CacheWrite1hTokens) +
		out*float64(u.OutputTokens)
	usd := tokens*mult + e.PerSearch*float64(u.WebSearchRequests)
	if above != "" {
		notes = append(notes, "long-context rate"+strings.ReplaceAll(above, "_", " "))
	}
	return Result{USD: usd, OK: known, Entry: e.Name, Note: strings.Join(notes, "; ")}
}

// PerMillion summarises an entry's headline rates for display.
type PerMillion struct {
	Model      string             `json:"model"`
	Provider   string             `json:"provider"`
	Source     string             `json:"source"`
	Input      float64            `json:"input"`
	Output     float64            `json:"output"`
	CacheRead  float64            `json:"cache_read"`
	CacheWrite float64            `json:"cache_write"`
	Mult       map[string]float64 `json:"multipliers,omitempty"`
}

// PerMillion reports the effective standard-tier rates (including the same
// fallbacks Cost uses when a rate is absent), rounded for display.
func (e *Entry) PerMillion() PerMillion {
	in := e.Rates["input_cost_per_token"]
	cr, ok := e.Rates["cache_read_input_token_cost"]
	if !ok {
		cr = in
	}
	cw, ok := e.Rates["cache_creation_input_token_cost"]
	if !ok {
		cw = in
		if e.Provider == "anthropic" {
			cw = in * 1.25
		}
	}
	r := func(v float64) float64 { return math.Round(v*1e6*1e6) / 1e6 }
	return PerMillion{
		Model: e.Name, Provider: e.Provider, Source: e.Source,
		Input: r(in), Output: r(e.Rates["output_cost_per_token"]), CacheRead: r(cr), CacheWrite: r(cw),
		Mult: e.Mult,
	}
}
