package usage

import (
	"bytes"
	"encoding/json"
)

// antUsage mirrors the Messages API usage object. Pointers distinguish "absent"
// from zero so message_delta only overrides the fields it actually carries.
type antUsage struct {
	InputTokens              *int64 `json:"input_tokens,omitempty"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens,omitempty"`
	CacheCreation            *struct {
		Ephemeral5m *int64 `json:"ephemeral_5m_input_tokens,omitempty"`
		Ephemeral1h *int64 `json:"ephemeral_1h_input_tokens,omitempty"`
	} `json:"cache_creation,omitempty"`
	OutputTokens  *int64 `json:"output_tokens,omitempty"`
	ServerToolUse *struct {
		WebSearchRequests *int64 `json:"web_search_requests,omitempty"`
		WebFetchRequests  *int64 `json:"web_fetch_requests,omitempty"`
	} `json:"server_tool_use,omitempty"`
	ServiceTier  *string `json:"service_tier,omitempty"`
	Speed        *string `json:"speed,omitempty"`
	InferenceGeo *string `json:"inference_geo,omitempty"`
}

type antError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type anthropicHandler struct {
	u     Usage
	raw   antUsage
	found bool
}

func (h *anthropicHandler) wants(ev string, data []byte) bool {
	switch ev {
	case "message_start", "message_delta", "error":
		return true
	case "":
		return bytes.Contains(data, []byte(`"message_start"`)) ||
			bytes.Contains(data, []byte(`"message_delta"`)) ||
			bytes.Contains(data, []byte(`"error"`))
	}
	return false
}

func (h *anthropicHandler) event(_ string, data []byte) {
	var e struct {
		Type    string `json:"type"`
		Message *struct {
			ID    string    `json:"id"`
			Model string    `json:"model"`
			Usage *antUsage `json:"usage"`
		} `json:"message"`
		Usage *antUsage `json:"usage"`
		Error *antError `json:"error"`
	}
	if json.Unmarshal(data, &e) != nil {
		return
	}
	switch e.Type {
	case "message_start":
		if e.Message != nil {
			h.u.ResponseID, h.u.Model = e.Message.ID, e.Message.Model
			h.merge(e.Message.Usage)
		}
	case "message_delta":
		h.merge(e.Usage)
		h.u.Complete = true // final usage for the message
	case "error":
		if e.Error != nil {
			h.u.Error = e.Error.Type + ": " + e.Error.Message
		}
	}
}

func (h *anthropicHandler) body(data []byte) {
	var m struct {
		Type  string    `json:"type"`
		ID    string    `json:"id"`
		Model string    `json:"model"`
		Usage *antUsage `json:"usage"`
		Error *antError `json:"error"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	if m.Type == "error" && m.Error != nil {
		h.u.Error = m.Error.Type + ": " + m.Error.Message
		return
	}
	if m.Usage != nil && m.Model != "" {
		h.u.ResponseID, h.u.Model = m.ID, m.Model
		h.merge(m.Usage)
	}
}

func (h *anthropicHandler) merge(a *antUsage) {
	if a == nil {
		return
	}
	h.found = true
	r := &h.raw
	if a.InputTokens != nil {
		r.InputTokens = a.InputTokens
	}
	if a.CacheCreationInputTokens != nil {
		r.CacheCreationInputTokens = a.CacheCreationInputTokens
	}
	if a.CacheReadInputTokens != nil {
		r.CacheReadInputTokens = a.CacheReadInputTokens
	}
	if a.CacheCreation != nil {
		r.CacheCreation = a.CacheCreation
	}
	if a.OutputTokens != nil {
		r.OutputTokens = a.OutputTokens
	}
	if a.ServerToolUse != nil {
		r.ServerToolUse = a.ServerToolUse
	}
	if a.ServiceTier != nil {
		r.ServiceTier = a.ServiceTier
	}
	if a.Speed != nil {
		r.Speed = a.Speed
	}
	if a.InferenceGeo != nil {
		r.InferenceGeo = a.InferenceGeo
	}
}

func (h *anthropicHandler) result() Usage {
	u := h.u
	if !h.found {
		return u
	}
	r := h.raw
	u.Found = true
	u.InputTokens = deref(r.InputTokens)
	u.CacheReadTokens = deref(r.CacheReadInputTokens)
	u.OutputTokens = deref(r.OutputTokens)
	cw := deref(r.CacheCreationInputTokens)
	if r.CacheCreation != nil {
		u.CacheWrite5mTokens = deref(r.CacheCreation.Ephemeral5m)
		u.CacheWrite1hTokens = deref(r.CacheCreation.Ephemeral1h)
		if rest := cw - u.CacheWrite5mTokens - u.CacheWrite1hTokens; rest > 0 {
			u.CacheWrite5mTokens += rest
		}
	} else {
		u.CacheWrite5mTokens = cw
	}
	if r.ServerToolUse != nil {
		u.WebSearchRequests = deref(r.ServerToolUse.WebSearchRequests)
		u.WebFetchRequests = deref(r.ServerToolUse.WebFetchRequests)
	}
	if r.ServiceTier != nil {
		u.ServiceTier = *r.ServiceTier
	}
	if r.Speed != nil {
		u.Speed = *r.Speed
	}
	if r.InferenceGeo != nil {
		u.InferenceGeo = *r.InferenceGeo
	}
	if b, err := json.Marshal(r); err == nil {
		u.Raw = string(b)
	}
	return u
}
