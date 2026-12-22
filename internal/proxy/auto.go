package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

// Auto sessions (claude-auto, codex-auto).
//
// The CLI runs on its own login and sends it with every request. cap forwards that
// request unchanged while the plan has included usage, and swaps in the API key when it
// doesn't. It never puts one subscription's login on another subscription's session, and
// it never stores or renews a login.
//
// A model request is decided before anything is sent back to the CLI, so moving between
// the plan and API keys is invisible. Once a response has started it is never
// replayed: the provider may already have done, and billed, the work.

const (
	maxAutoBody  = 64 << 20
	maxErrorBody = 1 << 20
	shortWait    = 10 * time.Second // a pause this short is waited out instead of paying differently
	creditsHold  = 30 * time.Minute // how long an API key without money is left alone
	maxStrikes   = 5                // rate limits in a row before an API key is too small for a session
)

func (p *Proxy) serveAuto(w http.ResponseWriter, r *http.Request, rt Route, l *Launch, rec *store.Record, start time.Time) {
	prov := rt.Provider
	data := p.Keys.Data()
	sub := data.Sub(l.Sub)
	reject := func(msg string) {
		if prov == keystore.OpenAI {
			writePlain(w, msg)
		} else {
			writeProviderError(w, prov, http.StatusBadRequest, "invalid_request_error", msg)
		}
		rec.Status, rec.Error = http.StatusBadRequest, msg
		p.finish(rec, start)
	}
	switch {
	case data.ClientByToken(l.Token) == nil:
		reject("This session was started with an old access token. Exit and start " + autoCommand(prov) + " again.")
		return
	case sub == nil || keystore.ProviderOf(sub.Tool) != prov:
		reject("This session's account was removed from your accounts. Exit and start " + autoCommand(prov) + " again.")
		return
	case noWebSocket(w, r, prov):
		return
	}

	own := forward{prov: prov, up: p.Upstreams[prov], path: rt.Rest, transport: p.Transport}
	if !hasLogin(r, prov) {
		// Something other than the CLI's login, such as a script with its own API key.
		p.forward(w, r, rec, start, own)
		return
	}
	owner := p.Plans.Whose(*sub, presentedCredential(r, prov))
	sub = &owner
	rec.Account, rec.KeyLabel, rec.Billing = sub.ID, sub.Name, store.BillingIncluded
	if prov == keystore.OpenAI {
		own.up, own.path = p.ChatGPT, chatGPTPath(rt.Rest)
	}
	if !isModelCall(r, rt.Rest) || r.Header.Get("Content-Encoding") != "" {
		p.forward(w, r, rec, start, own) // model lists, token counts, account calls
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAutoBody))
	if err != nil {
		reject("Couldn't read the request: " + err.Error())
		return
	}
	var q struct {
		Model string `json:"model"`
		Speed string `json:"speed"`
	}
	_ = json.Unmarshal(body, &q)
	a := &autoCall{p: p, sub: *sub, prov: prov, model: q.Model, fast: q.Speed == "fast", body: body, rec: rec, rest: rt.Rest, ask: l.Ask, keys: data.KeysFor(prov), app: appSession(r), failed: map[string]string{}}
	own.transport = a
	p.forward(w, r, rec, start, own)
}

func autoCommand(prov keystore.Provider) string {
	if prov == keystore.OpenAI {
		return "codex-auto"
	}
	return "claude-auto"
}

// hasLogin reports whether a request carries a subscription login rather than an API key.
func hasLogin(r *http.Request, prov keystore.Provider) bool {
	tok := presentedCredential(r, prov)
	if prov == keystore.Anthropic {
		return tok != "" && r.Header.Get("X-Api-Key") == "" && !strings.HasPrefix(tok, "sk-ant-api")
	}
	return tok != "" && r.Header.Get("Chatgpt-Account-Id") != ""
}

func isModelCall(r *http.Request, rest string) bool {
	if r.Method != http.MethodPost {
		return false
	}
	return rest == "/v1/messages" || rest == "/v1/responses" || rest == "/v1/responses/compact"
}

