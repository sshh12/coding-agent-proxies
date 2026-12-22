"""Fake Anthropic, OpenAI and ChatGPT servers in one, for run_auto.py.

Who pays is told apart by the credential: "alt" and "claude" are Claude logins, "codex" is
a ChatGPT login, "key" is an API key. `mode` says how each of them answers:
  ok      included usage left            billed  used up, but paid usage credits are on
  spent   included usage gone            broke   an API key without money
"""

import http.server
import json
import threading
import time

U = "anthropic-ratelimit-unified-"


class Providers:
    def __init__(self):
        self.mode, self.log, self.tokens, self.reset = {}, [], {}, int(time.time()) + 30 * 3600
        outer = self

        class H(Handler):
            p = outer

        self.srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.srv.handle_error = lambda *a: None  # clients hang up when a test ends
        self.url = f"http://127.0.0.1:{self.srv.server_port}"
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def take(self):
        """Who was asked for a model response since the last call, in order."""
        out, self.log = self.log, []
        return [who for who, path in out if path.endswith(("/v1/messages", "/responses"))]

    def close(self):
        self.srv.shutdown()


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    p = None

    def log_message(self, *a):
        pass

    def reply(self, code, body, ctype="application/json", headers=None):
        b = (body if isinstance(body, str) else json.dumps(body)).encode()
        self.send_response(code)
        if ctype:
            self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(b)))
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(b)

    def seen(self):
        auth = self.headers.get("Authorization", "")
        who = "other"
        if self.headers.get("X-Api-Key") or "sk-proj" in auth:
            who = "key"
        elif self.headers.get("ChatGPT-Account-Id"):
            who = "codex"
        else:
            who = next((n for n in ("alt", "claude") if auth.endswith("-" + n)), who)
        self.p.log.append((who, self.path.split("?")[0]))
        return who, self.p.mode.get(who, "ok")

    def do_HEAD(self):
        self.reply(200, "")

    def do_GET(self):
        _, m = self.seen()
        used = 40 if m == "ok" else 100
        if "oauth/usage" in self.path:
            at = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(self.p.reset))
            on = m == "billed"
            return self.reply(200, {"five_hour": None, "seven_day": {"utilization": used, "resets_at": at},
                                    "extra_usage": {"is_enabled": on, "credits_can_pay": "yes" if on else "no", "used_credits": 100, "monthly_limit": 5000}})
        if "wham/usage" in self.path:
            return self.reply(200, {"plan_type": "pro", "rate_limit": {"limit_reached": used == 100, "primary_window": {
                "used_percent": used, "limit_window_seconds": 604800, "reset_at": self.p.reset}}})
        self.reply(404, {})

    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length") or 0))
        who, m = self.seen()
        path = self.path.split("?")[0]
        if path == "/oauth/token":  # Codex renews its login at startup
            return self.reply(200, self.p.tokens)
        if path.endswith("count_tokens"):
            return self.reply(200, {"input_tokens": 10})
        if path.endswith("/responses"):
            return self.codex(who, m)
        if path.endswith("/v1/messages"):
            return self.claude(who, m)
        self.reply(200, {})

    def stream(self, events, ctype="text/event-stream", headers=None):
        self.reply(200, "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events), ctype, headers)

    def claude(self, who, m):
        h = {}
        if who != "key":
            gone = m != "ok"
            h = {U + "status": "rejected" if gone else "allowed", U + "7d-status": "rejected" if gone else "allowed",
                 U + "7d-utilization": "1.0" if gone else "0.4", U + "7d-reset": str(self.p.reset), U + "representative-claim": "seven_day"}
            if m == "billed":
                h |= {U + "overage-status": "allowed", U + "overage-in-use": "true"}
        if m == "spent":
            return self.reply(429, {"type": "error", "error": {"type": "rate_limit_error", "message": "This request would exceed your account's rate limit."}}, headers=h)
        if m == "broke":
            return self.reply(400, {"type": "error", "error": {"type": "invalid_request_error", "message": "Your credit balance is too low to access the Anthropic API."}})
        self.stream([
            {"type": "message_start", "message": {"id": "msg_x", "type": "message", "role": "assistant", "model": "claude-haiku-5-5", "content": [],
                                                  "stop_reason": None, "usage": {"input_tokens": 5000, "output_tokens": 1}}},
            {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}},
            {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": f"pong-from-{who}"}},
            {"type": "content_block_stop", "index": 0},
            {"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 200}},
            {"type": "message_stop"}], headers=h)

    def codex(self, who, m):
        if m == "broke":
            return self.reply(429, {"error": {"type": "insufficient_quota", "code": "insufficient_quota", "message": "You exceeded your current quota"}})
        head = {"type": "response.created", "response": {"id": "resp_1", "model": "gpt-6-luna"}}
        if m == "spent":  # like ChatGPT: a 200 whose stream says no
            return self.stream([head, {"type": "response.failed", "response": {"id": "resp_1", "error": {
                "code": "usage_limit_reached", "message": "You have hit your usage limit.", "resets_at": self.p.reset}}}], None)
        item = {"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
                "content": [{"type": "output_text", "text": f"pong-from-{who}", "annotations": []}]}
        self.stream([head, {"type": "response.output_item.done", "output_index": 0, "item": item},
                     {"type": "response.completed", "response": {"id": "resp_1", "object": "response", "status": "completed", "model": "gpt-6-luna", "output": [item],
                      "usage": {"input_tokens": 5000, "input_tokens_details": {"cached_tokens": 0}, "output_tokens": 200,
                                "output_tokens_details": {"reasoning_tokens": 0}, "total_tokens": 5200}}}], None if who == "codex" else "text/event-stream")
