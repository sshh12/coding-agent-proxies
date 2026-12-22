// Package proxy is the streaming reverse proxy in front of the provider APIs.
//
// Routes:
//
//	/anthropic/...                 -> https://api.anthropic.com/...
//	/openai/...                    -> https://api.openai.com/...
//	/c/<launch>/<provider>/...
//	                               -> launcher route: <launch> is base64url JSON
//	                                  carrying the client token, cwd and run id
//
// Sessions started by claude-auto or codex-auto name their subscription in the launch
// context (in the path, or in the X-Cap-Auto header) and are handled in auto.go.
//
// A request is "managed" when it presents a cap client token — as its API key
// (x-api-key / Bearer) or inside a launcher route. Managed requests have whatever
// credential they carried replaced by the real API key
// (explicit, else the project rule matching cwd, else default). Any other request
// is forwarded untouched ("passthrough"), so tools an agent runs that inherit the
// proxy base URL keep using their own keys.
//
// Responses stream back unbuffered (SSE and WebSocket) while a tap extracts usage.
package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/limits"
	"github.com/sshh12/coding-agent-proxies/internal/plan"
	"github.com/sshh12/coding-agent-proxies/internal/pricing"
	"github.com/sshh12/coding-agent-proxies/internal/store"
	"github.com/sshh12/coding-agent-proxies/internal/usage"
)

// Headers the launchers add; stripped before forwarding.
const (
	HdrCwd    = "X-Cap-Cwd"
	HdrClient = "X-Cap-Client"
	HdrRun    = "X-Cap-Run"
	HdrAuto   = "X-Cap-Auto" // an encoded Launch, for clients that can send headers
)

// Credential and account headers dropped from managed requests before the real key
// is set (e.g. a ChatGPT login token and account id that Codex attaches).
var managedStrip = []string{"Authorization", "X-Api-Key", "Chatgpt-Account-Id", "Openai-Organization", "Openai-Project"}

// Launch is the context a launcher embeds in its base URL (for clients like Codex's
// built-in provider that can't send custom headers).
type Launch struct {
	Token  string `json:"t"`
	Run    string `json:"r,omitempty"`
	Cwd    string `json:"c,omitempty"`
	Client string `json:"k,omitempty"`
	Sub    string `json:"s,omitempty"` // subscription id: this is a claude-auto / codex-auto session
	Ask    bool   `json:"a,omitempty"` // someone is at the keyboard, so the launcher can offer a switch afterwards
}

func EncodeLaunch(l Launch) string {
	b, _ := json.Marshal(l)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeLaunch(s string) (*Launch, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var l Launch
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, err
	}
	return &l, nil
}

// Route is a parsed proxy path.
type Route struct {
	Provider keystore.Provider
	Rest     string
	Launch   *Launch
}

// ParseRoute splits a request path into its parts.
func ParseRoute(urlPath string) (Route, bool) {
	var rt Route
	p := strings.TrimPrefix(urlPath, "/")
	if strings.HasPrefix(p, "c/") {
		blob, remainder, found := strings.Cut(p[2:], "/")
		l, err := decodeLaunch(blob)
		if !found || err != nil {
			return rt, false
		}
		rt.Launch, p = l, remainder
	}
	provStr, remainder, _ := strings.Cut(p, "/")
	rt.Provider, rt.Rest = keystore.Provider(provStr), "/"+remainder
	return rt, rt.Provider.Valid()
}

