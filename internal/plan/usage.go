package plan

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

// Login is what cap reads from a CLI's login file. cap never writes that file and never
// renews a token: the CLI that owns the login does both.
type Login struct {
	Token        string
	AccountID    string // ChatGPT only
	Plan         string
	Expires      time.Time // of the access token
	SignInBefore time.Time // end of the login itself (Claude); zero = unknown
}

// Problems reading a login.
var (
	ErrNoLogin = errors.New("not signed in")
	ErrAPIKey  = errors.New("signed in with an API key, which has no plan limits")
)

// LoginFile is the file a tool keeps its login in.
func LoginFile(tool, dir string) string {
	if tool == keystore.ToolCodex {
		return filepath.Join(dir, "auth.json")
	}
	return filepath.Join(dir, ".credentials.json")
}

var tierRe = regexp.MustCompile(`max_(\d+x)`)

// ReadLogin reads a login file.
func ReadLogin(tool, dir string) (Login, error) {
	b, err := readShared(LoginFile(tool, dir))
	if errors.Is(err, os.ErrNotExist) {
		return Login{}, ErrNoLogin
	}
	if err != nil {
		return Login{}, err
	}
	if tool == keystore.ToolCodex {
		var f struct {
			APIKey *string `json:"OPENAI_API_KEY"`
			Tokens *struct {
				Access  string `json:"access_token"`
				Account string `json:"account_id"`
			} `json:"tokens"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			return Login{}, fmt.Errorf("unreadable login file")
		}
		if f.Tokens == nil || f.Tokens.Access == "" {
			if f.APIKey != nil && *f.APIKey != "" {
				return Login{}, ErrAPIKey
			}
			return Login{}, ErrNoLogin
		}
		return Login{Token: f.Tokens.Access, AccountID: f.Tokens.Account, Expires: jwtExpiry(f.Tokens.Access)}, nil
	}
	var f struct {
		OAuth *struct {
			Access  string  `json:"accessToken"`
			Expires float64 `json:"expiresAt"`
			Ends    float64 `json:"refreshTokenExpiresAt"`
			Type    string  `json:"subscriptionType"`
			Tier    string  `json:"rateLimitTier"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return Login{}, fmt.Errorf("unreadable login file")
	}
	if f.OAuth == nil || f.OAuth.Access == "" {
		return Login{}, ErrNoLogin
	}
	l := Login{Token: f.OAuth.Access, Plan: PlanName(f.OAuth.Type)}
	if m := tierRe.FindStringSubmatch(f.OAuth.Tier); m != nil {
		l.Plan = "Max " + m[1]
	}
	if f.OAuth.Expires > 0 {
		l.Expires = time.UnixMilli(int64(f.OAuth.Expires))
	}
	if f.OAuth.Ends > 0 {
		l.SignInBefore = time.UnixMilli(int64(f.OAuth.Ends))
	}
	return l, nil
}

func jwtExpiry(tok string) time.Time {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return time.Time{}
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}
	}
	var c struct {
		Exp float64 `json:"exp"`
	}
	if json.Unmarshal(b, &c) != nil || c.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(int64(c.Exp), 0)
}

// HTTPError is a refused usage request.
type HTTPError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// Endpoints are the usage endpoints, replaceable in tests.
type Endpoints struct{ Claude, Codex string }

// DefaultEndpoints are the ones the CLIs use for their own /usage and /status screens.
var DefaultEndpoints = Endpoints{
	Claude: "https://api.anthropic.com/api/oauth/usage",
	Codex:  "https://chatgpt.com/backend-api/wham/usage",
}

