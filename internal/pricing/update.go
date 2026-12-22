package pricing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	litellmRepo = "BerriAI/litellm"
	litellmFile = "model_prices_and_context_window.json"
)

// Endpoints are variables so tests can point them at a fake GitHub.
var (
	GitHubAPI = "https://api.github.com"
	RawBase   = "https://raw.githubusercontent.com"
	httpc     = &http.Client{Timeout: 90 * time.Second}
)

var (
	strictTagRe = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)
	anyTagRe    = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[A-Za-z0-9.]+)?$`)
	shaRe       = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Version parses vX.Y.Z (ok=false for anything else, e.g. "placeholder").
func Version(tag string) ([3]int, bool) {
	m := strictTagRe.FindStringSubmatch(tag)
	if m == nil {
		return [3]int{}, false
	}
	var v [3]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

// Newer reports whether tag a is a strictly higher version than b.
func Newer(a, b string) bool {
	va, oka := Version(a)
	vb, okb := Version(b)
	if !oka {
		return false
	}
	if !okb {
		return true
	}
	for i := range va {
		if va[i] != vb[i] {
			return va[i] > vb[i]
		}
	}
	return false
}

func ghJSON(ctx context.Context, path string, v any) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", GitHubAPI+"/"+path, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "coding-agent-proxies-pricing")
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("github %s: %s: %s", path, resp.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(v)
}

// LatestEligible returns the highest-versioned stable release (plain vX.Y.Z tag,
// not draft/prerelease) published at least minAge ago. LiteLLM ships several
// release lines in parallel, so "highest version" — not "most recent" — avoids
// stepping backwards onto an older line's patch release.
func LatestEligible(ctx context.Context, minAge time.Duration) (string, error) {
	var rels []struct {
		Tag        string    `json:"tag_name"`
		Draft      bool      `json:"draft"`
		Prerelease bool      `json:"prerelease"`
		Published  time.Time `json:"published_at"`
	}
	if err := ghJSON(ctx, "repos/"+litellmRepo+"/releases?per_page=100", &rels); err != nil {
		return "", err
	}
	best := ""
	for _, r := range rels {
		if r.Draft || r.Prerelease || time.Since(r.Published) < minAge || !strictTagRe.MatchString(r.Tag) {
			continue
		}
		if best == "" || Newer(r.Tag, best) {
			best = r.Tag
		}
	}
	if best == "" {
		return "", fmt.Errorf("no stable release older than %s", minAge)
	}
	return best, nil
}

// CommitFor resolves a release tag to its exact commit.
func CommitFor(ctx context.Context, tag string) (string, error) {
	if !anyTagRe.MatchString(tag) {
		return "", fmt.Errorf("refusing odd tag name %q", tag)
	}
	var c struct {
		SHA string `json:"sha"`
	}
	if err := ghJSON(ctx, "repos/"+litellmRepo+"/commits/"+tag, &c); err != nil {
		return "", err
	}
	if !shaRe.MatchString(c.SHA) {
		return "", fmt.Errorf("unexpected commit sha %q", c.SHA)
	}
	return c.SHA, nil
}

// Snapshot is a validated, filtered price file pinned to one commit.
type Snapshot struct {
	Meta     Meta                      `json:"_meta"`
	Models   map[string]map[string]any `json:"models"`
	Rejected []string                  `json:"-"`
}

func (s *Snapshot) JSON() []byte {
	b, _ := json.MarshalIndent(s, "", " ")
	return append(b, '\n')
}

// FetchCommit downloads the price file at an exact commit, validates and filters it.
// If wantSHA256 is set the download must match it byte for byte.
func FetchCommit(ctx context.Context, tag, commit, wantSHA256 string) (*Snapshot, error) {
	if !shaRe.MatchString(commit) {
		return nil, fmt.Errorf("refusing non-commit ref %q", commit)
	}
	url := fmt.Sprintf("%s/%s/%s/%s", RawBase, litellmRepo, commit, litellmFile)
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	if wantSHA256 != "" && digest != wantSHA256 {
		return nil, fmt.Errorf("sha256 mismatch for %s: got %s want %s", commit, digest, wantSHA256)
	}
	var loose map[string]json.RawMessage
	if err := json.Unmarshal(body, &loose); err != nil {
		return nil, fmt.Errorf("parse upstream: %w", err)
	}
	upstream := map[string]map[string]any{}
	for k, v := range loose {
		var m map[string]any
		if json.Unmarshal(v, &m) == nil {
			upstream[k] = m
		}
	}
	models, rejected := Filter(upstream)
	snap := &Snapshot{
		Meta: Meta{
			Source: "LiteLLM model_prices_and_context_window.json (filtered to anthropic+openai, cost fields only)",
			Tag:    tag, Commit: commit, URL: url, UpstreamSHA256: digest,
			FetchedAt: time.Now().UTC().Format(time.RFC3339),
		},
		Models: models, Rejected: rejected,
	}
	if _, err := load(snap.JSON(), []byte(`{"models":{}}`), "", ""); err != nil {
		return nil, fmt.Errorf("validate snapshot: %w", err)
	}
	return snap, nil
}

// keepField limits the vendored snapshot to what pricing actually reads.
func keepField(k string) bool {
	return k == "litellm_provider" || k == "mode" || k == "provider_specific_entry" ||
		k == "search_context_cost_per_query" || strings.Contains(k, "cost_per_token") ||
		strings.HasSuffix(k, "_token_cost") || strings.Contains(k, "_token_cost_")
}

// Filter reduces an upstream LiteLLM document to validated anthropic/openai text
// models. Entries that fail validation are dropped and reported, never trusted.
func Filter(upstream map[string]map[string]any) (map[string]map[string]any, []string) {
	out := map[string]map[string]any{}
	var rejected []string
	for name, raw := range upstream {
		if name == "sample_spec" || strings.ContainsAny(name, "/:") {
			continue
		}
		prov, _ := raw["litellm_provider"].(string)
		mode, _ := raw["mode"].(string)
		if (prov != "anthropic" && prov != "openai") || (mode != "chat" && mode != "responses" && mode != "") {
			continue
		}
		slim := map[string]any{}
		for k, v := range raw {
			if keepField(k) {
				slim[k] = v
			}
		}
		if _, err := parseEntry(name, slim, "litellm"); err != nil {
			rejected = append(rejected, err.Error())
			continue
		}
		out[name] = slim
	}
	sort.Strings(rejected)
	return out, rejected
}

// Change is one model's headline-price difference between two tables.
type Change struct {
	Key   string  `json:"key"` // provider/model
	Field string  `json:"field"`
	Old   float64 `json:"old_per_mtok"`
	New   float64 `json:"new_per_mtok"`
}

var headline = []string{"input_cost_per_token", "output_cost_per_token", "cache_read_input_token_cost", "cache_creation_input_token_cost"}

// Diff compares the LiteLLM-sourced entries of two tables (overrides excluded).
func Diff(oldT, newT *Table) (changed []Change, added, removed []string) {
	for prov, models := range newT.models {
		for name, e := range models {
			o := oldT.models[prov][name]
			if o == nil || o.Source != "litellm" {
				if e.Source == "litellm" && (o == nil || o.Source != "litellm") {
					added = append(added, prov+"/"+e.Name)
				}
				continue
			}
			for _, k := range headline {
				if o.Rates[k] != e.Rates[k] {
					changed = append(changed, Change{Key: prov + "/" + e.Name, Field: k, Old: o.Rates[k] * 1e6, New: e.Rates[k] * 1e6})
				}
			}
		}
	}
	for prov, models := range oldT.models {
		for name, e := range models {
			if e.Source == "litellm" && newT.models[prov][name] == nil {
				removed = append(removed, prov+"/"+e.Name)
			}
		}
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].Key+changed[i].Field < changed[j].Key+changed[j].Field })
	sort.Strings(added)
	sort.Strings(removed)
	return
}

// UpdateOptions controls the manual `cap pricing update` (rewrites the vendored snapshot).
type UpdateOptions struct {
	Tag    string
	MinAge time.Duration
	OutDir string
	DryRun bool
}

// Update fetches a pinned release and rewrites the vendored (embedded) snapshot.
func Update(ctx context.Context, opt UpdateOptions, w io.Writer) error {
	tag := opt.Tag
	var err error
	if tag == "" {
		if tag, err = LatestEligible(ctx, opt.MinAge); err != nil {
			return err
		}
	}
	commit, err := CommitFor(ctx, tag)
	if err != nil {
		return err
	}
	snap, err := FetchCommit(ctx, tag, commit, "")
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "LiteLLM %s @ %s\n%s\n", tag, commit, snap.Meta.URL)
	for _, r := range snap.Rejected {
		fmt.Fprintf(w, "  rejected: %s\n", r)
	}
	newT, _ := load(snap.JSON(), []byte(`{"models":{}}`), "", "")
	oldT, _ := load(snapshotJSON, []byte(`{"models":{}}`), "", "")
	changed, added, removed := Diff(oldT, newT)
	for _, c := range changed {
		fmt.Fprintf(w, "  ~ %s %s: $%.4g -> $%.4g /1M\n", c.Key, c.Field, c.Old, c.New)
	}
	for _, a := range added {
		fmt.Fprintf(w, "  + %s\n", a)
	}
	for _, r := range removed {
		fmt.Fprintf(w, "  - %s\n", r)
	}
	fmt.Fprintf(w, "%d models · %d price changes · %d added · %d removed (sha256 %s)\n", len(snap.Models), len(changed), len(added), len(removed), snap.Meta.UpstreamSHA256)
	if opt.DryRun {
		fmt.Fprintln(w, "dry run: nothing written")
		return nil
	}
	path := filepath.Join(opt.OutDir, "litellm.json")
	if err := os.WriteFile(path, snap.JSON(), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(w, "wrote %s — rebuild (scripts/install.ps1) and commit\n", path)
	return nil
}
