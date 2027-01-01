// Package server wires the proxy, the JSON API, the dashboard and /metrics into
// one HTTP server (`cap serve`).
package server

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/buildinfo"
	"github.com/sshh12/coding-agent-proxies/internal/history"
	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/limits"
	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/pricing"
	"github.com/sshh12/coding-agent-proxies/internal/proxy"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

//go:embed web
var webFS embed.FS

const DefaultAddr = "127.0.0.1:8484"

type Config struct {
	Addr              string
	AllowRemote       bool // required to bind a non-loopback address
	AnthropicUpstream string
	OpenAIUpstream    string
	ChatGPTUpstream   string         // where a ChatGPT login's model requests go
	UsageEndpoints    plan.Endpoints // zero value = the real ones
	NoPolling         bool           // tests: never read plan usage in the background
	Calendar          report.Calendar
	PricingAuto       bool          // background price updates (CAP_PRICING_AUTO=0 disables)
	PricingInterval   time.Duration // CAP_PRICING_INTERVAL, default 24h
	PricingMinAge     time.Duration // CAP_PRICING_MIN_AGE, default 72h
}

func envDuration(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(name)); err == nil && d > 0 {
		return d
	}
	return def
}

func ConfigFromEnv() Config {
	addr := os.Getenv("CAP_ADDR")
	if addr == "" {
		addr = DefaultAddr
	}
	return Config{
		Addr:              addr,
		AllowRemote:       os.Getenv("CAP_ALLOW_REMOTE") == "1",
		AnthropicUpstream: os.Getenv("CAP_ANTHROPIC_UPSTREAM"),
		OpenAIUpstream:    os.Getenv("CAP_OPENAI_UPSTREAM"),
		ChatGPTUpstream:   os.Getenv("CAP_CHATGPT_UPSTREAM"),
		UsageEndpoints:    plan.Endpoints{Claude: os.Getenv("CAP_CLAUDE_USAGE_URL"), Codex: os.Getenv("CAP_CODEX_USAGE_URL")},
		Calendar:          report.DefaultCalendar(),
		PricingAuto:       os.Getenv("CAP_PRICING_AUTO") != "0",
		PricingInterval:   envDuration("CAP_PRICING_INTERVAL", 24*time.Hour),
		PricingMinAge:     envDuration("CAP_PRICING_MIN_AGE", 72*time.Hour),
	}
}

type Server struct {
	cfg     Config
	keys    *keystore.Store
	pricing atomic.Pointer[pricing.Table]
	db      *store.DB
	proxy   *proxy.Proxy
	metrics *proxy.Metrics
	updater *pricing.AutoUpdater
	limits  *limits.Tracker
	plans   *plan.Tracker
	history *history.Scanner // nil = switched off
	spend   spendCache
	noted   struct { // the newest weekly limits written down
		sync.Mutex
		last map[string]plan.Window
	}
	viewTok  string // lets the widget read status and choose accounts, nothing else
	started  time.Time
	shutdown chan struct{}
	remote   bool
	index    *template.Template
	widget   *widgetControl

	settingsMu sync.Mutex // one copy of settings at a time
}

// PIDInfo is written to data/cap.pid while serving.
type PIDInfo struct {
	PID     int       `json:"pid"`
	Addr    string    `json:"addr"`
	Version string    `json:"version"`
	Started time.Time `json:"started"`
}

func PIDFile() string { return filepath.Join(paths.DataDir(), "cap.pid") }

