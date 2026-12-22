package server

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
	"github.com/sshh12/coding-agent-proxies/internal/limits"
	"github.com/sshh12/coding-agent-proxies/internal/proxy"
	"github.com/sshh12/coding-agent-proxies/internal/report"
	"github.com/sshh12/coding-agent-proxies/internal/store"
)

type seen struct {
	mu      sync.Mutex
	headers []http.Header
	paths   []string
}

func (s *seen) add(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headers = append(s.headers, r.Header.Clone())
	s.paths = append(s.paths, r.URL.RequestURI())
}

func (s *seen) last() (http.Header, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headers[len(s.headers)-1], s.paths[len(s.paths)-1]
}

// fakeAnthropic streams a message in three timed chunks.
func fakeAnthropic(sn *seen, gap time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sn.add(r)
		io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"claude-opus-5-5"}]}`)
			return
		}
		if r.URL.Path == "/v1/messages/count_tokens" { // free, like the real endpoint
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"input_tokens":1234}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Request-Id", "req_test")
		f := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":1000000,\"cache_read_input_tokens\":0,\"cache_creation_input_tokens\":0,\"output_tokens\":1}}}\n\n")
		f.Flush()
		time.Sleep(gap)
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
		f.Flush()
		time.Sleep(gap)
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":1000000}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
}

func fakeOpenAI(sn *seen) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sn.add(r)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-6.2-astra\",\"usage\":{\"input_tokens\":200000,\"input_tokens_details\":{\"cached_tokens\":100000},\"output_tokens\":10000}}}\n\n")
	}))
}

type env struct {
	srv          *Server
	ts           *httptest.Server
	ant, oai     *seen
	clientTok    string
	adminTok     string
	antSecret    string
	fableSecret  string
	oaiSecret    string
	cleanupFuncs []func()
}

func setup(t *testing.T, gap time.Duration) *env {
	t.Helper()
	t.Setenv("CAP_HOME", t.TempDir())
	e := &env{ant: &seen{}, oai: &seen{}, antSecret: "sk-ant-real-aaaaaaaaaaaaaaaaaaaa", fableSecret: "sk-ant-fable-bbbbbbbbbbbbbbbbbbb", oaiSecret: "sk-proj-real-cccccccccccccccccccc"}
	fa, fo := fakeAnthropic(e.ant, gap), fakeOpenAI(e.oai)
	t.Cleanup(fa.Close)
	t.Cleanup(fo.Close)
	srv, err := New(Config{Addr: "127.0.0.1:0", AnthropicUpstream: fa.URL, OpenAIUpstream: fo.URL, Calendar: report.Calendar{Loc: time.UTC, FiscalStart: time.February}})
	if err != nil {
		t.Fatal(err)
	}
	err = srv.keys.Update(func(d *keystore.Data) error {
		now := time.Now()
		d.Keys = []keystore.Key{
			{ID: "ant-main", Provider: keystore.Anthropic, Label: "main", Secret: e.antSecret, CreatedAt: now, UpdatedAt: now},
			{ID: "ant-fable", Provider: keystore.Anthropic, Label: "fable", Secret: e.fableSecret, CreatedAt: now, UpdatedAt: now},
			{ID: "oai-main", Provider: keystore.OpenAI, Label: "oai", Secret: e.oaiSecret, CreatedAt: now, UpdatedAt: now},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d := srv.keys.Data()
	e.clientTok, e.adminTok = d.Clients[0].Token, d.AdminToken
	e.srv = srv
	e.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(func() { e.ts.Close(); srv.db.Close() })
	return e
}

func (e *env) do(t *testing.T, method, path string, hdr map[string]string, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, e.ts.URL+path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// settle waits until every answer is recorded, which happens just after it was delivered.
func (e *env) settle() {
	for i := 0; i < 300 && e.srv.proxy.Inflight() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	e.srv.db.Flush(3 * time.Second)
}

func (e *env) rows(t *testing.T) []store.Record {
	t.Helper()
	e.settle()
	rows, err := e.srv.db.Recent(t.Context(), 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestManagedStreamingKeySwapAndCost(t *testing.T) {
	e := setup(t, 300*time.Millisecond)
	start := time.Now()
	resp := e.do(t, "POST", "/anthropic/v1/messages?beta=true", map[string]string{
		"X-Api-Key": e.clientTok, "Authorization": "Bearer " + e.clientTok, "User-Agent": "claude-cli/2.1.332 (external, cli)",
		"X-Cap-Cwd": url.QueryEscape(`C:\Users\me\proj`), "X-Cap-Run": "run123", "X-Claude-Code-Session-Id": "sess-1", "Accept-Encoding": "gzip",
	}, `{"model":"claude-opus-5-5","stream":true}`)
	defer resp.Body.Close()
	buf := make([]byte, 4096)
	n, _ := resp.Body.Read(buf)
	firstByte := time.Since(start)
	if !strings.Contains(string(buf[:n]), "message_start") {
		t.Fatalf("first chunk: %q", buf[:n])
	}
	if firstByte > 250*time.Millisecond {
		t.Fatalf("stream was buffered: first chunk after %v", firstByte)
	}
	rest, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(rest), "message_stop") {
		t.Fatalf("missing tail: %q", rest)
	}
	h, p := e.ant.last()
	if h.Get("X-Api-Key") != e.antSecret || h.Get("Authorization") != "" {
		t.Fatalf("upstream auth: x-api-key=%q auth=%q", h.Get("X-Api-Key"), h.Get("Authorization"))
	}
	for _, k := range []string{"X-Cap-Cwd", "X-Cap-Run", "X-Cap-Client"} {
		if h.Get(k) != "" {
			t.Fatalf("%s leaked upstream", k)
		}
	}
	if p != "/v1/messages?beta=true" {
		t.Fatalf("upstream path %q", p)
	}
	rows := e.rows(t)
	r := rows[0]
	if !r.Managed || r.KeyID != "ant-main" || r.Model != "claude-opus-5-5" || r.InputTokens != 1_000_000 || r.OutputTokens != 1_000_000 {
		t.Fatalf("row %+v", r)
	}
	if !r.Priced || math.Abs(r.CostUSD-24) > 1e-9 { // $4 in + $20 out
		t.Fatalf("cost %v priced %v note %q", r.CostUSD, r.Priced, r.PriceNote)
	}
	if r.Client != "claude-code" || r.ClientVersion != "2.1.332" || r.RunID != "run123" || r.SessionID != "sess-1" || r.Project != "proj" || !r.Streamed || r.UpstreamRequestID != "req_test" {
		t.Fatalf("metadata %+v", r)
	}
}

// Two Anthropic keys on separate budgets: the second pays once the first one's budget is
// used up, and when both are, the request is refused.
func TestNextKeyPaysWhenABudgetIsUsedUp(t *testing.T) {
	e := setup(t, 0)
	admin := map[string]string{"X-Cap-Admin": e.adminTok, "Content-Type": "application/json"}
	api := func(method, path, body string, want int) string {
		t.Helper()
		resp := e.do(t, method, path, admin, body)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
		}
		return string(b)
	}
	payer := func() string {
		t.Helper()
		resp := e.do(t, "POST", "/anthropic/v1/messages", map[string]string{"X-Api-Key": e.clientTok}, "{}")
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		e.srv.db.Flush(time.Second)
		if resp.StatusCode == http.StatusPaymentRequired {
			return string(b)
		}
		switch h, _ := e.ant.last(); h.Get("X-Api-Key") {
		case e.antSecret:
			return "ant-main"
		case e.fableSecret:
			return "ant-fable"
		}
		return "?"
	}
	paying := func() string {
		var v struct {
			Keys []keyView `json:"keys"`
		}
		json.Unmarshal([]byte(api("GET", "/api/keys", "", 200)), &v)
		out := ""
		for _, k := range v.Keys {
			if k.Paying && k.Provider == keystore.Anthropic {
				out += k.ID
			}
			if !k.Paying && k.WhyNot != "" {
				out += "(" + k.ID + " " + k.WhyNot + ")"
			}
		}
		return out
	}

	api("PUT", "/api/limits", `{"monthly_usd": 0.01}`, 200)
	api("POST", "/api/keys", `{"id":"ant-fable","new_budget":{"name":"Side","monthly_usd":0.01}}`, 200)
	if p := payer(); p != "ant-main" {
		t.Fatal(p)
	}
	if p := payer(); p != "ant-fable" { // one answer costs more than a cent
		t.Fatal(p)
	}
	if p := payer(); !strings.Contains(p, "Main, $") || !strings.Contains(p, "; Side, $") {
		t.Fatal(p)
	}
	if p := paying(); p != "(ant-main budget used up)(ant-fable budget used up)(oai-main budget used up)" {
		t.Fatal(p)
	}
	api("PUT", "/api/limits", `{"monthly_usd": 100, "budget": "side"}`, 200)
	if p := payer(); p != "ant-fable" {
		t.Fatal(p)
	}
	api("PUT", "/api/limits", `{"monthly_usd": null}`, 200)
	api("POST", "/api/keys", `{"id":"ant-fable","first":true}`, 200)
	if p := paying(); p != "ant-fable" {
		t.Fatal(p)
	}
	api("POST", "/api/keys", `{"id":"ant-fable","off":true}`, 200)
	if p := payer(); p != "ant-main" {
		t.Fatal(p)
	}

	// budgets with keys in them, and the last budget, can't be deleted
	api("DELETE", "/api/budgets/side", "", 409)
	api("POST", "/api/keys", `{"id":"ant-fable","budget":"main"}`, 200)
	api("DELETE", "/api/budgets/side", "", 200)
	api("DELETE", "/api/budgets/main", "", 409)
	api("POST", "/api/budgets", `{"id":"main","name":"Research"}`, 200)
	if b := api("GET", "/api/limits", "", 200); !strings.Contains(b, `"name": "Research"`) {
		t.Fatal(b)
	}
	for _, id := range []string{"ant-main", "ant-fable"} {
		api("DELETE", "/api/keys/"+id, "", 200)
	}
	resp := e.do(t, "POST", "/anthropic/v1/messages", map[string]string{"X-Api-Key": e.clientTok}, "{}")
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 401 || !strings.Contains(string(b), "No Anthropic API key is set up") {
		t.Fatalf("no key: %d %s", resp.StatusCode, b)
	}
}

func TestPassthroughKeepsCallersKey(t *testing.T) {
	e := setup(t, 0)
	e.do(t, "POST", "/anthropic/v1/messages", map[string]string{"X-Api-Key": "sk-ant-projects-own-key"}, "{}").Body.Close()
	if h, _ := e.ant.last(); h.Get("X-Api-Key") != "sk-ant-projects-own-key" {
		t.Fatalf("passthrough rewrote key: %q", h.Get("X-Api-Key"))
	}
	r := e.rows(t)[0]
	if r.Managed || r.KeyID != "" || r.KeyFP != keystore.Fingerprint("sk-ant-projects-own-key") {
		t.Fatalf("row %+v", r)
	}
}

func TestOpenAIManaged(t *testing.T) {
	e := setup(t, 0)
	resp := e.do(t, "POST", "/openai/v1/responses", map[string]string{"Authorization": "Bearer " + e.clientTok, "User-Agent": "codex_cli_rs/0.172.0 (Windows 10.0.26200; x86_64)"}, "{}")
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if h, p := e.oai.last(); h.Get("Authorization") != "Bearer "+e.oaiSecret || p != "/v1/responses" {
		t.Fatalf("openai upstream: %q %q", h.Get("Authorization"), p)
	}
	r := e.rows(t)[0]
	want := 0.1*8 + 0.1*0.4 + 0.01*40 // 100K uncached + 100K cached + 10K out, gpt-6.2-astra
	if r.Client != "codex" || r.ClientVersion != "0.172.0" || math.Abs(r.CostUSD-want) > 1e-9 || r.InputTokens != 100000 || r.CacheReadTokens != 100000 {
		t.Fatalf("row %+v want cost %v", r, want)
	}
}

func TestDashboardSecurity(t *testing.T) {
	e := setup(t, 0)
	check := func(name string, resp *http.Response, want int) {
		t.Helper()
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: status %d want %d", name, resp.StatusCode, want)
		}
	}
	check("overview no token", e.do(t, "GET", "/api/overview", nil, ""), 401)
	check("overview client token", e.do(t, "GET", "/api/overview", map[string]string{"Authorization": "Bearer " + e.clientTok}, ""), 401)
	check("overview admin", e.do(t, "GET", "/api/overview", map[string]string{"X-Cap-Admin": e.adminTok}, ""), 200)
	check("write without admin", e.do(t, "POST", "/api/keys", map[string]string{"Content-Type": "application/json"}, `{"provider":"openai","secret":"x"}`), 401)
	check("client token", e.do(t, "GET", "/api/status", map[string]string{"Authorization": "Bearer " + e.clientTok}, ""), 200)
	check("index", e.do(t, "GET", "/", nil, ""), 200)

	req, _ := http.NewRequest("GET", e.ts.URL+"/", nil)
	req.Host = "evil.example.com"
	resp, _ := http.DefaultClient.Do(req)
	check("rebinding host", resp, 403)

	// add a key through the API and confirm secrets never come back
	resp = e.do(t, "POST", "/api/keys", map[string]string{"X-Cap-Admin": e.adminTok, "Content-Type": "application/json"},
		`{"provider":"openai","label":"Side game","secret":"sk-proj-new-dddddddddddddddddddd","new_budget":{"name":"Side","monthly_usd":200}}`)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || strings.Contains(string(b), "dddddddddddd") || !strings.Contains(string(b), `"side-game"`) {
		t.Fatalf("add key: %d %s", resp.StatusCode, b)
	}
	var kv struct {
		Keys    []keyView       `json:"keys"`
		Budgets []limits.Status `json:"budgets"`
	}
	json.Unmarshal(b, &kv)
	if k := kv.Keys[len(kv.Keys)-1]; k.ID != "side-game" || k.Budget != "side" || len(kv.Budgets) != 2 || *kv.Budgets[1].LimitUSD != 200 {
		t.Fatalf("added key: %+v %+v", k, kv.Budgets)
	}
	resp = e.do(t, "POST", "/api/keys/oai-main/test", map[string]string{"X-Cap-Admin": e.adminTok}, "")
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `"ok": true`) {
		t.Fatalf("key test: %s", b)
	}
}

func TestLauncherRouteReplacesChatGPTCredential(t *testing.T) {
	e := setup(t, 0)
	launch := proxy.EncodeLaunch(proxy.Launch{Token: e.clientTok, Run: "runL", Cwd: `C:\dev\other-proj`, Client: "codex"})
	resp := e.do(t, "POST", "/c/"+launch+"/openai/v1/responses", map[string]string{
		"Authorization": "Bearer eyJhbGciOi.chatgpt-login-token", "Chatgpt-Account-Id": "acct-123", "User-Agent": "codex_cli_rs/0.172.0",
	}, "{}")
	io.ReadAll(resp.Body)
	resp.Body.Close()
	h, p := e.oai.last()
	if h.Get("Authorization") != "Bearer "+e.oaiSecret || h.Get("Chatgpt-Account-Id") != "" || p != "/v1/responses" {
		t.Fatalf("upstream got auth=%q acct=%q path=%q", h.Get("Authorization"), h.Get("Chatgpt-Account-Id"), p)
	}
	r := e.rows(t)[0]
	if r.RunID != "runL" || r.Client != "codex" || r.Project != "other-proj" || !r.Managed || r.KeyID != "oai-main" {
		t.Fatalf("row %+v", r)
	}
	bad := proxy.EncodeLaunch(proxy.Launch{Token: "cap_not_a_real_token_123456"})
	resp = e.do(t, "POST", "/c/"+bad+"/openai/v1/responses", nil, "{}")
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("invalid launch token: %d", resp.StatusCode)
	}
}

// wsServer upgrades and sends two Responses API completions on one connection.
func wsServer(t *testing.T, sn *seen) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sn.add(r)
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: x\r\n\r\n")
		for _, m := range []string{
			`{"type":"response.created","response":{"id":"w1","model":"gpt-6-luna"}}`,
			`{"type":"response.completed","response":{"id":"w1","model":"gpt-6-luna","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":0},"output_tokens":10}}}`,
			`{"type":"response.completed","response":{"id":"w2","model":"gpt-6-luna","usage":{"input_tokens":2000,"input_tokens_details":{"cached_tokens":1000},"output_tokens":20}}}`,
		} {
			brw.Write(append([]byte{0x81, 126, byte(len(m) >> 8), byte(len(m))}, m...))
		}
		brw.Write([]byte{0x88, 0})
		brw.Flush()
		time.Sleep(100 * time.Millisecond)
	}))
}

func TestWebSocketPassthroughRecordsEachResponse(t *testing.T) {
	e := setup(t, 0)
	ws := wsServer(t, e.oai)
	defer ws.Close()
	u, _ := url.Parse(ws.URL)
	e.srv.proxy.Upstreams[keystore.OpenAI] = u
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /openai/v1/responses HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Extensions: permessage-deflate\r\nAuthorization: Bearer %s\r\n\r\n", e.oaiSecret)
	got, _ := io.ReadAll(conn)
	if !strings.Contains(string(got), "101 Switching Protocols") || !strings.Contains(string(got), `"id":"w2"`) {
		t.Fatalf("client got %q", got)
	}
	h, _ := e.oai.last()
	if h.Get("Authorization") != "Bearer "+e.oaiSecret || h.Get("Sec-Websocket-Extensions") != "" {
		t.Fatalf("upgrade headers: auth=%q ext=%q", h.Get("Authorization"), h.Get("Sec-Websocket-Extensions"))
	}
	var billable []store.Record
	for _, r := range e.rows(t) {
		if r.Model != "" {
			billable = append(billable, r)
		}
	}
	if len(billable) != 2 || billable[0].ResponseID != "w2" || billable[1].ResponseID != "w1" || billable[0].CacheReadTokens != 1000 || billable[0].Managed {
		t.Fatalf("ws rows %+v", billable)
	}
}

func TestReplacingAKeySecretSplitsItsStats(t *testing.T) {
	e := setup(t, 0)
	call := func() {
		resp := e.do(t, "POST", "/anthropic/v1/messages", map[string]string{"X-Api-Key": e.clientTok}, "{}")
		io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	adminJSON := func(method, path, body string, out any) {
		t.Helper()
		resp := e.do(t, method, path, map[string]string{"X-Cap-Admin": e.adminTok, "Content-Type": "application/json"}, body)
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
		}
		json.NewDecoder(resp.Body).Decode(out)
	}
	call()
	newSecret := "sk-ant-replacement-zzzzzzzzzzzzzzzzZZZZ"
	var kv struct{}
	adminJSON("POST", "/api/keys", `{"id":"ant-main","secret":"`+newSecret+`"}`, &kv)
	call()
	call()
	if h, _ := e.ant.last(); h.Get("X-Api-Key") != newSecret {
		t.Fatal("replacement secret not used")
	}
	e.settle()

	var series struct {
		Groups []report.Group `json:"groups"`
	}
	adminJSON("GET", "/api/series?period=day&n=2&by=key", "", &series)
	got := map[string]int64{}
	for _, g := range series.Groups {
		got[g.Name] = g.Requests
	}
	if got["main …aaaa (retired)"] != 1 || got["main …ZZZZ"] != 2 || len(got) != 2 {
		t.Fatalf("per-secret groups: %v", got)
	}

	var keys struct {
		Keys []struct {
			ID       string `json:"id"`
			FP       string `json:"fp"`
			Requests int64  `json:"requests"`
		} `json:"keys"`
		Inactive []struct {
			Name     string `json:"name"`
			Kind     string `json:"kind"`
			Requests int64  `json:"requests"`
		} `json:"inactive"`
	}
	adminJSON("GET", "/api/keys", "", &keys)
	var newFP string
	for _, k := range keys.Keys {
		if k.ID == "ant-main" {
			newFP = k.FP
			if k.Requests != 2 {
				t.Fatalf("active key stats: %+v", k)
			}
		}
	}
	if len(keys.Inactive) != 1 || keys.Inactive[0].Kind != "retired" || keys.Inactive[0].Requests != 1 {
		t.Fatalf("inactive: %+v", keys.Inactive)
	}

	var filtered struct {
		Groups []report.Group `json:"groups"`
	}
	adminJSON("GET", "/api/series?period=day&n=2&by=model&key="+newFP, "", &filtered)
	if len(filtered.Groups) != 1 || filtered.Groups[0].Requests != 2 {
		t.Fatalf("key filter: %+v", filtered.Groups)
	}
}

func TestMonthlyLimitIsAHardCutoff(t *testing.T) {
	e := setup(t, 0)
	admin := map[string]string{"X-Cap-Admin": e.adminTok, "Content-Type": "application/json"}
	putLimit := func(body string) int {
		resp := e.do(t, "PUT", "/api/limits", admin, body)
		resp.Body.Close()
		return resp.StatusCode
	}
	call := func(path string, hdr map[string]string) (int, string) {
		resp := e.do(t, "POST", path, hdr, "{}")
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	mine := map[string]string{"X-Api-Key": e.clientTok}
	if putLimit(`{"monthly_usd": -5}`) != 400 {
		t.Fatal("negative limit accepted")
	}
	if putLimit(`{"monthly_usd": 30}`) != 200 {
		t.Fatal("set limit")
	}
	// each fake Opus call costs $24 (1M in + 1M out): two pass, the third is refused
	for i := 0; i < 2; i++ {
		if st, b := call("/anthropic/v1/messages", mine); st != 200 {
			t.Fatalf("call %d: %d %s", i, st, b)
		}
	}
	before := len(e.ant.paths)
	st, body := call("/anthropic/v1/messages", mine)
	if st != 402 || !strings.Contains(body, `"billing_error"`) || !strings.Contains(body, "$48.00 of $30.00 spent") {
		t.Fatalf("anthropic over limit: %d %s", st, body)
	}
	st, body = call("/openai/v1/responses", map[string]string{"Authorization": "Bearer " + e.clientTok})
	if st != 400 || !strings.Contains(body, "Monthly API budget reached") {
		t.Fatalf("openai over limit: %d %s", st, body)
	}
	launch := proxy.EncodeLaunch(proxy.Launch{Token: e.clientTok})
	if st, _ = call("/c/"+launch+"/openai/v1/responses", nil); st != 400 {
		t.Fatalf("launcher route over limit: %d", st)
	}
	// not blocked: token counting, model listing, and callers' own keys
	if st, _ = call("/anthropic/v1/messages/count_tokens", mine); st != 200 {
		t.Fatalf("count_tokens blocked: %d", st)
	}
	resp := e.do(t, "GET", "/anthropic/v1/models", mine, "")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("models list blocked: %d", resp.StatusCode)
	}
	if st, _ = call("/anthropic/v1/messages", map[string]string{"X-Api-Key": "sk-ant-their-own-key-eeeeeeeeeeee"}); st != 200 {
		t.Fatalf("passthrough blocked: %d", st)
	}
	if got := len(e.ant.paths) - before; got != 3 { // count_tokens + models + passthrough only
		t.Fatalf("blocked requests reached upstream: %d forwarded", got)
	}
	// what pays is decided per request, so no WebSockets on a budget
	conn, _ := net.Dial("tcp", strings.TrimPrefix(e.ts.URL, "http://"))
	fmt.Fprintf(conn, "GET /openai/v1/responses HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer %s\r\n\r\n", e.clientTok)
	line := make([]byte, 64)
	n, _ := conn.Read(line)
	conn.Close()
	if !strings.Contains(string(line[:n]), " 426 ") {
		t.Fatalf("ws upgrade: %q", line[:n])
	}
	// raising the limit applies to the very next request; clearing removes it
	putLimit(`{"monthly_usd": 100}`)
	if st, _ = call("/anthropic/v1/messages", mine); st != 200 {
		t.Fatalf("after raise: %d", st)
	}
	putLimit(`{"monthly_usd": null}`)
	var lim struct {
		Limit *float64 `json:"limit_usd"`
		Spent float64  `json:"spent_usd"`
	}
	resp = e.do(t, "GET", "/api/limits", admin, "")
	json.NewDecoder(resp.Body).Decode(&lim)
	resp.Body.Close()
	if lim.Limit != nil || math.Abs(lim.Spent-72) > 1e-6 {
		t.Fatalf("cleared limit: %+v", lim)
	}
}
