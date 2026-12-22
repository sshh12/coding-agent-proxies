package pricing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRelease struct {
	tag        string
	age        time.Duration
	prerelease bool
	body       []byte
}

type fakeGH struct {
	mu   sync.Mutex
	rels []*fakeRelease
}

func shaOf(tag string) string {
	h := sha256.Sum256([]byte(tag))
	return hex.EncodeToString(h[:20])
}

func (g *fakeGH) add(r *fakeRelease) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rels = append(g.rels, r)
}

func (g *fakeGH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case r.URL.Path == "/repos/BerriAI/litellm/releases":
		var out []map[string]any
		for _, rel := range g.rels {
			out = append(out, map[string]any{"tag_name": rel.tag, "draft": false, "prerelease": rel.prerelease, "published_at": time.Now().Add(-rel.age).Format(time.RFC3339)})
		}
		json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(r.URL.Path, "/repos/BerriAI/litellm/commits/"):
		tag := strings.TrimPrefix(r.URL.Path, "/repos/BerriAI/litellm/commits/")
		fmt.Fprintf(w, `{"sha":%q}`, shaOf(tag))
	case strings.HasSuffix(r.URL.Path, "/model_prices_and_context_window.json"):
		for _, rel := range g.rels {
			if strings.Contains(r.URL.Path, shaOf(rel.tag)) {
				w.Write(rel.body)
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

// upstream builds a LiteLLM-shaped document from the vendored snapshot, mutated.
func upstream(t *testing.T, mutate func(m map[string]map[string]any)) []byte {
	t.Helper()
	var f file
	if err := json.Unmarshal(snapshotJSON, &f); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f.Models)
	var models map[string]map[string]any
	json.Unmarshal(b, &models)
	mutate(models)
	doc := map[string]any{"sample_spec": map[string]any{"input_cost_per_token": 0, "litellm_provider": "one of https://docs.litellm.ai/docs/providers"}}
	for k, v := range models {
		doc[k] = v
	}
	out, _ := json.Marshal(doc)
	return out
}

func TestAutoUpdater(t *testing.T) {
	gh := &fakeGH{}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	oldAPI, oldRaw := GitHubAPI, RawBase
	GitHubAPI, RawBase = srv.URL, srv.URL
	defer func() { GitHubAPI, RawBase = oldAPI, oldRaw }()

	dir := t.TempDir()
	opts := LoadOptions{RuntimeSnapshot: filepath.Join(dir, "litellm.json")}
	var cur atomic.Pointer[Table]
	t0, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	embedded := t0.Meta.Tag
	cur.Store(t0)
	applied := 0
	a := NewAutoUpdater(AutoConfig{Dir: dir, MinAge: 72 * time.Hour}, cur.Load,
		func() (*Table, error) { return Load(opts) },
		func(t *Table) { cur.Store(t); applied++ })
	ctx := context.Background()

	// eligible minor update + a too-fresh release + a prerelease
	gh.add(&fakeRelease{tag: "v1.111.0", age: 5 * 24 * time.Hour, body: upstream(t, func(m map[string]map[string]any) {
		m["claude-opus-5-5"]["output_cost_per_token"] = 2.2e-05 // +10%
		m["claude-test-9"] = map[string]any{"litellm_provider": "anthropic", "mode": "chat", "input_cost_per_token": 1e-06, "output_cost_per_token": 5e-06}
	})})
	gh.add(&fakeRelease{tag: "v1.112.0", age: time.Hour, body: upstream(t, func(map[string]map[string]any) {})})
	gh.add(&fakeRelease{tag: "v1.150.0", age: 10 * 24 * time.Hour, prerelease: true, body: upstream(t, func(map[string]map[string]any) {})})

	st, err := a.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := cur.Load(); got.Meta.Tag != "v1.111.0" || got.Base != "auto-update" || got.Lookup("anthropic", "claude-test-9") == nil {
		t.Fatalf("not installed: %+v (%s)", got.Meta, st.LastResult)
	}
	if r := cur.Load().Cost("anthropic", usageOut("claude-opus-5-5", 1_000_000)); !near(r.USD, 22) {
		t.Fatalf("new price not applied: %v", r.USD)
	}
	if len(st.History) != 1 || st.History[0].Changed != 1 || st.History[0].Added != 1 || applied != 1 {
		t.Fatalf("history %+v applied %d", st.History, applied)
	}
	// a fresh Load (e.g. after restart) keeps using the runtime snapshot
	if t2, _ := Load(opts); t2.Meta.Tag != "v1.111.0" {
		t.Fatalf("restart lost update: %s", t2.Meta.Tag)
	}
	if st, _ = a.Check(ctx); !strings.HasPrefix(st.LastResult, "up to date") {
		t.Fatalf("second check: %s", st.LastResult)
	}

	// rollback returns to the embedded table and doesn't re-apply the same release
	if st, err = a.Rollback(); err != nil || cur.Load().Meta.Tag != embedded {
		t.Fatalf("rollback: %v %s", err, cur.Load().Meta.Tag)
	}
	if st, _ = a.Check(ctx); cur.Load().Meta.Tag != embedded || !strings.Contains(st.LastResult, "rolled back") {
		t.Fatalf("re-applied a rolled-back release: %s / %s", cur.Load().Meta.Tag, st.LastResult)
	}

	// an anomalous release is held, not applied
	gh.add(&fakeRelease{tag: "v1.113.0", age: 4 * 24 * time.Hour, body: upstream(t, func(m map[string]map[string]any) {
		m["gpt-6-astra"]["input_cost_per_token"] = 5e-05 // 5x
	})})
	st, _ = a.Check(ctx)
	if st.Pending == nil || st.Pending.Tag != "v1.113.0" || cur.Load().Meta.Tag != embedded || !strings.Contains(strings.Join(st.Pending.Reasons, ";"), "gpt-6-astra") {
		t.Fatalf("anomaly not held: %+v tag=%s", st.Pending, cur.Load().Meta.Tag)
	}
	if st, _ = a.Check(ctx); !strings.Contains(st.LastResult, "held") || cur.Load().Meta.Tag != embedded {
		t.Fatalf("held release applied on re-check: %s", st.LastResult)
	}

	// accepting re-verifies the exact bytes: tampering in between is refused
	gh.mu.Lock()
	good := gh.rels[len(gh.rels)-1].body
	gh.rels[len(gh.rels)-1].body = append([]byte(nil), good[:len(good)-1]...)
	gh.rels[len(gh.rels)-1].body = append(gh.rels[len(gh.rels)-1].body, []byte(" }")...)
	gh.mu.Unlock()
	if _, err := a.Accept(ctx); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("tampered accept: %v", err)
	}
	gh.mu.Lock()
	gh.rels[len(gh.rels)-1].body = good
	gh.mu.Unlock()
	if st, err = a.Accept(ctx); err != nil || cur.Load().Meta.Tag != "v1.113.0" || st.Pending != nil {
		t.Fatalf("accept: %v %s %+v", err, cur.Load().Meta.Tag, st.Pending)
	}
	// state survives a restart of the updater
	b := NewAutoUpdater(AutoConfig{Dir: dir}, cur.Load, func() (*Table, error) { return Load(opts) }, func(*Table) {})
	if s := b.State(); len(s.History) != 3 || s.History[2].How != "accepted" {
		t.Fatalf("persisted history: %+v", s.History)
	}
}

func TestNewerIgnoresGarbageTags(t *testing.T) {
	if !Newer("v1.10.0", "v1.9.9") || Newer("v1.9.9", "v1.10.0") || Newer("v1.10.0", "v1.10.0") || Newer("placeholder", "v1.0.0") || !Newer("v1.0.0", "") {
		t.Fatal("version ordering")
	}
}