func chatGPTPath(rest string) string {
	return "/backend-api/codex" + strings.TrimPrefix(rest, "/v1")
}

// autoCall decides and performs one model request. It is the RoundTripper behind the
// normal forwarding code, which streams and records whatever it returns.
type autoCall struct {
	p     *Proxy
	sub   keystore.Subscription
	prov  keystore.Provider
	model string
	fast  bool // Claude's fast mode, which a plan never includes
	body  []byte
	sent  []byte // what was sent last: body, or a copy without parts the receiver refuses
	rest  string
	rec   *store.Record
	ask   bool // the launcher can offer a switch after the CLI exits

	keys   []*keystore.Key   // in order
	app    bool              // see appSession
	failed map[string]string // keys that failed for this request, and why
	key    *keystore.Key     // the one in use

	waited bool
	room   bool // included usage is left and still untried
}

// nextKey picks the API key to use: the first with budget left that isn't failing. Without
// one it says why.
func (a *autoCall) nextKey() (bool, string) {
	var whys []string
	for _, k := range a.keys {
		why := a.failed[k.ID]
		if why == "" {
			why = a.p.Plans.KeyProblem(keystore.Fingerprint(k.Secret))
		}
		if why == "" {
			why = a.p.budgetProblem(k, a.app, time.Now())
		}
		if why == "" {
			a.key = k
			return true, ""
		}
		if !slices.Contains(whys, why) {
			whys = append(whys, why)
		}
	}
	a.key = nil
	if len(whys) == 0 {
		return false, "no API key is set up"
	}
	return false, strings.Join(whys, " and ")
}

// otherKey reports whether a key besides the one in use could pay.
func (a *autoCall) otherKey() bool {
	return slices.ContainsFunc(a.keys, func(k *keystore.Key) bool {
		return k.ID != a.key.ID && a.failed[k.ID] == "" && a.p.Plans.KeyProblem(keystore.Fingerprint(k.Secret)) == "" && a.p.budgetProblem(k, a.app, time.Now()) == ""
	})
}

// budgetName is the budget that the key in use draws on.
func (a *autoCall) budgetName() string {
	if a.p.Limiter != nil {
		return a.p.Limiter.Status(keystore.Fingerprint(a.key.Secret), time.Now()).Name
	}
	return a.key.Name()
}

// outcome of one attempt.
type outcome int

const (
	deliver outcome = iota // hand this response to the CLI
	useNext                // try the next way to pay
	again                  // same way, once more
)

// RoundTrip implements http.RoundTripper.
func (a *autoCall) RoundTrip(req *http.Request) (*http.Response, error) {
	var refusal *http.Response // what the CLI's own login was told, if it was refused
	var explain *http.Response // our own words, when they say more than the refusal
	tried := map[plan.Step]bool{}
	drop := func() {
		if refusal != nil {
			refusal.Body.Close()
		}
	}
	for {
		ok, why := a.nextKey()
		var d plan.Decision
		if a.fast {
			d = a.p.Plans.DecideFast(a.sub, ok, why)
		} else {
			d = a.p.Plans.Decide(a.sub, a.model, ok, why)
		}
		a.room = d.Room && !tried[plan.StepPlan]
		step, found := plan.Step(0), false
		for _, s := range d.Steps {
			if !tried[s] {
				step, found = s, true
				break
			}
		}
		if !found {
			if explain != nil {
				drop()
				a.unpaid(why)
				return explain, nil
			}
			return a.nothingLeft(req, d, refusal, why), nil
		}
		for {
			resp, out, note, err := a.attempt(req, step)
			if err != nil {
				drop()
				return nil, err
			}
			if out == again {
				if step == plan.StepKey && a.p.budgetProblem(a.key, a.app, time.Now()) != "" {
					break // used up while waiting
				}
				continue
			}
			if out == deliver {
				drop()
				return resp, nil
			}
			if step == plan.StepKey {
				a.failed[a.key.ID] = note // another key may still pay
				if resp != nil {
					explain = resp
				}
			} else {
				// One login: being refused on included usage and on usage credits is one refusal.
				tried[plan.StepPlan], tried[plan.StepCredits] = true, true
				refusal = resp
			}
			break
		}
	}
}