// IsProxyPath reports whether a path belongs to the proxy (vs. the dashboard/API).
func IsProxyPath(p string) bool {
	for _, pre := range []string{"/anthropic/", "/openai/", "/c/"} {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return p == "/anthropic" || p == "/openai"
}

type Proxy struct {
	Keys             *keystore.Store
	Pricing          *atomic.Pointer[pricing.Table]
	DB               *store.DB
	Upstreams        map[keystore.Provider]*url.URL
	Transport        http.RoundTripper
	AllowPassthrough bool
	Metrics          *Metrics
	Limiter          Limiter       // optional monthly budgets for the API keys
	Plans            *plan.Tracker // subscriptions, for auto sessions
	ChatGPT          *url.URL      // where a ChatGPT login's requests go
	StrikeGap        time.Duration // tests only: how far apart rate limits count, instead of the wait asked for
	learned          learned

	inflight atomic.Int64
}

// Limiter keeps API keys within their monthly budgets. Keys are named by fingerprint.
type Limiter interface {
	// Status is the budget a key draws on.
	Status(fp string, now time.Time) limits.Status
	// Observe records a finished request's cost.
	Observe(ts time.Time, fp string, cost float64)
}

// budgetProblem says why a key's budget can't pay for a request, or "". app: see appSession.
func (p *Proxy) budgetProblem(k *keystore.Key, app bool, now time.Time) string {
	if p.Limiter == nil {
		return ""
	}
	return p.Limiter.Status(keystore.Fingerprint(k.Secret), now).Problem(app)
}

var claudeUA = regexp.MustCompile(`^claude-cli/\S+ \(([^)]*)\)`)

// appSession reports whether a request comes from Claude Code used as an app: in the
// terminal, an IDE, the desktop app or a GitHub Action. A plan's monthly API credit doesn't
// cover that. It does cover `claude -p` and the Agent SDK, which call themselves sdk-….
func appSession(r *http.Request) bool {
	ua := r.Header.Get("User-Agent")
	if m := claudeUA.FindStringSubmatch(ua); m != nil {
		return !slices.ContainsFunc(strings.Split(m[1], ","), func(s string) bool { return strings.HasPrefix(strings.TrimSpace(s), "sdk-") })
	}
	client, _ := clientFromUA(ua)
	return client == "claude-code"
}

// ChooseKey picks the API key that pays: the first in order whose budget can, passing over
// keys the provider is refusing if another one can pay. Without one, spent holds the
// budgets that can't and the first key is returned for calls that cost nothing.
func (p *Proxy) ChooseKey(d *keystore.Data, prov keystore.Provider, app bool, now time.Time) (key *keystore.Key, spent []limits.Status) {
	keys := d.KeysFor(prov)
	var refused *keystore.Key
	seen := map[string]bool{}
	for _, k := range keys {
		if p.Limiter != nil {
			if st := p.Limiter.Status(keystore.Fingerprint(k.Secret), now); st.Problem(app) != "" {
				if !seen[st.ID] {
					seen[st.ID] = true
					spent = append(spent, st)
				}
				continue
			}
		}
		if p.Plans != nil && p.Plans.KeyProblem(keystore.Fingerprint(k.Secret)) != "" {
			if refused == nil {
				refused = k
			}
			continue
		}
		return k, nil
	}
	if refused != nil {
		return refused, nil
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return keys[0], spent
}

// generates reports whether a request can incur model cost (and so is subject to
// the spending limit). Listing models, counting tokens etc. stay available.
func generates(r *http.Request, rest string) bool {
	return r.Method == http.MethodPost && !strings.HasSuffix(rest, "/count_tokens")
}

// writeLimitError answers in each provider's error format, with a status the
// clients treat as final (no retry storm): Anthropic's billing_error (402), and a
// plain 400 for OpenAI so Codex prints the message instead of a generic quota note.
func writeLimitError(w http.ResponseWriter, prov keystore.Provider, client, msg string) int {
	if prov == keystore.Anthropic {
		writeProviderError(w, prov, http.StatusPaymentRequired, "billing_error", msg)
		return http.StatusPaymentRequired
	}
	if client == "codex" {
		writePlain(w, msg)
	} else {
		writeProviderError(w, prov, http.StatusBadRequest, "spend_limit_reached", msg)
	}
	return http.StatusBadRequest
}

// DefaultUpstreams can be overridden with CAP_ANTHROPIC_UPSTREAM / CAP_OPENAI_UPSTREAM.
func DefaultUpstreams(anthropic, openai string) map[keystore.Provider]*url.URL {
	if anthropic == "" {
		anthropic = "https://api.anthropic.com"
	}
	if openai == "" {
		openai = "https://api.openai.com"
	}
	a, _ := url.Parse(anthropic)
	o, _ := url.Parse(openai)
	return map[keystore.Provider]*url.URL{keystore.Anthropic: a, keystore.OpenAI: o}
}

// DefaultChatGPT can be overridden with CAP_CHATGPT_UPSTREAM.
func DefaultChatGPT(v string) *url.URL {
	if v == "" {
		v = "https://chatgpt.com"
	}
	u, _ := url.Parse(v)
	return u
}

// NewTransport is tuned for long-lived streams: pooled, HTTP/2, no overall timeout.
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		// Notice connections that died while the PC slept instead of hanging on them.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second},
	}
}

func (p *Proxy) Inflight() int64 { return p.inflight.Load() }

func presentedCredential(r *http.Request, prov keystore.Provider) string {
	if prov == keystore.Anthropic {
		if v := r.Header.Get("X-Api-Key"); v != "" {
			return v
		}
	}
	if v := r.Header.Get("Authorization"); len(v) > 7 && strings.EqualFold(v[:7], "bearer ") {
		return strings.TrimSpace(v[7:])
	}
	return ""
}

