package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/buildinfo"
	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/limits"
	"github.com/sshh12/coding-agent-proxies/internal/pricing"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/store"
	"github.com/sshh12/coding-agent-proxies/internal/usage"
)

func (s *Server) routesAPI(m *http.ServeMux) {
	if s.widget != nil {
		m.HandleFunc("GET /api/widget", s.guard(roleAdmin, s.widget.serve))
		m.HandleFunc("POST /api/widget", s.guard(roleAdmin, s.widget.serve))
	}
	// reads: admin (dashboard) or client token (launchers)
	m.HandleFunc("GET /api/overview", s.guard(roleAdmin, s.apiOverview))
	m.HandleFunc("GET /api/series", s.guard(roleAdmin, s.apiSeries))
	m.HandleFunc("GET /api/breakdown", s.guard(roleAdmin, s.apiBreakdown))
	m.HandleFunc("GET /api/requests", s.guard(roleAdmin, s.apiRequests))
	m.HandleFunc("GET /api/pricing", s.guard(roleAdmin, s.apiPricing))
	m.HandleFunc("GET /api/keys", s.guard(roleAdmin, s.apiKeys))
	m.HandleFunc("GET /api/settings", s.guard(roleAdmin, s.apiSettings))
	m.HandleFunc("GET /api/subscriptions", s.guard(roleAdmin, s.apiSubscriptions))
	m.HandleFunc("POST /api/subscriptions/{id}", s.guard(roleAdmin, s.apiEditSubscription))
	m.HandleFunc("GET /api/runs/{id}", s.guard(roleClient, s.apiRun))
	m.HandleFunc("GET /api/limits", s.guard(roleClient, s.apiLimits))
	m.HandleFunc("GET /api/status", s.guard(roleView, s.apiStatus))
	m.HandleFunc("POST /api/refresh", s.guard(roleView, s.apiRefresh))
	m.HandleFunc("GET /api/routing", s.guard(roleAdmin, s.apiRouting))
	m.HandleFunc("POST /api/routing", s.guard(roleAdmin, s.apiRouting))
	m.HandleFunc("POST /api/routing/preview", s.guard(roleAdmin, s.apiAuto))
	m.HandleFunc("GET /api/auto", s.guard(roleClient, s.apiAuto))
	m.HandleFunc("PUT /api/limits", s.guard(roleAdmin, s.apiLimitsPut))
	// writes: admin only (custom header => cross-site requests can't forge them)
	m.HandleFunc("POST /api/keys", s.guard(roleAdmin, s.apiKeyUpsert))
	m.HandleFunc("DELETE /api/keys/{id}", s.guard(roleAdmin, s.apiKeyDelete))
	m.HandleFunc("POST /api/keys/{id}/test", s.guard(roleAdmin, s.apiKeyTestStored))
	m.HandleFunc("POST /api/keys/test", s.guard(roleAdmin, s.apiKeyTestNew))
	m.HandleFunc("POST /api/budgets", s.guard(roleAdmin, s.apiBudgetUpsert))
	m.HandleFunc("DELETE /api/budgets/{id}", s.guard(roleAdmin, s.apiBudgetDelete))
	m.HandleFunc("POST /api/settings", s.guard(roleAdmin, s.apiSettingsCopy))
	m.HandleFunc("POST /api/pricing/reprice", s.guard(roleAdmin, s.apiReprice))
	m.HandleFunc("POST /api/pricing/check", s.guard(roleAdmin, s.apiPricingCheck))
	m.HandleFunc("POST /api/pricing/accept", s.guard(roleAdmin, s.apiPricingAccept))
	m.HandleFunc("POST /api/pricing/rollback", s.guard(roleAdmin, s.apiPricingRollback))
	m.HandleFunc("POST /admin/shutdown", s.guard(roleAdmin, s.apiShutdown))
}

func (s *Server) priceRecord(r *store.Record) {
	u := usage.Usage{
		Found: true, Model: r.Model, InputTokens: r.InputTokens, CacheReadTokens: r.CacheReadTokens,
		CacheWrite5mTokens: r.CacheWrite5mTokens, CacheWrite1hTokens: r.CacheWrite1hTokens,
		OutputTokens: r.OutputTokens, WebSearchRequests: r.WebSearchRequests,
		ServiceTier: r.ServiceTier, Speed: r.Speed, InferenceGeo: r.InferenceGeo,
	}
	res := s.pricing.Load().Cost(r.Provider, u)
	r.SetPrice(res.USD, res.OK, res.Note)
}