// attempt sends the request once.
func (a *autoCall) attempt(in *http.Request, step plan.Step) (*http.Response, outcome, string, error) {
	start := time.Now()
	resp, err := a.p.Transport.RoundTrip(a.build(in, step))
	if err != nil {
		return nil, deliver, "", err
	}
	if resp.StatusCode < 300 && resp.Header.Get("Content-Type") == "" && a.prov == keystore.OpenAI && a.rest == "/v1/responses" {
		resp.Header.Set("Content-Type", "text/event-stream") // ChatGPT leaves it out
	}
	var reading plan.Reading
	if step != plan.StepKey {
		if a.prov == keystore.Anthropic {
			reading = plan.ClaudeReading(resp.Header, a.model, start, time.Now())
		} else {
			reading = plan.CodexReading(resp.Header, start, time.Now())
		}
		if a.fast { // billed without the plan being used up
			reading.Windows = slices.DeleteFunc(reading.Windows, func(w plan.Window) bool { return w.Guess })
		}
		a.p.Plans.Apply(a.sub.ID, reading)
	}

	f := failure{status: resp.StatusCode, header: resp.Header}
	switch {
	case resp.StatusCode >= 400:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(b))
		f.parse(b)
	case strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "event-stream"):
		// Limit errors can arrive inside a 200, before any real output.
		if ev := peek(resp, a.prov); ev != nil {
			f.inStream = true
			f.parse(ev)
		}
	}
	if f.kind == "" && f.code == "" && f.msg == "" && f.status < 400 {
		a.paid(step, reading, start, true)
		return resp, deliver, "", nil
	}
	out, note := a.judge(in.Context(), step, &f, reading, start)
	if out == deliver {
		if f.status == http.StatusTooManyRequests || f.status == http.StatusPaymentRequired {
			a.unpaid(note)
		} else {
			a.paid(step, reading, start, f.status < 400)
		}
	}
	switch {
	case f.replace != nil:
		resp.Body.Close()
		resp = f.replace
	case out == again || out == useNext && step == plan.StepKey:
		resp.Body.Close()
		resp = nil
	}
	return resp, out, note, nil
}