// StoppedFile exists while cap is stopped on purpose, so the widget doesn't start it.
func StoppedFile() string { return filepath.Join(paths.DataDir(), "stopped") }

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// New opens state and builds the server (without listening).
func New(cfg Config) (*Server, error) {
	remote := !isLoopbackAddr(cfg.Addr)
	if remote && !cfg.AllowRemote {
		return nil, fmt.Errorf("refusing to bind non-loopback address %s without CAP_ALLOW_REMOTE=1", cfg.Addr)
	}
	ks, err := keystore.Open(paths.KeysFile())
	if err != nil {
		return nil, err
	}
	loadPricing := func() (*pricing.Table, error) {
		return pricing.Load(pricing.LoadOptions{
			RuntimeSnapshot:  filepath.Join(paths.PricingDir(), "litellm.json"),
			RuntimeOverrides: paths.PricingOverridesFile(),
		})
	}
	pt, err := loadPricing()
	if err != nil {
		return nil, err
	}
	for _, w := range pt.Warnings {
		log.Printf("pricing: %s", w)
	}
	db, err := store.Open(paths.DBFile(), false)
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, keys: ks, db: db, metrics: proxy.NewMetrics(), started: time.Now(), shutdown: make(chan struct{}), remote: remote}
	if !remote {
		s.widget = localWidget()
	}
	s.pricing.Store(pt)
	s.limits = limits.New(cfg.Calendar, ks.Data, db.SpendByKey)
	s.plans = plan.NewTracker(
		func() []keystore.Subscription { return ks.Data().Subscriptions },
		func() keystore.Routing { return ks.Data().Routing },
		&http.Client{
			Transport:     proxy.NewTransport(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, // never take a login elsewhere
		}, filepath.Join(paths.DataDir(), "plans.json"))
	if cfg.UsageEndpoints.Claude != "" {
		s.plans.Ends.Claude = cfg.UsageEndpoints.Claude
	}
	if cfg.UsageEndpoints.Codex != "" {
		s.plans.Ends.Codex = cfg.UsageEndpoints.Codex
	}
	s.limits.Plan = func(account string) string { return s.plans.View().Accounts[account].Plan }
	s.plans.Note = s.noteLimit
	if s.viewTok, err = loadViewToken(); err != nil {
		return nil, err
	}
	if !remote && os.Getenv("CAP_HISTORY") != "0" {
		s.history = &history.Scanner{DB: db, Subs: func() []keystore.Subscription { return ks.Data().Subscriptions }, Price: s.priceRecord}
	}
	s.proxy = &proxy.Proxy{
		Keys: ks, Pricing: &s.pricing, DB: db,
		Upstreams:        proxy.DefaultUpstreams(cfg.AnthropicUpstream, cfg.OpenAIUpstream),
		Transport:        proxy.NewTransport(),
		AllowPassthrough: !remote, // a deployed proxy must not be an open relay
		Metrics:          s.metrics,
		Limiter:          s.limits,
		Plans:            s.plans,
		ChatGPT:          proxy.DefaultChatGPT(cfg.ChatGPTUpstream),
	}
	s.updater = pricing.NewAutoUpdater(
		pricing.AutoConfig{Dir: paths.PricingDir(), Interval: cfg.PricingInterval, MinAge: cfg.PricingMinAge},
		s.pricing.Load, loadPricing,
		func(t *pricing.Table) { s.pricing.Store(t); go s.repriceUnpriced() },
	)
	s.index = template.Must(template.ParseFS(webFS, "web/index.html"))
	return s, nil
}

// Serve listens until ctx is cancelled or /admin/shutdown is called, then drains
// in-flight streams (up to 30s) and flushes the database.
func (s *Server) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		s.db.Close()
		return err
	}
	pid := PIDInfo{PID: os.Getpid(), Addr: ln.Addr().String(), Version: buildinfo.String(), Started: s.started}
	if b, err := json.Marshal(pid); err == nil {
		_ = os.WriteFile(PIDFile(), b, 0o600)
	}
	if err := writeWidgetFile(ln.Addr().String(), s.viewTok); err != nil {
		log.Printf("widget: %v", err)
	}
	s.rememberKeys()
	s.limits.Recompute()
	late := time.AfterFunc(40*time.Second, s.recomputeSpend) // a proxy that was just stopped may still be finishing answers
	defer late.Stop()
	go s.repriceUnpriced()
	go s.backfillKeyHints()
	_ = os.Remove(StoppedFile()) // running again
	if !s.cfg.NoPolling {
		pctx, stop := context.WithCancel(ctx)
		defer stop()
		go s.plans.Poll(pctx)
		if s.history != nil {
			go s.history.Run(pctx)
		}
	}
	if s.cfg.PricingAuto {
		go s.updater.Run(ctx)
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	log.Printf("The local proxy %s is running at http://%s (keys: %s)", pid.Version, pid.Addr, s.keys.Path())
	select {
	case <-ctx.Done():
	case <-s.shutdown:
	case err := <-errc:
		s.db.Close()
		return err
	}
	log.Printf("shutting down (%d in flight)", s.proxy.Inflight())
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if srv.Shutdown(sctx) != nil { // still answering: cut off, so what they cost is recorded
		_ = srv.Close()
		for i := 0; i < 50 && s.proxy.Inflight() > 0; i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}
	s.plans.Save()
	_ = s.db.Close()
	if b, err := os.ReadFile(PIDFile()); err == nil {
		var cur PIDInfo
		if json.Unmarshal(b, &cur) == nil && cur.PID == os.Getpid() {
			_ = os.Remove(PIDFile())
		}
	}
	return nil
}

// backfillKeyHints labels rows recorded before the masked-key column existed.
func (s *Server) backfillKeyHints() {
	d := s.keys.Data()
	hints := map[string]string{}
	for _, k := range d.Keys {
		hints[keystore.Fingerprint(k.Secret)] = keystore.Mask(k.Secret)
	}
	for _, r := range d.Retired {
		hints[r.FP] = r.Hint
	}
	if err := s.db.BackfillKeyHints(context.Background(), hints); err != nil {
		log.Printf("backfill key hints: %v", err)
	}
}

// rememberKeys keeps recent spend in the right budget when a key was replaced by hand
// in keys.json while the proxy wasn't running.
func (s *Server) rememberKeys() {
	used, err := s.db.KeyIDs(context.Background(), s.cfg.Calendar.Start(time.Now(), report.Month).AddDate(0, -1, 0)) // a credit can begin last month
	if err != nil {
		log.Printf("keys: %v", err)
		return
	}
	if d := s.keys.Data(); d.Remember(used) {
		if err := s.keys.Update(func(d *keystore.Data) error { d.Remember(used); return nil }); err != nil {
			log.Printf("keys: %v", err)
		}
	}
}