// usage loads billable usage with its keys and accounts named (one name per secret).
func (s *Server) usage(ctx context.Context, f store.Filter) ([]store.Record, error) {
	f.History = true
	rows, err := s.db.Rollup(ctx, f)
	if err != nil {
		return nil, err
	}
	d := s.keys.Data()
	report.Name(rows, &d)
	return rows, nil
}

type periodView struct {
	Label   string         `json:"label"`
	From    time.Time      `json:"from"`
	To      time.Time      `json:"to"`
	Total   report.Totals  `json:"total"`
	ByKey   []report.Group `json:"by_key"`
	ByModel []report.Group `json:"by_model"`
}

func (s *Server) apiOverview(w http.ResponseWriter, r *http.Request) {
	ctx, now := r.Context(), time.Now()
	key := r.URL.Query().Get("key")
	out := map[string]any{"now": now, "tz": s.cfg.Calendar.Loc.String(), "fiscal_start_month": int(s.cfg.Calendar.FiscalStart), "version": buildinfo.String()}
	d := s.keys.Data()
	spans, first, last := s.spans(now)
	budgets, windows := s.limits.Budgets(now), s.weekly(&d, now)
	for _, b := range budgets { // a credit or a week can begin before the quarter
		first = earliest(first, b.From)
	}
	for _, w := range windows {
		first = earliest(first, w.from())
	}
	rows, err := s.usage(ctx, store.Filter{From: first, To: last, KeyFP: key})
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	periods := map[string]periodView{}
	for name, sp := range spans {
		in := within(rows, sp.From, sp.To)
		sp.Total, sp.ByKey, sp.ByModel = report.Sum(in), report.Breakdown(in, "key"), report.Breakdown(in, "model")
		periods[name] = sp
	}
	out["periods"] = periods
	all := rows
	if key != "" { // accounts and budgets don't follow the key filter
		if all, err = s.usage(ctx, store.Filter{From: first, To: last}); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
	}
	out["accounts"], out["budgets"], out["limit"] = s.accountViews(&d, all, spans), s.budgetViews(&d, budgets, all, now), budgets[0]
	out["limits"] = s.limitViews(ctx, &d, windows, all, now)
	out["history"] = s.history.State()
	out["keys"] = s.keyOptions(ctx)
	unpriced, _ := s.db.Unpriced(ctx)
	out["unpriced"] = unpriced
	pt := s.pricing.Load()
	out["pricing"] = map[string]any{"snapshot": pt.Meta, "base": pt.Base, "models": pt.Count(), "pending": s.updater.State().Pending, "warnings": pt.Warnings}
	n, first, _ := s.db.Count(ctx)
	written, dropped := s.db.Stats()
	out["store"] = map[string]any{"rows": n, "first": first, "written_since_start": written, "dropped": dropped}
	out["inflight"] = s.proxy.Inflight()
	if err := s.keys.LoadError(); err != nil {
		out["keystore_error"] = err.Error()
	}
	writeJSON(w, 200, out)
}

func (s *Server) apiSeries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, err := report.ParsePeriod(orDefault(q.Get("period"), "day"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	n, _ := strconv.Atoi(q.Get("n"))
	if n <= 0 {
		n = map[report.Period]int{report.Day: 30, report.Week: 12, report.Month: 12, report.Quarter: 8, report.Year: 3}[p]
	}
	n = min(n, 400)
	by := orDefault(q.Get("by"), "model")
	cal := s.cfg.Calendar
	now := time.Now()
	from, to := cal.Range(p, n, now)
	span := q.Get("range")
	switch span {
	case "":
	case "ytd":
		from, to = cal.Start(now, report.Year), cal.Next(cal.Start(now, report.Day), report.Day)
	case "last-year":
		to = cal.Start(now, report.Year)
		from = to.AddDate(-1, 0, 0)
	case "year":
		to = cal.Next(cal.Start(now, report.Day), report.Day)
		from = to.AddDate(-1, 0, 0)
	default:
		writeJSON(w, 400, map[string]string{"error": "unknown date range"})
		return
	}
	rows, err := s.usage(r.Context(), store.Filter{From: from, To: to, ManagedOnly: q.Get("managed") == "1", KeyFP: q.Get("key")})
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{
		"period": p, "by": by, "from": from, "to": to, "range": span,
		"buckets": report.Series(rows, cal, p, by, from, to),
		"groups":  report.Breakdown(rows, by),
	})
}