// build makes the outgoing request for one way to pay.
func (a *autoCall) build(in *http.Request, step plan.Step) *http.Request {
	target := a.target(step)
	body := a.p.learned.apply(a.prov, target, a.body)
	a.sent = body
	out := in.Clone(in.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	out.ContentLength = int64(len(body))
	out.Header.Del("Content-Length")
	if step != plan.StepKey {
		return out // the CLI's own request, on its own login
	}
	up := a.p.Upstreams[a.prov]
	out.URL.Scheme, out.URL.Host, out.Host = up.Scheme, up.Host, up.Host
	out.URL.Path = path.Join("/", up.Path, a.rest)
	setKey(out, a.prov, a.key.Secret)
	if a.prov == keystore.Anthropic {
		dropBeta(out.Header, "oauth-")
	} else {
		out.Header.Del("X-Codex-Routing-Hint")
		out.Header.Del("X-Codex-Turn-State") // belongs to the login that issued it
	}
	return out
}

func (a *autoCall) target(step plan.Step) string {
	if step == plan.StepKey {
		return "key:" + keystore.Fingerprint(a.key.Secret)
	}
	return "sub:" + a.sub.ID
}

// dropBeta removes anthropic-beta entries with a prefix and leaves the rest as they are.
func dropBeta(h http.Header, prefix string) {
	var keep []string
	for _, v := range h.Values("Anthropic-Beta") {
		for _, b := range strings.Split(v, ",") {
			if b = strings.TrimSpace(b); b != "" && !strings.HasPrefix(b, prefix) {
				keep = append(keep, b)
			}
		}
	}
	h.Del("Anthropic-Beta")
	if len(keep) > 0 {
		h.Set("Anthropic-Beta", strings.Join(keep, ","))
	}
}

// paid notes what paid for a delivered response. Without ok it was an ordinary error,
// which proves nothing about limits.
func (a *autoCall) paid(step plan.Step, reading plan.Reading, start time.Time, ok bool) {
	source, label := "plan", a.sub.ShortName()
	switch {
	case step == plan.StepKey:
		source, label = "api", a.budgetName()
		k := a.key
		a.rec.Managed, a.rec.Billing, a.rec.Account = true, store.BillingKey, a.sub.ID
		a.rec.KeyID, a.rec.KeyLabel, a.rec.KeyFP, a.rec.KeyHint = k.ID, k.Name(), keystore.Fingerprint(k.Secret), keystore.Mask(k.Secret)
		if ok {
			a.p.Plans.KeyWorked(keystore.Fingerprint(k.Secret))
			a.p.learned.clear(a.strikeKey())
		}
	case reading.Billed || step == plan.StepCredits && (len(reading.Windows) == 0 || spentIn(reading, a.model) ||
		a.prov == keystore.OpenAI && a.p.Plans.Offer(a.sub, a.model).Spent != nil): // ChatGPT's headers leave out a model's own limit
		source, label = "credits", a.sub.ShortName()+" usage credits"
		a.rec.Billing = store.BillingExtra
	default:
		a.rec.Billing = store.BillingIncluded
		if ok {
			a.p.Plans.Served(a.sub.ID, a.model, start)
		}
	}
	a.p.Plans.Record(a.sub, a.model, source, label, "", a.rec.RunID, a.rec.SessionID)
}

func (a *autoCall) unpaid(why string) {
	a.p.Plans.Record(a.sub, a.model, "none", "stopped", why, a.rec.RunID, a.rec.SessionID)
}

// nothingLeft answers when every way to pay has been used up.
func (a *autoCall) nothingLeft(req *http.Request, d plan.Decision, refusal *http.Response, keyWhy string) *http.Response {
	a.unpaid("")
	if refusal != nil && d.Refusal != "" {
		refusal.Body.Close()
	}
	if d.Refusal != "" {
		a.rec.Error = "no usage left: " + d.Refusal
		if d.Other != nil && a.ask {
			d.Refusal += " To continue this conversation there, exit and press s."
		} else if d.Other != nil {
			d.Refusal += " To use it, run this again with --account " + d.Other.ID + "."
		}
		return a.message(req, http.StatusBadRequest, "invalid_request_error", d.Refusal)
	}
	if refusal != nil {
		return refusal // the provider's own words, headers and reset time
	}
	return a.message(req, http.StatusBadRequest, "invalid_request_error", "No API budget can pay: "+keyWhy+".")
}

// message builds an error in the provider's format.
func (a *autoCall) message(req *http.Request, status int, typ, msg string) *http.Response {
	var body any = map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}}
	if a.prov == keystore.OpenAI {
		body = map[string]any{"error": map[string]string{"type": typ, "code": typ, "message": msg}}
	}
	b, _ := json.Marshal(body)
	ct := "application/json"
	if a.prov == keystore.OpenAI && status == http.StatusBadRequest {
		b, ct = []byte(msg), "text/plain; charset=utf-8" // Codex shows the body of a 400 as it is
	}
	return &http.Response{
		StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Request: req,
	}
}

// ---- reading failures -------------------------------------------------------------------

type failure struct {
	status    int
	header    http.Header
	inStream  bool
	kind      string // error.type
	code      string // error.code, or error.details.error_code
	msg       string
	allowance bool  // details.exhausted_included_allowance
	resetsAt  int64 // Codex
	replace   *http.Response
}

