"""End-to-end tests for apx claude / apx codex and their aliases: the real CLIs, fake providers.

Costs nothing and touches none of your accounts, keys or running sessions: every test gets
its own temporary folder, made-up logins and its own copy of the local proxy on a free port.

    tests\\e2e\\.venv\\Scripts\\python tests\\e2e\\run_auto.py [-k name-filter]
"""

import argparse
import base64
import json
import shutil
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
import traceback
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
from providers import Providers  # noqa: E402
from run_e2e import check, claude_ask, claude_exit, claude_ready, codex_thread  # noqa: E402
from term import ROOT, Term, clean_env  # noqa: E402

GO = shutil.which("go") or str(Path.home() / "AppData/Local/Programs/Go/bin/go.exe")


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def jwt(claims):
    enc = lambda d: base64.urlsafe_b64encode(json.dumps(d).encode()).decode().rstrip("=")  # noqa: E731
    return f"{enc({'alg': 'none'})}.{enc(claims)}.sig"


class World:
    """One isolated setup: logins, keys, fake providers and a local proxy."""

    def __init__(self, exe, **mode):
        self.dir = Path(tempfile.mkdtemp(prefix="auto-e2e-"))
        self.p = Providers()
        self.p.mode = mode
        self.work = self.dir / "work"
        self.work.mkdir()
        bin = self.dir / "bin"
        bin.mkdir()
        for n in ("apx", "claude-auto", "codex-auto"):
            shutil.copy(exe, bin / f"{n}.exe")
        self.bin, port = bin, free_port()
        self.base = f"http://127.0.0.1:{port}"
        self.env = clean_env(
            CAP_HOME=self.dir / "home", CAP_ADDR=f"127.0.0.1:{port}", CAP_PRICING_AUTO=0,
            CAP_ANTHROPIC_UPSTREAM=self.p.url, CAP_OPENAI_UPSTREAM=self.p.url, CAP_CHATGPT_UPSTREAM=self.p.url,
            CAP_CLAUDE_USAGE_URL=self.p.url + "/api/oauth/usage", CAP_CODEX_USAGE_URL=self.p.url + "/backend-api/wham/usage",
            CODEX_REFRESH_TOKEN_URL_OVERRIDE=self.p.url + "/oauth/token", CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1, DISABLE_AUTOUPDATER=1)
        for k in ("CAP_URL", "CAP_QUIET"):
            self.env.pop(k, None)
        now = int(time.time())
        for n in ("alt", "claude"):
            d = self.dir / n
            d.mkdir()
            (d / ".credentials.json").write_text(json.dumps({"claudeAiOauth": {
                "accessToken": "sk-ant-oat01-fake-" + n, "refreshToken": "sk-ant-ort01-fake-" + n, "expiresAt": (now + 8 * 3600) * 1000,
                "refreshTokenExpiresAt": (now + 30 * 86400) * 1000, "scopes": ["user:inference", "user:profile"], "subscriptionType": "max",
                "rateLimitTier": "default_claude_max_20x"}}))
            (d / ".claude.json").write_text(json.dumps({"hasCompletedOnboarding": True, "theme": "dark", "projects": {self.work.as_posix(): {"hasTrustDialogAccepted": True}}}))
        d = self.dir / "codex"
        d.mkdir()
        claims = {"exp": now + 8 * 3600, "email": "test@example.com",
                  "https://api.openai.com/auth": {"chatgpt_plan_type": "pro", "chatgpt_account_id": "acc", "chatgpt_user_id": "u"}}
        self.p.tokens = {"id_token": jwt(claims), "access_token": jwt(claims), "refresh_token": "fake"}
        (d / "config.toml").write_text(f"[projects.'{self.work}']\ntrust_level = \"trusted\"\n")
        (d / "auth.json").write_text(json.dumps({"auth_mode": "chatgpt", "OPENAI_API_KEY": None, "last_refresh": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                                                 "tokens": self.p.tokens | {"account_id": "acc"}}))
        keys = self.dir / "keys.env"
        keys.write_text("ANTHROPIC_API_KEY=sk-ant-api03-fakefakefakefake\nOPENAI_API_KEY=sk-proj-fakefakefakefake\n")
        self.apx("keys", "import", keys)
        for tool, id, name in (("claude", "alt", "Alt"), ("claude", "claude", "Claude"), ("codex", "codex", "Codex")):
            self.apx("accounts", "add", "--tool", tool, "--id", id, "--name", "My " + name, "--dir", self.dir / id)
        self.server = subprocess.Popen([bin / "apx.exe", "serve"], env=self.env, stdout=open(self.dir / "proxy.log", "w"), stderr=subprocess.STDOUT)
        for _ in range(100):
            try:
                if len(self.status()["accounts"]) == 4 and all(a["checked_at"] for a in self.status()["accounts"]):
                    break
            except (OSError, KeyError):
                pass
            time.sleep(0.1)
        else:
            raise RuntimeError("the proxy didn't come up: " + (self.dir / "proxy.log").read_text())
        self.p.take()

    def apx(self, *args):
        p = subprocess.run([self.bin / "apx.exe", *map(str, args)], env=self.env, capture_output=True, text=True, encoding="utf-8")
        check(p.returncode == 0, f"apx {args}: {p.stdout}{p.stderr}")
        return p.stdout

    def status(self):
        tok = json.loads((self.dir / "home/data/widget.json").read_text())["token"]
        with urllib.request.urlopen(urllib.request.Request(self.base + "/api/status", headers={"Authorization": "Bearer " + tok}), timeout=10) as r:
            return json.loads(r.read())

    def run(self, *argv):
        p = subprocess.run([self.bin / f"{argv[0]}.exe", *argv[1:]], cwd=self.work, env=self.env, stdin=subprocess.DEVNULL,
                           capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=90)
        return p.stdout + p.stderr

    def term(self, *argv):
        return Term([str(self.bin / f"{argv[0]}.exe"), *argv[1:]], self.work, env=self.env)

    def billing(self):
        time.sleep(0.6)
        c = sqlite3.connect(self.dir / "home/data/usage.db")
        return [r[0] for r in c.execute("select billing from requests where status = 200 and output_tokens > 0 order by id")]

    def close(self):
        self.server.kill()
        self.server.wait()
        self.p.close()
        shutil.rmtree(self.dir, ignore_errors=True)


