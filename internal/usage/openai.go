package usage

import (
	"bytes"
	"encoding/json"
	"strings"
)

// oaUsage covers both the Responses API (input_tokens/output_tokens) and Chat
// Completions (prompt_tokens/completion_tokens) usage objects.
type oaUsage struct {
	InputTokens             *int64         `json:"input_tokens"`
	OutputTokens            *int64         `json:"output_tokens"`
	InputTokensDetails      map[string]any `json:"input_tokens_details"`
	OutputTokensDetails     map[string]any `json:"output_tokens_details"`
	PromptTokens            *int64         `json:"prompt_tokens"`
	CompletionTokens        *int64         `json:"completion_tokens"`
	PromptTokensDetails     map[string]any `json:"prompt_tokens_details"`
	CompletionTokensDetails map[string]any `json:"completion_tokens_details"`
}

type oaResponse struct {
	ID          string          `json:"id"`
	Model       string          `json:"model"`
	ServiceTier string          `json:"service_tier"`
	Usage       json.RawMessage `json:"usage"`
	Output      []struct {
		Type string `json:"type"`
	} `json:"output"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type openaiHandler struct {
	u     Usage
	found bool
}

func (h *openaiHandler) wants(ev string, data []byte) bool {
	switch ev {
	case "response.completed", "response.incomplete", "response.failed", "response.created", "error":
		return true
	case "":
		// Chat Completions streams and WebSocket messages carry no event names;
		// only decode the few messages that can hold identity, usage or errors.
		for _, needle := range openaiNeedles {
			if bytes.Contains(data, needle) {
				return true
			}
		}
	}
	return false
}

var openaiNeedles = [][]byte{
	[]byte(`"response.completed"`), []byte(`"response.incomplete"`), []byte(`"response.failed"`),
	[]byte(`"response.created"`), []byte(`"usage":{`), []byte(`"usage": {`), []byte(`"type":"error"`), []byte(`"error":{`),
}

func (h *openaiHandler) event(_ string, data []byte) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return
	}
	var e struct {
		Type     string          `json:"type"`
		Response *oaResponse     `json:"response"`
		ID       string          `json:"id"`
		Model    string          `json:"model"`
		Usage    json.RawMessage `json:"usage"`
		Message  string          `json:"message"`
		Code     string          `json:"code"`
		Error    *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &e) != nil {
		return
	}
	switch {
	case e.Response != nil:
		h.fromResponse(e.Response)
	case e.Type == "error":
		msg := e.Message
		if e.Error != nil {
			msg = e.Error.Code + ": " + e.Error.Message
		} else if e.Code != "" {
			msg = e.Code + ": " + msg
		}
		h.u.Error = msg
	case isUsage(e.Usage):
		h.u.Complete = true
		if e.Model != "" {
			h.u.Model = e.Model
		}
		if e.ID != "" {
			h.u.ResponseID = e.ID
		}
		h.setUsage(e.Usage)
	}
}

func (h *openaiHandler) body(data []byte) {
	var r oaResponse
	if json.Unmarshal(data, &r) != nil {
		return
	}
	h.fromResponse(&r)
}

func (h *openaiHandler) fromResponse(r *oaResponse) {
	if isUsage(r.Usage) {
		h.u.Complete = true // terminal events (completed/incomplete/failed) carry usage
	}
	if r.ID != "" {
		h.u.ResponseID = r.ID
	}
	if r.Model != "" {
		h.u.Model = r.Model
	}
	if r.ServiceTier != "" {
		h.u.ServiceTier = r.ServiceTier
	}
	if r.Error != nil && r.Error.Message != "" {
		h.u.Error = r.Error.Code + ": " + r.Error.Message
	}
	if n := countWebSearches(r); n > 0 {
		h.u.WebSearchRequests = n
	}
	if isUsage(r.Usage) {
		h.setUsage(r.Usage)
	}
}

func countWebSearches(r *oaResponse) int64 {
	var n int64
	for _, o := range r.Output {
		if o.Type == "web_search_call" {
			n++
		}
	}
	return n
}

func isUsage(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 1 && t[0] == '{'
}

func detail(m map[string]any, key string) int64 {
	if v, ok := m[key].(float64); ok {
		return int64(v)
	}
	return 0
}

func (h *openaiHandler) setUsage(raw json.RawMessage) {
	var u oaUsage
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	in, out := u.InputTokens, u.OutputTokens
	inDet, outDet := u.InputTokensDetails, u.OutputTokensDetails
	if in == nil && u.PromptTokens != nil {
		in, inDet = u.PromptTokens, u.PromptTokensDetails
	}
	if out == nil && u.CompletionTokens != nil {
		out, outDet = u.CompletionTokens, u.CompletionTokensDetails
	}
	if in == nil && out == nil {
		return
	}
	h.found = true
	cached := detail(inDet, "cached_tokens")
	// Observed shape (2026-11): "cache_write_tokens": N, "cache_write_tokens_details":
	// {"ttl_30m_tokens": a, "ttl_12h_tokens": b}. 30m writes bill at the base write
	// rate, 12h writes at the extended rate.
	var cw5, cw1h int64
	total := detail(inDet, "cache_write_tokens")
	if d, ok := inDet["cache_write_tokens_details"].(map[string]any); ok {
		for k := range d {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "12h") || strings.Contains(lk, "24h") || strings.Contains(lk, "extended") {
				cw1h += detail(d, k)
			} else {
				cw5 += detail(d, k)
			}
		}
		if rest := total - cw5 - cw1h; rest > 0 {
			cw5 += rest
		}
	} else {
		cw5 = total
	}
	// OpenAI reports cached (and cache-write) tokens as subsets of input_tokens.
	h.u.InputTokens = nonNeg(deref(in) - cached - cw5 - cw1h)
	h.u.CacheReadTokens = cached
	h.u.CacheWrite5mTokens = cw5
	h.u.CacheWrite1hTokens = cw1h
	h.u.OutputTokens = deref(out)
	h.u.ReasoningTokens = detail(outDet, "reasoning_tokens")
	h.u.Raw = string(raw)
}

func (h *openaiHandler) result() Usage {
	u := h.u
	u.Found = h.found
	return u
}