func (f *failure) parse(b []byte) {
	type inner struct {
		Type     string  `json:"type"`
		Code     any     `json:"code"`
		Message  string  `json:"message"`
		ResetsAt float64 `json:"resets_at"`
		ResetsIn float64 `json:"resets_in_seconds"`
		Details  *struct {
			Code      string `json:"error_code"`
			Exhausted bool   `json:"exhausted_included_allowance"`
		} `json:"details"`
	}
	var e struct {
		Error    *inner `json:"error"`
		Response *struct {
			Error *inner `json:"error"`
		} `json:"response"`
		Message string `json:"message"`
		Code    any    `json:"code"`
		Detail  any    `json:"detail"`
	}
	if json.Unmarshal(b, &e) != nil {
		return
	}
	in := e.Error
	if e.Response != nil && e.Response.Error != nil {
		in = e.Response.Error
	}
	if in == nil {
		in = &inner{Code: e.Code, Message: e.Message}
	}
	f.kind, f.msg = in.Type, in.Message
	if s, ok := in.Code.(string); ok {
		f.code = s
	}
	if in.Details != nil && in.Details.Code != "" {
		f.code, f.allowance = in.Details.Code, in.Details.Exhausted
	}
	if s, ok := e.Detail.(string); ok && f.msg == "" {
		f.msg = s
	}
	switch {
	case in.ResetsAt > 0:
		f.resetsAt = int64(in.ResetsAt)
	case in.ResetsIn > 0:
		f.resetsAt = time.Now().Add(time.Duration(in.ResetsIn) * time.Second).Unix()
	}
}

// encrypted: something in the request can only be read by the account that wrote it.
func (f *failure) encrypted() bool {
	return f.code == "invalid_encrypted_content" || encryptedRe.MatchString(f.msg)
}

func (f *failure) is(names ...string) bool {
	for _, n := range names {
		if f.kind == n || f.code == n {
			return true
		}
	}
	return false
}

var (
	forThisModelRe = regexp.MustCompile(`(?i)required for this model`)
	optionRe       = regexp.MustCompile(`(?i)(usage credits|extra usage) (is|are) required`)
	noExtraRe      = regexp.MustCompile(`(?i)^(you're|you’re|you are) out of extra usage|exceed your account's monthly spend limit`)
	noModelRe      = regexp.MustCompile(`^The '[^']+' model is not supported when using Codex with a ChatGPT account`)
	noMoneyRe      = regexp.MustCompile(`(?i)^your credit balance is too low|^you have reached your (specified )?(workspace )?API usage limits`)
	disabledRe     = regexp.MustCompile(`(?i)organization has been disabled`)
	fastRe         = regexp.MustCompile(`(?i)fast mode|\bspeed\b`)
	capacityRe     = regexp.MustCompile(`(?i)at capacity|^rate limit exceeded`)
	spendLimitRe   = regexp.MustCompile(`_spend_limit_exceeded$`)
	noAccessRe     = regexp.MustCompile(`(?i)does not have access to (the )?model`)
	tooBigRe       = regexp.MustCompile(`(?i)^request too large`)
)