def expect(out, text, w, who):
    check(text in out, f"expected {text!r} in:\n{out[-1500:]}")
    asked = w.p.take()
    check(asked == who, f"asked {asked}, expected {who}")


# ---- one-off runs -------------------------------------------------------------------------

def test_claude_order(w):
    ask = ("apx", "claude", "-p", "--model", "haiku", "ping")
    expect(w.run(*ask), "pong-from-alt", w, ["alt"])
    w.p.mode = {"alt": "spent", "claude": "spent"}
    expect(w.run(*ask), "pong-from-key", w, ["alt", "key"])
    expect(w.run(*ask), "pong-from-key", w, ["claude", "key"])  # try the remaining login on a new launch
    check(w.billing() == ["included", "key", "key"], w.billing())


def test_claude_stops_when_another_plan_has_room(w):
    w.p.mode = {"alt": "billed", "key": "broke"}
    w.run("claude-auto", "-p", "--model", "haiku", "ping")  # the request that finds out is already billed
    w.p.take()
    out = w.run("apx", "claude", "--account", "alt", "-p", "--model", "haiku", "ping")
    expect(out, "My Claude still has included usage. To use it, run this again with --account claude.", w, ["key"])
    expect(w.run("claude-auto", "-p", "--model", "haiku", "ping"), "pong-from-claude", w, ["claude"])


def test_claude_usage_credits_last(w):
    out = w.run("claude-auto", "-p", "--model", "haiku", "ping")
    expect(out, "pong-from-alt", w, ["key", "alt"])
    check(w.billing() == ["extra"], w.billing())


test_claude_usage_credits_last.mode = {"alt": "billed", "claude": "spent", "key": "broke"}