func (s *Server) apiBreakdown(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, err1 := time.Parse(time.RFC3339, q.Get("from"))
	to, err2 := time.Parse(time.RFC3339, q.Get("to"))
	if err1 != nil || err2 != nil {
		writeJSON(w, 400, map[string]string{"error": "from/to must be RFC3339"})
		return
	}
	rows, err := s.usage(r.Context(), store.Filter{From: from, To: to, ManagedOnly: q.Get("managed") == "1", KeyFP: q.Get("key")})
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := map[string]any{"from": from, "to": to, "total": report.Sum(rows)}
	for _, d := range report.Dimensions {
		out[d] = report.Breakdown(rows, d)
	}
	writeJSON(w, 200, out)
}

func (s *Server) apiRequests(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	rows, err := s.db.Recent(r.Context(), limit, before)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	d := s.keys.Data()
	report.Name(rows, &d)
	for i := range rows {
		rows[i].UsageRaw = ""
	}
	writeJSON(w, 200, map[string]any{"requests": rows})
}

// ---- pricing ------------------------------------------------------------------------

func (s *Server) apiPricing(w http.ResponseWriter, r *http.Request) {
	pt := s.pricing.Load()
	unpriced, _ := s.db.Unpriced(r.Context())
	seen := map[string]bool{}
	var models []pricing.PerMillion
	rows, _ := s.db.Rollup(r.Context(), store.Filter{History: true})
	for _, g := range report.Breakdown(rows, "model") {
		for _, prov := range []string{"anthropic", "openai"} {
			if e := pt.Lookup(prov, g.Name); e != nil && !seen[e.Name] {
				seen[e.Name] = true
				models = append(models, e.PerMillion())
			}
		}
	}
	auto := s.updater.Config()
	writeJSON(w, 200, map[string]any{
		"snapshot": pt.Meta, "overrides": pt.Overrides, "count": pt.Count(), "models_seen": models, "unpriced": unpriced,
		"free_auto_reviews": slices.ContainsFunc(rows, func(r store.Record) bool { return r.FreeAutoReview() }),
		"base":              pt.Base, "warnings": pt.Warnings,
		"auto": map[string]any{
			"enabled": s.cfg.PricingAuto, "interval": pricing.Human(auto.Interval), "min_age": pricing.Human(auto.MinAge),
			"max_ratio": auto.MaxRatio, "next_check": s.updater.NextCheck(), "state": s.updater.State(),
		},
	})
}

func (s *Server) apiPricingCheck(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	st, err := s.updater.Check(ctx)
	resp := map[string]any{"state": st}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, 200, resp)
}

func (s *Server) apiPricingAccept(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	st, err := s.updater.Accept(ctx)
	if err != nil {
		writeJSON(w, 409, map[string]any{"error": err.Error(), "state": st})
		return
	}
	writeJSON(w, 200, map[string]any{"state": st})
}

func (s *Server) apiPricingRollback(w http.ResponseWriter, r *http.Request) {
	st, err := s.updater.Rollback()
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error(), "state": st})
		return
	}
	writeJSON(w, 200, map[string]any{"state": st})
}

func (s *Server) apiReprice(w http.ResponseWriter, r *http.Request) {
	var in struct {
		All bool `json:"all"`
	}
	_ = readJSON(r, &in)
	n, err := s.db.Reprice(r.Context(), !in.All, s.priceRecord)
	if err == nil {
		var more int
		more, err = s.db.RepriceHistory(r.Context(), !in.All, s.priceRecord)
		n += more
	}
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	s.recomputeSpend()
	writeJSON(w, 200, map[string]int{"updated": n})
}

// ---- budgets --------------------------------------------------------------------------

// budgetsView is GET /api/limits: every budget, with the first one's numbers on top.
type budgetsView struct {
	limits.Status
	Budgets []limits.Status `json:"budgets"`
}

func (s *Server) apiLimits(w http.ResponseWriter, r *http.Request) {
	b := s.limits.Budgets(time.Now())
	writeJSON(w, 200, budgetsView{Status: b[0], Budgets: b})
}