// judge decides what a failed attempt means.
func (a *autoCall) judge(ctx context.Context, step plan.Step, f *failure, reading plan.Reading, start time.Time) (outcome, string) {
	if f.status == http.StatusBadRequest || f.inStream {
		if a.p.learned.fix(a.prov, a.target(step), a.body, a.sent, f) {
			return again, ""
		}
		if a.prov == keystore.OpenAI && f.encrypted() && hasSealed(a.sent) {
			f.replace = a.message(nil, http.StatusBadRequest, "invalid_request_error",
				"Part of this conversation is encrypted (a compacted summary, or what subagents said), and only the account that wrote it can read it. "+
					"Continue when that account has usage again, or start a new conversation.")
			return useNext, "the API key can't read an encrypted part of this conversation"
		}
	}
	if step == plan.StepKey {
		return a.judgeKey(ctx, f)
	}
	plans, id := a.p.Plans, a.sub.ID
	if a.prov == keystore.OpenAI {
		return a.judgeChatGPT(ctx, f, reading, start)
	}
	switch {
	case f.code == "credits_required" && forThisModelRe.MatchString(f.msg):
		label := title(plan.Family(a.model)) + " isn't in this plan"
		if f.allowance {
			label = title(plan.Family(a.model)) + " allowance"
		}
		plans.NotIncluded(id, plan.Family(a.model), label, start)
		return useNext, ""
	case optionRe.MatchString(f.msg):
		return deliver, "" // an option the plan lacks (fast mode, long context), not a limit
	case noExtraRe.MatchString(f.msg):
		plans.NoCredits(id, "out_of_credits", start)
		if !a.fast { // never included, so that says nothing about the plan
			plans.Refuse(id, plan.Family(a.model), "Included usage", time.Time{}, start)
		}
		plans.Hurry(id)
		return useNext, ""
	case f.status == http.StatusTooManyRequests && spentIn(reading, a.model):
		plans.Hurry(id)
		return useNext, ""
	case f.status == http.StatusTooManyRequests || f.inStream && f.kind == "rate_limit_error":
		return a.throttled(ctx, f)
	}
	return deliver, ""
}

func (a *autoCall) judgeChatGPT(ctx context.Context, f *failure, reading plan.Reading, start time.Time) (outcome, string) {
	plans, id := a.p.Plans, a.sub.ID
	switch {
	case f.is("usage_limit_reached", "usage_not_included"):
		if !spentIn(reading, a.model) {
			// The error names no limit. Believe it for this model; the usage page, read
			// next, says whether the whole plan is used up.
			var reset time.Time
			if f.resetsAt > 0 {
				reset = time.Unix(f.resetsAt, 0)
			}
			plans.Refuse(id, a.model, "Usage limit", reset, start)
		}
		plans.Hurry(id)
		return useNext, ""
	case f.is("insufficient_quota", "credit_balance_exhausted") || spendLimitRe.MatchString(f.code):
		plans.NoCredits(id, "out_of_credits", start)
		plans.Refuse(id, a.model, "Usage limit", time.Time{}, start)
		plans.Hurry(id)
		return useNext, ""
	case noModelRe.MatchString(f.msg):
		plans.NotIncluded(id, a.model, "Model isn't in this plan", start)
		return useNext, ""
	case f.status == http.StatusTooManyRequests || f.is("turn_rate_limit_exceeded", "rate_limit_exceeded", "model_at_capacity") || f.inStream && capacityRe.MatchString(f.msg):
		return a.throttled(ctx, f)
	}
	return deliver, ""
}

// throttled handles "slow down" answers on the CLI's login. They say nothing about how
// much of the plan is left: wait briefly, else let this one request use an API key.
func (a *autoCall) throttled(ctx context.Context, f *failure) (outcome, string) {
	if a.pause(ctx, f.header) {
		return again, ""
	}
	if ok, _ := a.nextKey(); ok && !a.p.Plans.Labels().NoAPICredits {
		return useNext, ""
	}
	return deliver, a.sub.ShortName() + " is being rate limited"
}