def test_second_key_and_budget(w):
    """Keys pay in order, each until its budget is used up; usage credits only after all of them."""
    admin = json.loads((w.dir / "home/secrets/keys.json").read_text())["admin_token"]

    def api(method, path, body=None):
        req = urllib.request.Request(w.base + path, method=method, data=json.dumps(body).encode() if body else None,
                                     headers={"X-Cap-Admin": admin, "Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=10) as r:
            return json.loads(r.read() or b"null")

    api("POST", "/api/keys", {"provider": "anthropic", "label": "Side project", "secret": "sk-ant-api03-secondfakefake",
                              "new_budget": {"name": "Side project", "monthly_usd": 0.000001}})
    api("PUT", "/api/limits", {"monthly_usd": 0.000001})
    ask = ("apx", "claude", "-p", "--model", "haiku", "ping")
    expect(w.run(*ask), "pong-from-key", w, ["key"])
    expect(w.run(*ask), "pong-from-key", w, ["key"])
    expect(w.run(*ask), "pong-from-alt", w, ["alt"])  # both budgets are used up
    check(w.billing() == ["key", "key", "extra"], w.billing())
    k = api("GET", "/api/keys")
    spent = {b["name"]: (b["spent_usd"] > 0, b["blocked"]) for b in k["budgets"]}
    check(spent == {"Main": (True, True), "Side project": (True, True)}, spent)


test_second_key_and_budget.mode = {"alt": "billed", "claude": "spent"}


def test_monthly_credit(w):
    """A plan's API credit covers `claude -p`, but not an interactive session."""
    admin = json.loads((w.dir / "home/secrets/keys.json").read_text())["admin_token"]
    expires = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() + 20 * 86400))
    body = {"id": "main", "name": "Ultra", "monthly_usd": 200, "credit": {"expires": expires, "left_usd": 126, "account": "claude"}}
    urllib.request.urlopen(urllib.request.Request(w.base + "/api/budgets", method="POST", data=json.dumps(body).encode(),
                                                  headers={"X-Cap-Admin": admin, "Content-Type": "application/json"}), timeout=10).close()
    out = w.run("claude-auto", "-p", "--model", "haiku", "ping")
    expect(out, "pong-from-key", w, ["key"])
    check("$74.00 of $200.00 credit used" in w.apx("limit"), w.apx("limit"))
    t = w.term("apx", "claude", "--model", "haiku")
    try:
        t.wait_for(r"the\s+Ultra\s+credit\s+doesn't\s+cover\s+interactive\s+sessions", 30, where="all")
        claude_ready(t)
        claude_ask(t, "ping", r"weekly\s+limit|used\s+up")
        claude_exit(t)
    finally:
        t.kill()
    check("key" not in w.p.take(), "the credit paid for an interactive session")


test_monthly_credit.mode = {"alt": "spent", "claude": "spent"}


def test_proxy_starts_by_itself(w):
    w.apx("stop")
    check("not running" in w.apx("status"), "the proxy is still running")
    try:
        expect(w.run("claude-auto", "-p", "--model", "haiku", "ping"), "pong-from-alt", w, ["alt"])
        check("process" in w.apx("status"), "claude-auto didn't start the proxy")
    finally:
        w.apx("stop")


def test_codex_order(w):
    ask = ("apx", "codex", "exec", "--skip-git-repo-check", "-m", "gpt-6-luna", "ping")
    expect(w.run(*ask), "pong-from-codex", w, ["codex"])
    w.p.mode = {"codex": "spent"}
    expect(w.run(*ask), "pong-from-key", w, ["codex", "key"])
    expect(w.run(*ask), "pong-from-key", w, ["key"])
    check(w.billing() == ["included", "key", "key"], w.billing())


# ---- the same session, interactively ----------------------------------------------------------

def test_claude_session(w):
    t = w.term("apx", "claude", "--model", "haiku")
    try:
        t.wait_for(r"apx claude ▸ Using My Alt: included usage, then Main API budget", 30, where="all")
        claude_ready(t)
        claude_ask(t, "ping one", r"pong-from-alt")
        w.p.mode = {"alt": "spent"}
        claude_ask(t, "ping two", r"pong-from-key")  # nothing to notice: same session, next answer
        w.p.mode = {"alt": "spent", "key": "broke"}
        claude_ask(t, "ping three", r"My\s+Claude\s+still\s+has\s+included\s+usage\.\s+To\s+continue\s+this\s+conversation\s+there,\s+exit\s+and\s+press\s+s")
        t.type("/exit")
        time.sleep(0.8)
        t.send("\r")
        t.wait_for(r"Press s to continue this conversation on My Claude", 40, where="all")
        time.sleep(0.5)
        t.send("s")
        t.wait_for(r"Using My Claude: included usage", 30, where="all")
        t.wait_for(r"ping two", 60, where="screen")  # the conversation is there
        claude_ready(t)
        claude_ask(t, "ping four", r"pong-from-claude")
        check(claude_exit(t) == 0, "exit code")
    except Exception as e:
        raise AssertionError(f"{e}\nrequests: {w.p.log}\n{t.all_text()[-1500:]}") from None
    finally:
        t.kill()
    a, b = (sorted(p.name for p in (w.dir / n / "projects").rglob("*.jsonl")) for n in ("alt", "claude"))
    check(a == b and len(a) == 1, f"transcripts: {a} {b}")