// recomputeSpend re-seeds the limit tracker after costs change in the database.
func (s *Server) recomputeSpend() {
	s.db.Forget()
	for range 5 {
		s.db.Flush(3 * time.Second) // what isn't written yet would be missing from the total
		s.limits.Recompute()
		if s.db.Pending() == 0 {
			return
		}
	}
}

func (s *Server) repriceUnpriced() {
	n, err := s.db.Reprice(context.Background(), true, s.priceRecord)
	if err != nil {
		log.Printf("reprice: %v", err)
	} else if n > 0 {
		log.Printf("repriced %d previously unpriced requests", n)
		s.recomputeSpend()
	}
	if _, err := s.db.RepriceHistory(context.Background(), true, s.priceRecord); err != nil {
		log.Printf("reprice: %v", err)
	}
}

// Handler routes proxy paths to the proxy and everything else to the app.
func (s *Server) Handler() http.Handler {
	app := http.NewServeMux()
	app.HandleFunc("GET /healthz", s.healthz)
	app.HandleFunc("GET /metrics", s.metricsHandler)
	app.HandleFunc("GET /{$}", s.guardUI(s.indexHandler))
	static, _ := fs.Sub(webFS, "web")
	app.Handle("GET /static/", s.guardUI(http.StripPrefix("/static/", http.FileServerFS(static)).ServeHTTP))
	app.HandleFunc("GET /login", s.login)
	s.routesAPI(app)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if proxy.IsProxyPath(r.URL.Path) {
			s.proxy.ServeHTTP(w, r)
			return
		}
		if !s.remote && !loopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden) // DNS-rebinding guard
			return
		}
		app.ServeHTTP(w, r)
	})
}

func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type role int

const (
	roleNone role = iota
	roleView      // the widget: status, refresh, choosing accounts
	roleClient
	roleAdmin
)

func (s *Server) roleOf(r *http.Request) role {
	d := s.keys.Data()
	if v := r.Header.Get("X-Cap-Admin"); v != "" && subtle.ConstantTimeCompare([]byte(v), []byte(d.AdminToken)) == 1 {
		return roleAdmin
	}
	if c, err := r.Cookie("cap_admin"); err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(d.AdminToken)) == 1 {
		// Cookies alone never authorize writes (CSRF); they only gate reads in remote mode.
		if r.Method == http.MethodGet {
			return roleAdmin
		}
	}
	if a := r.Header.Get("Authorization"); s.viewTok != "" && subtle.ConstantTimeCompare([]byte(a), []byte("Bearer "+s.viewTok)) == 1 {
		return roleView
	}
	if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") && d.ClientByToken(strings.TrimPrefix(a, "Bearer ")) != nil {
		return roleClient
	}
	return roleNone
}

func (s *Server) guard(min role, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.roleOf(r) < min {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		h(w, r)
	}
}

// guardUI serves the dashboard on loopback; deployed instances need /login first.
func (s *Server) guardUI(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.remote && s.roleOf(r) < roleAdmin {
			http.Error(w, "login required: /login?token=<admin token>", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("token")
	if subtle.ConstantTimeCompare([]byte(tok), []byte(s.keys.Data().AdminToken)) != 1 {
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "cap_admin", Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, MaxAge: 30 * 86400})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) indexHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	_ = s.index.Execute(w, map[string]any{"AdminToken": s.keys.Data().AdminToken, "Version": buildinfo.String(), "Widget": s.widget != nil})
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"ok": true, "version": buildinfo.String(), "pid": os.Getpid(),
		"started": s.started, "inflight": s.proxy.Inflight(),
	})
}

// metricsHandler is open on loopback (local Prometheus); deployed instances need a token.
func (s *Server) metricsHandler(w http.ResponseWriter, r *http.Request) {
	if s.remote && s.roleOf(r) < roleClient {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	s.metrics.WritePrometheus(w, s.proxy.Inflight())
	budgets := s.limits.Budgets(time.Now())
	fmt.Fprint(w, "# TYPE cap_month_spend_usd gauge\n")
	for _, b := range budgets {
		fmt.Fprintf(w, "cap_month_spend_usd{budget=%q} %.6f\n", b.ID, b.SpentUSD)
	}
	fmt.Fprint(w, "# TYPE cap_month_limit_usd gauge\n")
	for _, b := range budgets {
		if b.LimitUSD != nil {
			fmt.Fprintf(w, "cap_month_limit_usd{budget=%q} %.6f\n", b.ID, *b.LimitUSD)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", " ")
	_ = enc.Encode(v)
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad json: %w", err)
	}
	return nil
}

func errStatus(err error) int {
	var he httpError
	if errors.As(err, &he) {
		return he.status
	}
	return http.StatusBadRequest
}

type httpError struct {
	status int
	msg    string
}

func (e httpError) Error() string { return e.msg }