// pause waits out a short Retry-After, once per request.
func (a *autoCall) pause(ctx context.Context, h http.Header) bool {
	d := plan.RetryAfter(h, time.Now())
	if a.waited || d <= 0 || d > shortWait {
		return false
	}
	a.waited = true
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// judgeKey handles failures of the API key. They must never look like a problem with the
// CLI's own login: a 401 would make it renew that login.
func (a *autoCall) judgeKey(ctx context.Context, f *failure) (outcome, string) {
	plans, id := a.p.Plans, keystore.Fingerprint(a.key.Secret)
	switch {
	case noMoneyRe.MatchString(f.msg) || f.status == http.StatusPaymentRequired ||
		f.is("billing_error", "insufficient_quota", "credit_balance_exhausted", "organization_usage_limit_exceeded", "billing_hard_limit_reached", "enforced_spend_limit_reached") ||
		spendLimitRe.MatchString(f.code):
		plans.BlockKey(id, "the API key's account has no credit left", creditsHold)
		return useNext, "the API key's account has no credit left"
	case f.is("thread_not_found"):
		return deliver, "" // the CLI answers this by sending the whole conversation
	case f.is("model_not_found") || noAccessRe.MatchString(f.msg):
		return useNext, "the API key can't use " + a.model
	case a.fast && f.status != http.StatusTooManyRequests && fastRe.MatchString(f.msg):
		return useNext, "the API key can't use fast mode"
	case f.status == http.StatusUnauthorized || f.status == http.StatusForbidden || disabledRe.MatchString(f.msg):
		plans.BlockKey(id, "the API key was rejected", 0)
		return useNext, "the API key was rejected"
	case f.status == http.StatusNotFound:
		return useNext, "the API key can't use " + a.model
	case f.status == http.StatusTooManyRequests || f.inStream && f.is("rate_limit_error", "rate_limit_exceeded"):
		if a.pause(ctx, f.header) {
			return again, ""
		}
		if a.room || a.otherKey() {
			return useNext, "the API key is being rate limited"
		}
		// A blip must not move the session onto paid usage credits, and a plain 429 would
		// end the turn. A 503 makes both CLIs wait and try again. Requests that were running
		// side by side count as one.
		wait := min(max(plan.RetryAfter(f.header, time.Now()), 5*time.Second), time.Minute)
		gap := wait - time.Second
		if a.p.StrikeGap != 0 {
			gap = a.p.StrikeGap
		}
		if tooBigRe.MatchString(f.msg) || a.p.learned.strike(a.strikeKey(), gap) > maxStrikes {
			return useNext, "the API key's rate limit is too low for this conversation"
		}
		f.replace = a.message(nil, http.StatusServiceUnavailable, "api_error", "The API key is being rate limited. Trying again shortly.")
		f.replace.Header.Set("Retry-After", strconv.Itoa(int(wait.Seconds())))
		return deliver, "the API key is being rate limited"
	}
	return deliver, ""
}

func (a *autoCall) strikeKey() string { return a.rec.SessionID + "|" + a.key.ID + "|" + a.model }

func spentIn(r plan.Reading, model string) bool {
	now := time.Now()
	for _, w := range r.Windows {
		if w.Applies(model) && w.Spent(now) {
			return true
		}
	}
	return false
}

func title(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ---- looking at the start of a stream -----------------------------------------------------

// preamble are events that carry no output. Anything not listed counts as output,
// because a tool may already be running on the provider's side.
var preamble = map[string]bool{
	"ping": true, "response.created": true, "response.queued": true, "response.in_progress": true, "response.metadata": true,
	"codex.rate_limits": true, "codex.response.metadata": true, "keepalive": true,
}

// peek reads a stream up to its first real event and puts everything back. It returns
// the event's data when that event is an error.
func peek(resp *http.Response, prov keystore.Provider) []byte {
	var seen []byte
	var found []byte
	buf := make([]byte, 32<<10)
	pos := 0
	var end error
scan:
	for len(seen) < maxErrorBody {
		n, err := resp.Body.Read(buf)
		seen = append(seen, buf[:n]...)
		for {
			i := bytes.IndexByte(seen[pos:], '\n')
			if i < 0 {
				break
			}
			line := bytes.TrimRight(seen[pos:pos+i], "\r")
			pos += i + 1
			data, ok := bytes.CutPrefix(line, []byte("data:"))
			if !ok || len(bytes.TrimSpace(data)) == 0 {
				continue
			}
			var e struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(data, &e)
			switch {
			case preamble[e.Type]:
				continue
			case e.Type == "error" || e.Type == "response.failed":
				found = bytes.Clone(data)
			}
			break scan
		}
		if err != nil {
			end = err
			break
		}
	}
	rest := resp.Body
	var tail io.Reader = rest
	if end != nil {
		tail = errReader{end}
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(seen), tail), rest}
	return found
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