// clientFromUA maps the first product token of a user agent to (client, version).
func clientFromUA(ua string) (string, string) {
	first, _, _ := strings.Cut(strings.TrimSpace(ua), " ")
	name, ver, _ := strings.Cut(first, "/")
	lname := strings.ToLower(name)
	switch {
	case lname == "claude-cli":
		return "claude-code", ver
	case strings.Contains(lname, "codex"):
		return "codex", ver
	}
	return name, ver
}

// writePlain refuses a request from Codex, which shows the body of a 400 as it is.
func writePlain(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = io.WriteString(w, msg)
}

func writeProviderError(w http.ResponseWriter, prov keystore.Provider, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	var body any
	if prov == keystore.Anthropic {
		body = map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}}
	} else {
		body = map[string]any{"error": map[string]string{"type": typ, "code": typ, "message": msg}}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func applyUsage(rec *store.Record, u usage.Usage) {
	rec.Model, rec.ResponseID = u.Model, u.ResponseID
	rec.InputTokens, rec.CacheReadTokens = u.InputTokens, u.CacheReadTokens
	rec.CacheWrite5mTokens, rec.CacheWrite1hTokens = u.CacheWrite5mTokens, u.CacheWrite1hTokens
	rec.OutputTokens, rec.ReasoningTokens = u.OutputTokens, u.ReasoningTokens
	rec.WebSearchRequests, rec.WebFetchRequests = u.WebSearchRequests, u.WebFetchRequests
	rec.ServiceTier, rec.Speed, rec.InferenceGeo = u.ServiceTier, u.Speed, u.InferenceGeo
	rec.UsageRaw = u.Raw
	if u.Error != "" && rec.Error == "" {
		rec.Error = u.Error
	}
}

// estimate fills in the usage of an answer that was cut off. The provider bills those too,
// but OpenAI only says how much at the end, and Claude how much input at the start.
func estimate(u usage.Usage, requestBytes int64) usage.Usage {
	if !u.Found {
		u.Found = true
		u.CacheReadTokens = max(0, requestBytes) / 4 // most of a conversation is cached
	}
	u.OutputTokens = max(u.OutputTokens, u.Partial)
	return u
}

func (p *Proxy) price(prov keystore.Provider, rec *store.Record, u usage.Usage) {
	if u.Found && u.Model != "" {
		res := p.Pricing.Load().Cost(string(prov), u)
		if rec.PriceNote != "" {
			res.Note = strings.TrimSuffix("answer cut off, usage estimated; "+res.Note, "; ")
		}
		rec.SetPrice(res.USD, res.OK, res.Note)
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rt, ok := ParseRoute(r.URL.Path)
	if !ok {
		http.Error(w, "unknown route", http.StatusNotFound)
		return
	}
	prov, up := rt.Provider, p.Upstreams[rt.Provider]
	cwd := r.Header.Get(HdrCwd)
	if dec, err := url.QueryUnescape(cwd); err == nil {
		cwd = dec
	}
	client, clientVer := clientFromUA(r.Header.Get("User-Agent"))
	if c := r.Header.Get(HdrClient); c != "" {
		client = c
	}
	rec := store.Record{
		TS: start, Provider: string(prov), Method: r.Method, Path: rt.Rest,
		Client: client, ClientVersion: clientVer, RunID: r.Header.Get(HdrRun),
		SessionID: firstHeader(r, "X-Claude-Code-Session-Id", "Session_id", "Session-Id", "Conversation_id", "X-Codex-Thread-Id"),
	}
	token := presentedCredential(r, prov)
	if l := rt.Launch; l != nil {
		token = l.Token
		if l.Cwd != "" {
			cwd = l.Cwd
		}
		if l.Client != "" {
			rec.Client = l.Client
		}
		if l.Run != "" {
			rec.RunID = l.Run
		}
	}
	auto := rt.Launch
	if h := r.Header.Get(HdrAuto); h != "" && auto == nil {
		// A program started inside such a session inherits the header, but may bring its own token.
		if auto, _ = decodeLaunch(h); auto != nil && token == auto.Token {
			auto = nil
		}
		if auto != nil {
			if auto.Cwd != "" {
				cwd = auto.Cwd
			}
			rec.RunID = auto.Run
		}
	}
	rec.Cwd = cwd
	if cwd != "" {
		rec.Project = filepath.Base(filepath.Clean(cwd))
	}
	if auto != nil && auto.Sub != "" && p.Plans != nil {
		p.serveAuto(w, r, rt, auto, &rec, start)
		return
	}

	data := p.Keys.Data()
	var realKey string
	if c := data.ClientByToken(token); c != nil {
		if noWebSocket(w, r, prov) {
			return
		}
		k, spent := p.ChooseKey(&data, prov, appSession(r), start)
		rec.Managed = true
		if k == nil {
			msg := "No " + providerName(prov) + " API key is set up. Add one in the dashboard (run `cap ui`)."
			writeProviderError(w, prov, http.StatusUnauthorized, "authentication_error", msg)
			rec.Status, rec.Error = http.StatusUnauthorized, msg
			p.finish(&rec, start)
			return
		}
		realKey = k.Secret
		rec.Billing = store.BillingKey
		rec.KeyID, rec.KeyLabel, rec.KeyFP, rec.KeyHint = k.ID, k.Name(), keystore.Fingerprint(k.Secret), keystore.Mask(k.Secret)
		if len(spent) > 0 && generates(r, rt.Rest) {
			rec.Status = writeLimitError(w, prov, rec.Client, limits.Refusal(spent, appSession(r)))
			rec.Error = "monthly API budget reached"
			p.finish(&rec, start)
			return
		}
	} else {
		if rt.Launch != nil {
			writeProviderError(w, prov, http.StatusUnauthorized, "authentication_error", "This session was started with an old access token. Exit and start it again.")
			rec.Status, rec.Error = http.StatusUnauthorized, "invalid launcher token"
			p.finish(&rec, start)
			return
		}
		if !p.AllowPassthrough {
			writeProviderError(w, prov, http.StatusUnauthorized, "authentication_error", "The local proxy needs a valid access token for this request.")
			rec.Status, rec.Error = http.StatusUnauthorized, "passthrough disabled"
			p.finish(&rec, start)
			return
		}
		if hasLogin(r, prov) { // plain claude or codex that inherited this address
			rec.Billing, rec.KeyLabel = store.BillingIncluded, "Plan login"
		} else if token != "" {
			rec.KeyFP, rec.KeyHint = keystore.Fingerprint(token), keystore.Mask(token)
		}
	}

	p.forward(w, r, &rec, start, forward{
		prov: prov, up: up, path: rt.Rest, transport: p.Transport,
		edit: func(out *http.Request) {
			if realKey != "" {
				setKey(out, prov, realKey)
			}
		},
	})
}

// noWebSocket turns down a WebSocket: what pays is decided for each request, so there can't
// be one long-lived connection. Codex answers a 426 by using HTTPS for the whole session.
func noWebSocket(w http.ResponseWriter, r *http.Request, prov keystore.Provider) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	w.Header().Set("Connection", "close")
	writeProviderError(w, prov, http.StatusUpgradeRequired, "websocket_not_supported", "Use HTTPS instead.")
	return true
}

func providerName(prov keystore.Provider) string {
	if prov == keystore.OpenAI {
		return "OpenAI"
	}
	return "Anthropic"
}

// setKey replaces whatever credential a request carries with an API key.
func setKey(out *http.Request, prov keystore.Provider, key string) {
	for _, h := range managedStrip {
		out.Header.Del(h)
	}
	if prov == keystore.Anthropic {
		out.Header.Set("X-Api-Key", key)
	} else {
		out.Header.Set("Authorization", "Bearer "+key)
	}
}

// forward is where and how to send one request.
type forward struct {
	prov      keystore.Provider
	up        *url.URL
	path      string
	transport http.RoundTripper
	edit      func(out *http.Request) // last changes to the outgoing request
}

// forward streams a request to the upstream and its response back, and records usage.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, rec *store.Record, start time.Time, f forward) {
	p.inflight.Add(1)
	defer p.inflight.Add(-1)

	var once sync.Once
	finalize := func(u usage.Usage, errMsg string) {
		once.Do(func() {
			if errMsg != "" {
				rec.Error = errMsg
			}
			applyUsage(rec, u)
			p.price(f.prov, rec, u)
			p.finish(rec, start)
		})
	}

	rp := &httputil.ReverseProxy{
		Transport:     f.transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme, out.URL.Host = f.up.Scheme, f.up.Host
			out.URL.Path, out.URL.RawPath = path.Join("/", f.up.Path, f.path), ""
			if strings.HasSuffix(f.path, "/") && !strings.HasSuffix(out.URL.Path, "/") {
				out.URL.Path += "/"
			}
			out.Host = f.up.Host
			for _, h := range []string{HdrCwd, HdrClient, HdrRun, HdrAuto, "Accept-Encoding", "Sec-Websocket-Extensions"} {
				out.Header.Del(h) // no compression, so the usage tap can read the stream
			}
			if f.edit != nil {
				f.edit(out)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			rec.Status = resp.StatusCode
			rec.TTFBMS = time.Since(start).Milliseconds()
			rec.UpstreamRequestID = firstHeaderResp(resp, "Request-Id", "X-Request-Id")
			if rec.Billing == store.BillingIncluded && plan.ClaudeReading(resp.Header, "", start, time.Now()).Billed {
				rec.Billing = store.BillingExtra
			}
			ct := resp.Header.Get("Content-Type")
			if resp.StatusCode == http.StatusSwitchingProtocols {
				rwc, ok := resp.Body.(io.ReadWriteCloser)
				if !ok {
					return errors.New("upgrade response body is not writable")
				}
				rec.Streamed = true
				resp.Body = p.wsTap(rwc, f.prov, *rec)
				return nil
			}
			rec.Streamed = strings.Contains(strings.ToLower(ct), "event-stream")
			parser := usage.NewParser(string(f.prov), ct)
			resp.Body = &tap{rc: resp.Body, parser: parser, done: func(clientGone bool) {
				u := parser.Result()
				msg := ""
				// Clients often hang up right after the final event; only a hang-up
				// before the terminal usage event is worth flagging.
				cut := u.Model != "" && !u.Complete && u.Error == ""
				if cut && clientGone && r.Context().Err() != nil {
					msg = "client disconnected before the response completed"
				}
				if cut && rec.Streamed {
					u = estimate(u, r.ContentLength)
					rec.PriceNote = "estimated" // finished by price
				}
				finalize(u, msg)
			}}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			status := http.StatusBadGateway
			if errors.Is(err, context.Canceled) {
				status = 499
			}
			rec.Status = status
			if status != 499 {
				writeProviderError(w, f.prov, status, "api_error", "Can't reach "+providerName(f.prov)+": "+err.Error())
			}
			finalize(usage.Usage{}, err.Error())
		},
	}
	rp.ServeHTTP(w, r)
	finalize(usage.Usage{}, "") // no-op unless the request never produced a body
}