// apiLimitsPut sets ({"monthly_usd": 8}) or clears ({"monthly_usd": null}) a budget's
// monthly amount: the first one's, or the one named by "budget" (id or name). It applies
// to the very next request.
func (s *Server) apiLimitsPut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Budget     string   `json:"budget"`
		MonthlyUSD *float64 `json:"monthly_usd"`
	}
	if err := readJSON(r, &in); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	err := s.keys.Update(func(d *keystore.Data) error {
		for i := range d.Budgets {
			if b := &d.Budgets[i]; in.Budget == "" || in.Budget == b.ID || strings.EqualFold(in.Budget, b.Name) {
				b.MonthlyUSD = in.MonthlyUSD
				return nil
			}
		}
		return fmt.Errorf("there is no budget called %q", in.Budget)
	})
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	s.apiLimits(w, r)
}

// optional tells a field that was left out from one that is null.
type optional struct {
	set   bool
	value *float64
}

func (o *optional) UnmarshalJSON(b []byte) error {
	o.set = true
	return json.Unmarshal(b, &o.value)
}

func (s *Server) apiBudgetUpsert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID         string           `json:"id"`
		Name       string           `json:"name"`
		MonthlyUSD optional         `json:"monthly_usd"`
		Credit     *json.RawMessage `json:"credit"` // left out = unchanged, null = an ordinary budget
	}
	in.Credit = new(json.RawMessage)
	if err := readJSON(r, &in); err != nil {
		s.respondKeys(w, r, err)
		return
	}
	err := s.keys.Update(func(d *keystore.Data) error {
		if in.ID == "" {
			id, err := d.AddBudget(in.Name, in.MonthlyUSD.value)
			if err != nil {
				return err
			}
			in.Name, in.ID = "", id
		}
		b := d.Budget(in.ID)
		if b == nil {
			return httpError{404, "no such budget"}
		}
		if n := strings.TrimSpace(in.Name); n != "" {
			b.Name = n
		}
		if in.MonthlyUSD.set {
			b.MonthlyUSD = in.MonthlyUSD.value
		}
		return s.setCredit(d, b, in.Credit)
	})
	if err == nil {
		s.recomputeSpend() // the time it covers may have changed
	}
	s.respondKeys(w, r, err)
}

// setCredit applies the "credit" part of a budget change.
func (s *Server) setCredit(d *keystore.Data, b *keystore.Budget, raw *json.RawMessage) error {
	if raw == nil { // null
		b.Credit = nil
		return nil
	}
	if len(*raw) == 0 {
		return nil
	}
	var in struct {
		Expires time.Time `json:"expires"`
		LeftUSD *float64  `json:"left_usd"`
		Account string    `json:"account"`
	}
	if err := json.Unmarshal(*raw, &in); err != nil {
		return httpError{400, "couldn't read the credit: " + err.Error()}
	}
	now := time.Now().UTC()
	c := keystore.Credit{Expires: in.Expires.UTC(), Account: in.Account}
	switch {
	case b.MonthlyUSD == nil || *b.MonthlyUSD <= 0:
		return httpError{400, "enter the amount that is granted each month"}
	case !c.Expires.After(now):
		return httpError{400, "the credit's expiry date must be in the future"}
	case c.Expires.After(now.AddDate(0, 1, 2)):
		return httpError{400, "a monthly credit expires within a month. Check the expiry date"}
	case in.LeftUSD != nil && !(*in.LeftUSD >= 0 && *in.LeftUSD <= *b.MonthlyUSD):
		return httpError{400, "the amount left must be between 0 and the granted amount"}
	}
	if in.Account != "" {
		sub := d.Sub(in.Account)
		if sub == nil || sub.Tool != keystore.ToolClaude {
			return httpError{400, "choose a Claude subscription"}
		}
		c.Plan = s.plans.View().Accounts[sub.ID].Plan
	}
	if in.LeftUSD != nil {
		c.LeftUSD, c.LeftAt = in.LeftUSD, now
	} else if from, _, _ := c.Period(now); b.Credit != nil && !b.Credit.LeftAt.Before(from) { // not an earlier grant's
		c.LeftUSD, c.LeftAt = b.Credit.LeftUSD, b.Credit.LeftAt
	}
	b.Credit = &c
	return nil
}

