package usage

import (
	"strings"
	"testing"
)

// feed writes s in awkward chunk sizes to exercise line reassembly.
func feed(p Parser, s string, chunk int) Usage {
	for len(s) > 0 {
		n := min(chunk, len(s))
		p.Write([]byte(s[:n]))
		s = s[n:]
	}
	return p.Result()
}

const anthropicStream = "event: message_start\r\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","usage":{"input_tokens":12,"cache_creation_input_tokens":3000,"cache_read_input_tokens":45000,"cache_creation":{"ephemeral_5m_input_tokens":1000,"ephemeral_1h_input_tokens":2000},"output_tokens":1,"service_tier":"standard","speed":"standard","inference_geo":"global"}}}` + "\r\n\r\n" +
	"event: ping\ndata: {\"type\":\"ping\"}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello \\\"usage\\\":{\"}}\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":321,"server_tool_use":{"web_search_requests":2}}}` + "\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func TestAnthropicSSE(t *testing.T) {
	for _, chunk := range []int{1, 7, 64, 1 << 20} {
		u := feed(NewParser("anthropic", "text/event-stream; charset=utf-8"), anthropicStream, chunk)
		if !u.Found || u.Model != "claude-opus-5-5" || u.ResponseID != "msg_1" {
			t.Fatalf("chunk %d: bad identity %+v", chunk, u)
		}
		if u.InputTokens != 12 || u.CacheReadTokens != 45000 || u.CacheWrite5mTokens != 1000 || u.CacheWrite1hTokens != 2000 || u.OutputTokens != 321 {
			t.Fatalf("chunk %d: bad tokens %+v", chunk, u)
		}
		if u.WebSearchRequests != 2 || u.InferenceGeo != "global" || u.Speed != "standard" {
			t.Fatalf("chunk %d: bad extras %+v", chunk, u)
		}
		if !strings.Contains(u.Raw, `"output_tokens":321`) || !u.Complete {
			t.Fatalf("raw not final / incomplete: %s", u.Raw)
		}
	}
	// a stream cut after message_start is found but not complete
	cut := anthropicStream[:strings.Index(anthropicStream, "event: ping")]
	if u := feed(NewParser("anthropic", "text/event-stream"), cut, 32); !u.Found || u.Complete {
		t.Fatalf("truncated stream: %+v", u)
	}
}

func TestAnthropicNoCacheBreakdown(t *testing.T) {
	body := `{"id":"msg_2","type":"message","model":"claude-haiku-5-5","usage":{"input_tokens":5,"cache_creation_input_tokens":700,"cache_read_input_tokens":0,"output_tokens":9}}`
	u := feed(NewParser("anthropic", "application/json"), body, 5)
	if u.CacheWrite5mTokens != 700 || u.CacheWrite1hTokens != 0 || u.OutputTokens != 9 {
		t.Fatalf("got %+v", u)
	}
}

func TestAnthropicErrorAndCountTokens(t *testing.T) {
	u := feed(NewParser("anthropic", "application/json"), `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`, 100)
	if u.Found || !strings.Contains(u.Error, "invalid x-api-key") {
		t.Fatalf("got %+v", u)
	}
	u = feed(NewParser("anthropic", "application/json"), `{"input_tokens":1234}`, 100)
	if u.Found {
		t.Fatalf("count_tokens must not be billable: %+v", u)
	}
	u = feed(NewParser("anthropic", "text/event-stream"), "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n", 3)
	if !strings.Contains(u.Error, "overloaded_error") {
		t.Fatalf("got %+v", u)
	}
}

const openaiStream = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra","status":"in_progress","usage":null}}` + "\n\n" +
	"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-6-astra-2026-09-01","service_tier":"default","output":[{"type":"reasoning"},{"type":"web_search_call"},{"type":"message"}],"usage":{"input_tokens":16147,"input_tokens_details":{"cached_tokens":7040},"output_tokens":500,"output_tokens_details":{"reasoning_tokens":120},"total_tokens":16647}}}` + "\n\n"

func TestOpenAIResponsesSSE(t *testing.T) {
	for _, chunk := range []int{1, 13, 1 << 20} {
		u := feed(NewParser("openai", "text/event-stream"), openaiStream, chunk)
		if !u.Found || u.Model != "gpt-6-astra-2026-09-01" || u.ResponseID != "resp_1" || u.ServiceTier != "default" {
			t.Fatalf("chunk %d: %+v", chunk, u)
		}
		if u.InputTokens != 16147-7040 || u.CacheReadTokens != 7040 || u.OutputTokens != 500 || u.ReasoningTokens != 120 || u.WebSearchRequests != 1 {
			t.Fatalf("chunk %d: tokens %+v", chunk, u)
		}
	}
}

func TestOpenAICacheWritesAndJSON(t *testing.T) {
	// Shape observed from the live API (2026-11), with a 12h split added.
	body := `{"id":"resp_2","object":"response","model":"gpt-6.2-astra","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200,"cache_write_tokens":400,"cache_write_tokens_details":{"ttl_30m_tokens":300,"ttl_12h_tokens":100}},"output_tokens":10}}`
	u := feed(NewParser("openai", "application/json"), body, 9)
	if u.InputTokens != 400 || u.CacheReadTokens != 200 || u.CacheWrite5mTokens != 300 || u.CacheWrite1hTokens != 100 || !u.Complete {
		t.Fatalf("got %+v", u)
	}
	// total without a TTL breakdown counts as standard (30m) writes
	u = feed(NewParser("openai", "application/json"), `{"model":"m","usage":{"input_tokens":50,"input_tokens_details":{"cache_write_tokens":20},"output_tokens":1}}`, 64)
	if u.CacheWrite5mTokens != 20 || u.InputTokens != 30 {
		t.Fatalf("got %+v", u)
	}
}

func TestOpenAIChatCompletionsStream(t *testing.T) {
	s := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5.4-mini","choices":[{"delta":{"content":"x"}}],"usage":null}` + "\n\n" +
		`data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5.4-mini","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":10},"completion_tokens_details":{"reasoning_tokens":0}}}` + "\n\n" +
		"data: [DONE]\n\n"
	u := feed(NewParser("openai", "text/event-stream"), s, 4)
	if !u.Found || u.InputTokens != 40 || u.CacheReadTokens != 10 || u.OutputTokens != 7 || u.Model != "gpt-5.4-mini" {
		t.Fatalf("got %+v", u)
	}
}

func TestOpenAIError(t *testing.T) {
	u := feed(NewParser("openai", "application/json"), `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`, 50)
	if u.Found || !strings.Contains(u.Error, "invalid_api_key") {
		t.Fatalf("got %+v", u)
	}
}

func TestUnknownContentType(t *testing.T) {
	if u := feed(NewParser("openai", "text/plain"), "hello", 2); u.Found {
		t.Fatal("plain text must not parse")
	}
}