// wsTap records one row per model response carried over a WebSocket connection.
func (p *Proxy) wsTap(rwc io.ReadWriteCloser, prov keystore.Provider, base store.Record) io.ReadWriteCloser {
	last := time.Now()
	parser := usage.NewWSParser(string(prov), func(u usage.Usage) {
		now := time.Now()
		rec := base
		rec.TS, rec.Method, rec.Status, rec.Error = last, "WS", http.StatusOK, ""
		applyUsage(&rec, u)
		p.price(prov, &rec, u)
		p.finish(&rec, last)
		last = now
	})
	return &wsTapRW{rwc: rwc, parser: parser}
}

type wsTapRW struct {
	rwc    io.ReadWriteCloser
	parser *usage.WSParser
}

func (t *wsTapRW) Read(b []byte) (int, error) {
	n, err := t.rwc.Read(b)
	if n > 0 {
		t.parser.Write(b[:n])
	}
	return n, err
}

func (t *wsTapRW) Write(b []byte) (int, error) { return t.rwc.Write(b) }
func (t *wsTapRW) Close() error                { return t.rwc.Close() }

func (p *Proxy) finish(rec *store.Record, start time.Time) {
	rec.DurationMS = time.Since(start).Milliseconds()
	if p.Limiter != nil && rec.Managed {
		p.Limiter.Observe(rec.TS, rec.KeyFP, rec.CostUSD)
	}
	if p.DB != nil {
		p.DB.Enqueue(*rec)
	}
	if p.Metrics != nil {
		p.Metrics.Observe(rec)
	}
	if rec.Error != "" && rec.Status >= 500 {
		log.Printf("proxy: %s %s -> %d: %s", rec.Provider, rec.Path, rec.Status, rec.Error)
	}
}

func firstHeader(r *http.Request, names ...string) string {
	for _, n := range names {
		if v := r.Header.Get(n); v != "" {
			return v
		}
	}
	return ""
}

func firstHeaderResp(r *http.Response, names ...string) string {
	for _, n := range names {
		if v := r.Header.Get(n); v != "" {
			return v
		}
	}
	return ""
}

// tap passes the body through untouched while feeding the usage parser.
type tap struct {
	rc     io.ReadCloser
	parser usage.Parser
	done   func(clientGone bool)
	once   sync.Once
}

func (t *tap) Read(b []byte) (int, error) {
	n, err := t.rc.Read(b)
	if n > 0 {
		t.parser.Write(b[:n])
	}
	if err == io.EOF {
		t.once.Do(func() { t.done(false) })
	}
	return n, err
}

func (t *tap) Close() error {
	err := t.rc.Close()
	t.once.Do(func() { t.done(true) })
	return err
}