func (s *Server) apiBudgetDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.respondKeys(w, r, s.keys.Update(func(d *keystore.Data) error {
		b := d.Budget(id)
		if b == nil {
			return httpError{404, "no such budget"}
		}
		if len(d.Budgets) == 1 {
			return httpError{409, "this is the only budget. To stop limiting it, clear its amount"}
		}
		for _, k := range d.Keys {
			if k.Budget == id {
				return httpError{409, fmt.Sprintf("%s still has keys. Move them to another budget first", b.Name)}
			}
		}
		d.Budgets = slices.DeleteFunc(d.Budgets, func(b keystore.Budget) bool { return b.ID == id })
		return nil
	}))
}

// ---- keys ---------------------------------------------------------------------

type keyView struct {
	ID        string            `json:"id"`
	Provider  keystore.Provider `json:"provider"`
	Label     string            `json:"label"`
	Masked    string            `json:"masked"`
	FP        string            `json:"fp"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
	Off       bool              `json:"off"`
	Budget    string            `json:"budget"`
	Paying    bool              `json:"paying"`   // the key its provider's requests use now
	WhyNot    string            `json:"why_not"`  // why it can't pay, "" = it can
	PaysFor   string            `json:"pays_for"` // the only things its credit covers, "" = everything
	Month     float64           `json:"month_cost_usd"`
	Total     float64           `json:"total_cost_usd"`
	Requests  int64             `json:"requests"`
	LastUsed  *time.Time        `json:"last_used,omitempty"`
}

// inactiveKey is a retired or external (passthrough) secret seen in history.
type inactiveKey struct {
	FP        string     `json:"fp"`
	Name      string     `json:"name"`
	Kind      string     `json:"kind"` // retired | external
	Provider  string     `json:"provider"`
	Hint      string     `json:"hint"`
	RetiredAt *time.Time `json:"retired_at,omitempty"`
	First     time.Time  `json:"first_used"`
	Last      time.Time  `json:"last_used"`
	Total     float64    `json:"total_cost_usd"`
	Requests  int64      `json:"requests"`
}

// nameFor is the display name of a secret seen in history.
func nameFor(d *keystore.Data, st store.KeyStat) (name, kind string) {
	rec := &store.Record{Managed: st.Managed, KeyLabel: st.Label, KeyHint: st.Hint, KeyFP: st.FP}
	if info, ok := d.Lookup(st.FP); ok {
		if info.Active {
			return report.KeyName(rec, info.Label, false), "active"
		}
		return report.KeyName(rec, info.Label, true), "retired"
	}
	if st.Managed {
		return report.KeyName(rec, "", true), "retired"
	}
	return report.KeyName(rec, "", false), "external"
}

// keyOptions lists every secret (configured or seen in history) for the key filter.
func (s *Server) keyOptions(ctx context.Context) []map[string]any {
	d := s.keys.Data()
	all, _ := s.db.KeyStats(ctx, time.Time{})
	out := []map[string]any{}
	seen := map[string]bool{}
	for _, k := range d.Keys {
		fp := keystore.Fingerprint(k.Secret)
		seen[fp] = true
		name, _ := nameFor(&d, store.KeyStat{FP: fp, Managed: true, Label: k.Name(), Hint: keystore.Mask(k.Secret)})
		out = append(out, map[string]any{"fp": fp, "name": name, "kind": "active", "budget": k.Budget})
	}
	var rest []store.KeyStat
	for fp, st := range all {
		if !seen[fp] {
			rest = append(rest, st)
		}
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].Last.After(rest[j].Last) })
	for _, st := range rest {
		name, kind := nameFor(&d, st)
		o := map[string]any{"fp": st.FP, "name": name, "kind": kind}
		for _, r := range d.Retired {
			if r.FP == st.FP {
				o["budget"] = d.BudgetOf(r.FP)
			}
		}
		out = append(out, o)
	}
	return out
}

func (s *Server) keysView(ctx context.Context) map[string]any {
	d, now := s.keys.Data(), time.Now()
	budgets := s.limits.Budgets(now)
	budget := map[string]limits.Status{}
	for _, b := range budgets {
		budget[b.ID] = b
	}
	paying := map[string]bool{}
	for _, prov := range keystore.Providers {
		if k, out := s.proxy.ChooseKey(&d, prov, prov == keystore.Anthropic, now); k != nil && len(out) == 0 {
			paying[k.ID] = true
		}
	}
	month, _ := s.db.KeyStats(ctx, s.cfg.Calendar.Start(now, report.Month))
	all, _ := s.db.KeyStats(ctx, time.Time{})
	keys := []keyView{}
	active := map[string]bool{}
	for _, k := range d.Keys {
		fp := keystore.Fingerprint(k.Secret)
		active[fp] = true
		v := keyView{ID: k.ID, Provider: k.Provider, Label: k.Label, Masked: keystore.Mask(k.Secret), FP: fp, CreatedAt: k.CreatedAt, UpdatedAt: k.UpdatedAt, Off: k.Off, Budget: k.Budget, Paying: paying[k.ID], Month: month[fp].CostUSD}
		if st, ok := all[fp]; ok {
			last := st.Last
			v.Total, v.Requests, v.LastUsed = st.CostUSD, st.Requests, &last
		}
		switch {
		case k.Off:
			v.WhyNot = "turned off"
		case budget[k.Budget].Blocked && budget[k.Budget].Credit != nil:
			v.WhyNot = budget[k.Budget].Why
		case budget[k.Budget].Blocked:
			v.WhyNot = "budget used up"
		default:
			v.WhyNot = s.plans.KeyProblem(fp)
		}
		if k.Provider != keystore.Anthropic && budget[k.Budget].Credit != nil {
			v.WhyNot = "monthly credits only cover Anthropic"
		} else if budget[k.Budget].Credit != nil {
			v.PaysFor = "claude -p and the Agent SDK"
		}
		keys = append(keys, v)
	}
	inactive := []inactiveKey{}
	for fp, st := range all {
		if active[fp] {
			continue
		}
		name, kind := nameFor(&d, st)
		ik := inactiveKey{FP: fp, Name: name, Kind: kind, Provider: st.Provider, Hint: st.Hint, First: st.First, Last: st.Last, Total: st.CostUSD, Requests: st.Requests}
		for _, r := range d.Retired {
			if r.FP == fp {
				t := r.RetiredAt
				ik.RetiredAt = &t
			}
		}
		inactive = append(inactive, ik)
	}
	sort.Slice(inactive, func(i, j int) bool { return inactive[i].Last.After(inactive[j].Last) })
	clients := []string{}
	for _, c := range d.Clients {
		clients = append(clients, c.Name)
	}
	out := map[string]any{"budgets": budgets, "keys": keys, "inactive": inactive, "clients": clients, "path": s.keys.Path()}
	if err := s.keys.LoadError(); err != nil {
		out["load_error"] = err.Error()
	}
	return out
}

func (s *Server) apiKeys(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.keysView(r.Context()))
}

func (s *Server) respondKeys(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		writeJSON(w, errStatus(err), map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, s.keysView(r.Context()))
}

// apiKeyUpsert adds a key, or changes the one named by "id".
func (s *Server) apiKeyUpsert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID        string            `json:"id"`
		Provider  keystore.Provider `json:"provider"`
		Label     string            `json:"label"`
		Secret    string            `json:"secret"`
		Budget    string            `json:"budget"`
		NewBudget *struct {
			Name       string   `json:"name"`
			MonthlyUSD *float64 `json:"monthly_usd"`
		} `json:"new_budget"`
		Off   *bool `json:"off"`
		First bool  `json:"first"` // use it before its provider's other keys
	}
	if err := readJSON(r, &in); err != nil {
		s.respondKeys(w, r, err)
		return
	}
	in.Secret, in.Label = strings.TrimSpace(in.Secret), strings.TrimSpace(in.Label)
	fp := ""
	err := s.keys.Update(func(d *keystore.Data) error {
		now := time.Now().UTC()
		for _, k := range d.Keys {
			if in.Secret != "" && k.Secret == in.Secret && k.ID != in.ID {
				return httpError{409, fmt.Sprintf("this key is already set up as %q", k.Name())}
			}
		}
		k := d.Key(in.ID)
		if k == nil {
			switch {
			case in.ID != "":
				return httpError{404, "no such key"}
			case !in.Provider.Valid():
				return errors.New("provider must be anthropic or openai")
			case in.Secret == "":
				return errors.New("paste the key itself")
			}
			id := d.UniqueKeyID(orDefault(in.Label, string(in.Provider)))
			d.Keys = append(d.Keys, keystore.Key{ID: id, Provider: in.Provider, CreatedAt: now})
			k = d.Key(id)
		}
		if in.Label != "" {
			k.Label = in.Label
		}
		if in.Secret != "" && in.Secret != k.Secret {
			k.Secret, k.CreatedAt = in.Secret, now // a new secret is a new key; the old one is retired
		}
		if in.Off != nil {
			k.Off = *in.Off
		}
		if in.Budget != "" {
			k.Budget = in.Budget
		}
		if in.NewBudget != nil {
			id, err := d.AddBudget(in.NewBudget.Name, in.NewBudget.MonthlyUSD)
			if err != nil {
				return err
			}
			k.Budget = id
		}
		k.UpdatedAt = now
		fp = keystore.Fingerprint(k.Secret)
		if in.First {
			first := *k
			d.Keys = slices.DeleteFunc(d.Keys, func(k keystore.Key) bool { return k.ID == first.ID })
			d.Keys = slices.Insert(d.Keys, 0, first)
		}
		return nil
	})
	if err == nil { // not inside Update: the plan tracker reads the keys while it is locked
		s.plans.KeyWorked(fp) // whatever was wrong may be fixed now
	}
	s.respondKeys(w, r, err)
}

func (s *Server) apiKeyDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.respondKeys(w, r, s.keys.Update(func(d *keystore.Data) error {
		if d.Key(id) == nil {
			return httpError{404, "no such key"}
		}
		d.Keys = slices.DeleteFunc(d.Keys, func(k keystore.Key) bool { return k.ID == id })
		return nil
	}))
}

type keyTest struct {
	OK     bool   `json:"ok"`
	Status int    `json:"status"`
	Models int    `json:"models"`
	Error  string `json:"error,omitempty"`
}

// testKey lists models with the key directly against the provider (not via the proxy).
func (s *Server) testKey(ctx context.Context, prov keystore.Provider, secret string) keyTest {
	up := s.proxy.Upstreams[prov]
	if up == nil {
		return keyTest{Error: "unknown provider"}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", strings.TrimSuffix(up.String(), "/")+"/v1/models?limit=100", nil)
	if prov == keystore.Anthropic {
		req.Header.Set("X-Api-Key", secret)
		req.Header.Set("Anthropic-Version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := s.proxy.Transport.RoundTrip(req)
	if err != nil {
		return keyTest{Error: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var m struct {
		Data  []json.RawMessage `json:"data"`
		Error json.RawMessage   `json:"error"`
	}
	_ = json.Unmarshal(body, &m)
	t := keyTest{OK: resp.StatusCode == 200, Status: resp.StatusCode, Models: len(m.Data)}
	if !t.OK {
		t.Error = strings.TrimSpace(string(m.Error))
		if t.Error == "" {
			t.Error = resp.Status
		}
	}
	return t
}

func (s *Server) apiKeyTestStored(w http.ResponseWriter, r *http.Request) {
	d := s.keys.Data()
	k := d.Key(r.PathValue("id"))
	if k == nil {
		writeJSON(w, 404, map[string]string{"error": "no such key"})
		return
	}
	writeJSON(w, 200, s.testKey(r.Context(), k.Provider, k.Secret))
}

func (s *Server) apiKeyTestNew(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider keystore.Provider `json:"provider"`
		Secret   string            `json:"secret"`
	}
	if err := readJSON(r, &in); err != nil || !in.Provider.Valid() || in.Secret == "" {
		writeJSON(w, 400, map[string]string{"error": "provider and secret required"})
		return
	}
	writeJSON(w, 200, s.testKey(r.Context(), in.Provider, strings.TrimSpace(in.Secret)))
}

func (s *Server) apiShutdown(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": true, "inflight": s.proxy.Inflight()})
	go func() {
		time.Sleep(100 * time.Millisecond)
		select {
		case <-s.shutdown:
		default:
			close(s.shutdown)
		}
	}()
}

// ---- launcher support -------------------------------------------------------------

func (s *Server) apiRun(w http.ResponseWriter, r *http.Request) {
	s.db.Flush(2 * time.Second)
	rows, err := s.db.Usage(r.Context(), store.Filter{RunID: r.PathValue("id")})
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	d := s.keys.Data()
	report.Name(rows, &d)
	writeJSON(w, 200, map[string]any{"total": report.Sum(rows), "by_model": report.Breakdown(rows, "model"), "by_billing": report.Breakdown(rows, "billing")})
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
