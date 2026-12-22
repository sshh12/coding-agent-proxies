package proxy

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/store"
)

// Metrics keeps process-lifetime counters for the Prometheus /metrics endpoint.
// Durable history lives in the database; this is for live scraping.
type Metrics struct {
	mu      sync.Mutex
	started time.Time
	series  map[string]*series
}

type series struct {
	labels   map[string]string
	requests float64
	errors   float64
	cost     float64
	tokens   map[string]float64
}

func NewMetrics() *Metrics {
	return &Metrics{started: time.Now(), series: map[string]*series{}}
}

func (m *Metrics) Observe(r *store.Record) {
	key := r.Model
	if key == "" {
		key = "-"
	}
	keyName := r.KeyLabel
	if !r.Managed {
		keyName = "external"
	}
	labels := map[string]string{"provider": r.Provider, "key": keyName, "model": key, "client": r.Client}
	id := r.Provider + "|" + keyName + "|" + key + "|" + r.Client
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.series[id]
	if s == nil {
		s = &series{labels: labels, tokens: map[string]float64{}}
		m.series[id] = s
	}
	s.requests++
	if r.Status >= 400 || r.Error != "" {
		s.errors++
	}
	s.cost += r.CostUSD
	s.tokens["input"] += float64(r.InputTokens)
	s.tokens["cache_read"] += float64(r.CacheReadTokens)
	s.tokens["cache_write"] += float64(r.CacheWrite5mTokens + r.CacheWrite1hTokens)
	s.tokens["output"] += float64(r.OutputTokens)
}

func promLabels(l map[string]string, extra ...string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf(`%s=%q`, k, l[k]))
	}
	for i := 0; i+1 < len(extra); i += 2 {
		parts = append(parts, fmt.Sprintf(`%s=%q`, extra[i], extra[i+1]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// WritePrometheus renders the text exposition format.
func (m *Metrics) WritePrometheus(w io.Writer, inflight int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.series))
	for id := range m.series {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	fmt.Fprintf(w, "# TYPE cap_up gauge\ncap_up 1\n")
	fmt.Fprintf(w, "# TYPE cap_start_time_seconds gauge\ncap_start_time_seconds %d\n", m.started.Unix())
	fmt.Fprintf(w, "# TYPE cap_inflight_requests gauge\ncap_inflight_requests %d\n", inflight)
	fmt.Fprintf(w, "# TYPE cap_requests_total counter\n")
	for _, id := range ids {
		fmt.Fprintf(w, "cap_requests_total%s %g\n", promLabels(m.series[id].labels), m.series[id].requests)
	}
	fmt.Fprintf(w, "# TYPE cap_request_errors_total counter\n")
	for _, id := range ids {
		fmt.Fprintf(w, "cap_request_errors_total%s %g\n", promLabels(m.series[id].labels), m.series[id].errors)
	}
	fmt.Fprintf(w, "# TYPE cap_cost_usd_total counter\n")
	for _, id := range ids {
		fmt.Fprintf(w, "cap_cost_usd_total%s %.6f\n", promLabels(m.series[id].labels), m.series[id].cost)
	}
	fmt.Fprintf(w, "# TYPE cap_tokens_total counter\n")
	for _, id := range ids {
		s := m.series[id]
		for _, t := range []string{"input", "cache_read", "cache_write", "output"} {
			fmt.Fprintf(w, "cap_tokens_total%s %g\n", promLabels(s.labels, "type", t), s.tokens[t])
		}
	}
}