def test_proxy_dies_during_a_session(w):
    t = w.term("apx", "claude", "--model", "haiku")
    try:
        claude_ready(t)
        claude_ask(t, "ping one", r"pong-from-alt")
        w.server.kill()
        w.server.wait()
        w.p.mode = {"alt": "spent"}
        claude_ask(t, "ping two", r"pong-from-key")  # the session goes on by itself
        w.apx("stop")
        time.sleep(5)
        check("not running" in w.apx("status"), "it came back after it was stopped on purpose")
    finally:
        t.kill()
        w.apx("stop")


def test_codex_thread(w):
    """One thread, continued after the plan runs out. (Codex's own screen can't be tested with
    fake servers: it only starts with an HTTPS address from ChatGPT. run_e2e.py covers it.)"""
    args = ("--skip-git-repo-check", "--json", "-m", "gpt-6-luna")
    out = w.run("codex-auto", "exec", *args, "ping one")
    expect(out, "pong-from-codex", w, ["codex"])
    thread = codex_thread(out)
    w.p.mode = {"codex": "spent"}
    out = w.run("apx", "codex", "exec", "resume", *args, thread, "ping two")
    expect(out, "pong-from-key", w, ["codex", "key"])
    check(codex_thread(out) == thread, "it started a new thread")


def test_routing_budget_preview(w):
    """Draft, simulate limits, then save a project reserve entirely through apx."""
    w.apx("limit", "set", "2000")
    before = json.loads(w.apx("limit", "--json"))
    check(before[0]["id"] == "main" and before[0]["remaining_usd"] == 2000, before)
    original = w.dir / "before.star"
    draft = w.dir / "draft.star"
    rules = w.apx("routing", "show")
    original.write_text(rules, encoding="utf-8-sig")
    reserve = """    budgets = ctx.api_budgets
    if ctx.project == "Side project":
        budgets = [b for b in budgets if b.id != SHARED or b.usd_left >= 1000]
    api = ctx.api_credits + budgets"""
    policy = 'SHARED = budget_id("Main")\n\n' + rules.replace("    api = ctx.api_credits + ctx.api_budgets", reserve)
    draft.write_text(policy, encoding="utf-8")
    w.apx("routing", "check", draft)
    for tool in ("claude", "codex"):
        for project, left, allowed in (("Side project", 999.99, False), ("Side project", 1000, True),
                                       ("Side project", 1000.01, True), ("Other", 999.99, True)):
            result = json.loads(w.apx("routing", "preview", tool, "--project-name", project, "--rules", draft,
                                      "--exhausted", "--budget-left", f"main={left}", "--json"))
            check(result["project"] == project and result["assumed_budget_left"] == {"main": left}, result)
            check(("Main API budget" in (result["payments"] or [])) == allowed, result)
    check(w.apx("routing", "show") == rules and json.loads(w.apx("limit", "--json")) == before, "preview saved changes")
    w.apx("routing", "apply", draft, "--if-current", original)
    stale = w.run("apx", "routing", "apply", original, "--if-current", original)
    check("rules changed" in stale and reserve in w.apx("routing", "show"), stale)
    out = w.apx("routing", "explain", "claude", "--project-name", "Side project", "--exhausted", "--budget-left", "Main=10")
    check('if ctx.project == "Side project"' in out and "[True]" in out and "[False]" in out, out)
    check("Main API budget excluded by live rules" in out and not w.p.take(), out)


TESTS = [v for k, v in list(globals().items()) if k.startswith("test_")]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("-k", default="")
    ap.add_argument("--keep", action="store_true", help="keep the temporary folders")
    args = ap.parse_args()
    sys.stdout.reconfigure(encoding="utf-8")
    build = Path(tempfile.mkdtemp(prefix="auto-e2e-build-"))
    exe = build / "apx.exe"
    subprocess.run([GO, "build", "-o", str(exe), "./cmd/apx"], cwd=ROOT, check=True)

    def one(fn):
        t0, w, err = time.time(), None, ""
        try:
            w = World(exe, **getattr(fn, "mode", {}))
            fn(w)
        except Exception:
            err = traceback.format_exc()
        finally:
            if w and args.keep:
                w.server.kill()
                err += f"\nkept {w.dir}" if err else ""
            elif w:
                w.close()
        print(f"{'FAIL' if err else 'ok  '}  {fn.__name__}  ({time.time() - t0:.0f}s)\n{err}".rstrip(), flush=True)
        return not err

    with ThreadPoolExecutor(3) as ex:
        ok = list(ex.map(one, [t for t in TESTS if args.k in t.__name__]))
    shutil.rmtree(build, ignore_errors=True)
    print(f"{sum(ok)}/{len(ok)} passed")
    sys.exit(0 if all(ok) else 1)


if __name__ == "__main__":
    main()