// Fetch asks the provider how much of a subscription is used.
func Fetch(ctx context.Context, c *http.Client, ep Endpoints, tool string, l Login) (Reading, error) {
	url := ep.Claude
	if tool == keystore.ToolCodex {
		url = ep.Codex
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return Reading{}, err
	}
	req.Header.Set("Authorization", "Bearer "+l.Token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cap-usage")
	if tool == keystore.ToolCodex {
		if l.AccountID != "" {
			req.Header.Set("ChatGPT-Account-Id", l.AccountID)
		}
	} else {
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	}
	start := time.Now()
	resp, err := c.Do(req)
	if err != nil {
		return Reading{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return Reading{}, &HTTPError{Status: resp.StatusCode, RetryAfter: RetryAfter(resp.Header, start)}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return Reading{}, err
	}
	if tool == keystore.ToolCodex {
		return ParseCodexUsage(b, start)
	}
	return ParseClaudeUsage(b, start)
}

type money struct {
	Minor    *float64 `json:"amount_minor"`
	Currency string   `json:"currency"`
	Exponent int      `json:"exponent"`
}

func (m *money) value() (float64, bool) {
	if m == nil || m.Minor == nil || m.Exponent < 0 || m.Exponent > 6 {
		return 0, false
	}
	return *m.Minor / math.Pow10(m.Exponent), true
}

type claudeSpan struct {
	Util    *float64 `json:"utilization"`
	Precise *float64 `json:"utilization_precise"`
	Reset   string   `json:"resets_at"`
}

// ParseClaudeUsage reads GET /api/oauth/usage.
func ParseClaudeUsage(b []byte, start time.Time) (Reading, error) {
	var d struct {
		FiveHour *claudeSpan `json:"five_hour"`
		SevenDay *claudeSpan `json:"seven_day"`
		Opus     *claudeSpan `json:"seven_day_opus"`
		Sonnet   *claudeSpan `json:"seven_day_sonnet"`
		Limits   []struct {
			Kind     string   `json:"kind"`
			Group    string   `json:"group"`
			Percent  *float64 `json:"percent"`
			Precise  *float64 `json:"percent_precise"`
			Severity string   `json:"severity"`
			Reset    string   `json:"resets_at"`
			Scope    *struct {
				Model *struct {
					Name string `json:"display_name"`
				} `json:"model"`
			} `json:"scope"`
		} `json:"limits"`
		Extra *struct {
			Enabled bool     `json:"is_enabled"`
			Limit   *float64 `json:"monthly_limit"`
			Used    *float64 `json:"used_credits"`
			Places  *int     `json:"decimal_places"`
			Curr    string   `json:"currency"`
			Reason  string   `json:"disabled_reason"`
			Reached bool     `json:"spend_limit_reached"`
			CanPay  string   `json:"credits_can_pay"`
		} `json:"extra_usage"`
		Spend *struct {
			Used  *money `json:"used"`
			Limit *money `json:"limit"`
		} `json:"spend"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return Reading{}, fmt.Errorf("unexpected usage reply: %w", err)
	}
	r := Reading{Start: start, Full: true}
	seen := map[string]bool{}
	add := func(id, label, match string, pct float64, sev, reset string) {
		if seen[id] {
			return
		}
		seen[id] = true
		if sev == "" {
			sev = severity(pct)
		}
		r.Windows = append(r.Windows, Window{ID: id, Label: label, Match: match, Used: pct, Severity: sev, Reset: parseReset(reset), Seen: start})
	}
	for _, l := range d.Limits {
		pct := l.Precise
		if pct == nil {
			pct = l.Percent
		}
		if pct == nil {
			continue
		}
		name := ""
		if l.Scope != nil && l.Scope.Model != nil {
			name = strings.TrimSpace(l.Scope.Model.Name)
		}
		switch {
		case l.Kind == "session":
			add("5h", "5-hour", "", *pct, l.Severity, l.Reset)
		case l.Kind == "weekly_all":
			add("7d", "Weekly, all models", "", *pct, l.Severity, l.Reset)
		case name != "":
			add("model:"+Family(name), "Weekly, "+name, Family(name), *pct, l.Severity, l.Reset)
		default: // something new: show it, never let it block
			add(l.Kind, title(strings.ReplaceAll(l.Kind, "_", " ")), "-", *pct, l.Severity, l.Reset)
		}
	}
	span := func(s *claudeSpan, id, label, match string) {
		if s == nil || s.Util == nil {
			return
		}
		pct := *s.Util
		if s.Precise != nil {
			pct = *s.Precise
		}
		add(id, label, match, pct, "", s.Reset)
	}
	span(d.FiveHour, "5h", "5-hour", "")
	span(d.SevenDay, "7d", "Weekly, all models", "")
	span(d.Opus, "model:opus", "Weekly, Opus", "opus")
	span(d.Sonnet, "model:sonnet", "Weekly, Sonnet", "sonnet")

	p := &Paid{Known: d.Extra != nil, Seen: start}
	if x := d.Extra; x != nil {
		p.Enabled, p.Reason, p.Currency = x.Enabled, x.Reason, x.Curr
		div := 100.0
		if x.Places != nil && *x.Places >= 0 && *x.Places <= 6 {
			div = math.Pow10(*x.Places)
		}
		if x.Used != nil {
			p.Used = *x.Used / div
		}
		if x.Limit != nil {
			p.Limit, p.HasLimit = *x.Limit/div, true
		}
		p.CanPay = x.Enabled && !x.Reached && x.CanPay != "no" && !(p.HasLimit && p.Used >= p.Limit)
	}
	if s := d.Spend; s != nil && p.Enabled {
		if v, ok := s.Used.value(); ok {
			p.Used = v
		}
		if v, ok := s.Limit.value(); ok {
			p.Limit, p.HasLimit = v, true
		}
	}
	r.Paid = p
	return r, nil
}

type codexLimit struct {
	Allowed   *bool      `json:"allowed"`
	Reached   bool       `json:"limit_reached"`
	Primary   *codexSpan `json:"primary_window"`
	Secondary *codexSpan `json:"secondary_window"`
}

type codexSpan struct {
	Used    float64 `json:"used_percent"`
	Seconds float64 `json:"limit_window_seconds"`
	After   float64 `json:"reset_after_seconds"`
	At      float64 `json:"reset_at"`
}

func (s *codexSpan) window(family, name string, start time.Time) (Window, bool) {
	if s == nil || s.Seconds <= 0 {
		return Window{}, false
	}
	var reset time.Time
	switch {
	case s.At > 0:
		reset = time.Unix(int64(s.At), 0)
	case s.After > 0:
		reset = start.Add(time.Duration(s.After) * time.Second)
	}
	return codexWindow(family, name, s.Used, s.Seconds/60, reset, start), true
}

// ParseCodexUsage reads GET /backend-api/wham/usage.
func ParseCodexUsage(b []byte, start time.Time) (Reading, error) {
	var d struct {
		Plan       string          `json:"plan_type"`
		Rate       *codexLimit     `json:"rate_limit"`
		Review     *codexLimit     `json:"code_review_rate_limit"`
		Additional json.RawMessage `json:"additional_rate_limits"`
		Models     map[string]struct {
			Available   *bool           `json:"available"`
			AvailableAt json.RawMessage `json:"available_at"`
		} `json:"model_usage"`
		Credits *struct {
			Has       bool   `json:"has_credits"`
			Unlimited bool   `json:"unlimited"`
			Reached   bool   `json:"overage_limit_reached"`
			Balance   string `json:"balance"`
		} `json:"credits"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return Reading{}, fmt.Errorf("unexpected usage reply: %w", err)
	}
	r := Reading{Start: start, Full: true, Plan: PlanName(d.Plan)}
	add := func(l *codexLimit, family, name string) {
		if l == nil {
			return
		}
		first := len(r.Windows)
		full := false
		for _, s := range []*codexSpan{l.Primary, l.Secondary} {
			if w, ok := s.window(family, name, start); ok {
				full = full || w.Used >= 100
				r.Windows = append(r.Windows, w)
			}
		}
		// "Limit reached" with no full window: the fullest one is the culprit.
		if l.Reached && !full && len(r.Windows) > first {
			top := first
			for i := first; i < len(r.Windows); i++ {
				if r.Windows[i].Used > r.Windows[top].Used {
					top = i
				}
			}
			r.Windows[top].Rejected, r.Windows[top].Severity = true, "critical"
		}
	}
	add(d.Rate, "", "")
	add(d.Review, "code-review", "")
	type extra struct {
		Name    string      `json:"limit_name"`
		Feature string      `json:"metered_feature"`
		Rate    *codexLimit `json:"rate_limit"`
	}
	var list []extra
	if json.Unmarshal(d.Additional, &list) != nil {
		var m map[string]extra
		if json.Unmarshal(d.Additional, &m) == nil {
			for k, e := range m {
				if e.Name == "" {
					e.Name = k
				}
				list = append(list, e)
			}
		}
	}
	for _, e := range list {
		fam := e.Feature
		if fam == "" {
			fam = strings.ReplaceAll(strings.ToLower(e.Name), " ", "-")
		}
		add(e.Rate, fam, e.Name)
	}
	for model, m := range d.Models {
		if m.Available == nil || *m.Available {
			continue
		}
		name := Family(model)
		if !isWord(name) { // gpt-6 being out says nothing about gpt-6-astra
			name = strings.ToLower(model)
		}
		w := Window{ID: "model:" + name, Label: title(name) + " limit", Match: name, Used: 100, Rejected: true, Severity: "critical", Seen: start}
		var n float64
		var s string
		if json.Unmarshal(m.AvailableAt, &n) == nil && n > 0 {
			w.Reset = time.Unix(int64(n), 0)
		} else if json.Unmarshal(m.AvailableAt, &s) == nil {
			w.Reset = parseReset(s)
		}
		r.Windows = append(r.Windows, w)
	}
	if c := d.Credits; c != nil {
		r.Paid = codexPaid(c.Has, c.Unlimited, c.Reached, c.Balance, start)
	}
	return r, nil
}
