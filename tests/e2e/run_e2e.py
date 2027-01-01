"""End-to-end tests for apx claude / apx codex with your real plans.

Drives the real CLIs, including their interactive screens through a Windows pseudo-console,
and checks what the local proxy recorded. Uses the routing rules and
cheap models (Haiku 5.5, GPT-6 Luna). Needs a plan with included usage left. The installed
proxy is used as it is: nothing is stopped or changed.

    tests\\e2e\\.venv\\Scripts\\python tests\\e2e\\run_e2e.py [-k name-filter]
"""

import argparse
import json
import random
import sqlite3
import subprocess
import sys
import time
import traceback
import uuid
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
from term import BIN, ROOT, Term, clean_env  # noqa: E402

WORK = Path(__file__).parent / ".work"
DB = ROOT / "data" / "usage.db"
KEYS = ROOT / "secrets" / "keys.json"
CLAUDE_MODEL = "haiku"
CODEX_MODEL = "gpt-6-luna"
HOME = Path.home()


# ---- helpers -------------------------------------------------------------------------

def run(argv, cwd, timeout=240, **env):
    p = subprocess.run(argv, cwd=cwd, env=clean_env(CAP_QUIET=1, **env), stdin=subprocess.DEVNULL,
                       capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=timeout)
    return p.returncode, p.stdout, p.stderr


def exe(name):
    return str(BIN / f"{name}.exe")


def db_rows(after_id, where="1=1", args=()):
    time.sleep(0.6)  # one writer tick
    c = sqlite3.connect(DB)
    c.row_factory = sqlite3.Row
    return [dict(r) for r in c.execute(f"select * from requests where id > ? and {where} order by id", (after_id, *args))]


def max_id():
    return sqlite3.connect(DB).execute("select coalesce(max(id), 0) from requests").fetchone()[0]


def codex_thread(stdout):
    tid = None
    for line in stdout.splitlines():  # read everything: closing the pipe early aborts the turn
        try:
            d = json.loads(line)
        except ValueError:
            continue
        if d.get("type") == "thread.started":
            tid = d.get("thread_id")
    return tid


def home(tool):
    """Use the same project-aware login for the native CLI."""
    d = json.loads(KEYS.read_text(encoding="utf-8"))
    code, out, err = run([exe("apx"), "routing", "preview", tool, "--json"], WORK / "resume")
    check(code == 0, err)
    account = json.loads(out)["account"]
    cur = next(s for s in d["subscriptions"] if s["id"] == account)
    if Path(cur["dir"]) == HOME / f".{tool}":
        return {}
    return {{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME"}[tool]: cur["dir"]}


def billable(rows):
    return [r for r in rows if r["model"] and (r["input_tokens"] + r["cache_read_tokens"] + r["cache_write_5m_tokens"] + r["cache_write_1h_tokens"] + r["output_tokens"]) > 0]


def check(cond, msg):
    if not cond:
        raise AssertionError(msg)


def secret():
    return random.randint(1000, 8999)


# ---- interactive drivers ---------------------------------------------------------------

def claude_ready(t, timeout=90):
    k = t.wait_any({"trust": r"trust this (folder|repository)", "ready": r"API Usage Billing|Claude Max|Claude Pro"}, timeout)
    if k == "trust":
        t.send("\x1b[B")
        time.sleep(0.3)
        t.send("\r")
    t.wait_for(r"^❯", timeout, where="screen")
    time.sleep(1.5)


def claude_ask(t, prompt, answer_rx, timeout=120):
    t.type(prompt)
    time.sleep(0.4)
    t.send("\r")
    return t.wait_for(answer_rx, timeout, where="screen")


def claude_exit(t):
    t.type("/exit")
    time.sleep(0.8)
    t.send("\r")
    return t.wait_exit(40)


def codex_ready(t, timeout=90):
    k = t.wait_any({"trust": r"Trust and continue", "ready": r"Ask Codex to do anything|›"}, timeout)
    if k == "trust":
        t.send("\r")
    t.wait_for(r"Ask Codex to do anything", timeout, where="screen")
    time.sleep(1.5)


def codex_ask(t, prompt, answer_rx, timeout=120):
    t.type(prompt)
    time.sleep(0.4)
    t.send("\r")
    return t.wait_for(answer_rx, timeout, where="screen")


def codex_exit(t):
    t.type("/quit")
    time.sleep(0.6)
    t.send("\r")
    return t.wait_exit(40)


# ---- tests -----------------------------------------------------------------------------

def included(rows, **want):
    """Every model request went through the proxy, on the plan, at no cost."""
    b = billable(rows)
    check(b, "no usage recorded")
    for r in b:
        check(r["billing"] == "included" and not r["managed"] and r["cost_usd"] == 0 and r["value_usd"] > 0, f"not included usage: {r}")
        check(r["run_id"] and all(r[k] == v for k, v in want.items()), f"expected {want}: {r}")


def test_claude_print_mode():
    start = max_id()
    code, out, err = run([exe("apx"), "claude", "-p", "Compute 17*3 and reply with only the integer.", "--model", CLAUDE_MODEL], WORK / "plain")
    check(code == 0 and "51" in out, f"bad answer ({code}): {out} {err}")
    included(db_rows(start, "project = 'plain' and provider = 'anthropic'"), client="claude-code")


def test_codex_exec_mode():
    start = max_id()
    code, out, err = run([exe("apx"), "codex", "exec", "--skip-git-repo-check", "-m", CODEX_MODEL, "Compute 19*3 and reply with only the integer."], WORK / "plain")
    check(code == 0 and "57" in out, f"bad answer ({code}): {out} {err[-800:]}")
    included(db_rows(start, "project = 'plain' and provider = 'openai'"), client="codex")


def test_claude_interactive():
    """Starts in the plain CLI, goes on in apx claude, and back again."""
    n, sid, env = secret(), str(uuid.uuid4()), home("claude")
    ask = "What is the secret number plus {}? Reply with only the integer."
    code, out, err = run(["claude", "-p", f"The secret number is {n}. Reply with only OK.", "--model", CLAUDE_MODEL, "--session-id", sid], WORK / "resume", **env)
    check(code == 0, f"claude failed: {out} {err}")
    start = max_id()
    t = Term([exe("apx"), "claude", "--resume", sid, "--model", CLAUDE_MODEL], cwd=WORK / "resume")
    try:
        t.wait_for(r"apx claude ▸ Using ", 30, where="all")
        claude_ready(t)
        claude_ask(t, ask.format(1), rf"\b{n + 1}\b")
        check(claude_exit(t) == 0, "exit code")
        t.wait_for(r"apx claude ▸ This session on .*: Included usage", 15, where="all")
    finally:
        t.kill()
    included(db_rows(start, "session_id = ?", (sid,)))
    after = max_id()
    code, out, err = run(["claude", "-p", "--resume", sid, ask.format(2), "--model", CLAUDE_MODEL], WORK / "resume", **env)
    check(code == 0 and str(n + 2) in out, f"plain claude answered {out!r}, want {n + 2}. {err}")
    check(not db_rows(after, "session_id = ?", (sid,)), "plain claude went through the proxy")


def test_codex_interactive():
    """The same for Codex."""
    n, env = secret(), home("codex")
    ask = "What is the secret number plus {}? Reply with only the integer."
    code, out, err = run(["codex", "exec", "--skip-git-repo-check", "-m", CODEX_MODEL, "--json", f"The secret number is {n}. Reply with only OK."], WORK / "resume", **env)
    tid = codex_thread(out)
    check(code == 0 and tid, f"codex failed: {err[-600:]}")
    start = max_id()
    t = Term([exe("apx"), "codex", "resume", tid], cwd=WORK / "resume")
    try:
        t.wait_for(r"apx codex ▸ Using ", 30, where="all")
        codex_ready(t)
        codex_ask(t, ask.format(1), rf"\b{n + 1}\b")
        check(codex_exit(t) == 0, "exit code")
        t.wait_for(r"apx codex ▸ This session on .*: Included usage", 15, where="all")
    finally:
        t.kill()
    included(db_rows(start, "session_id = ?", (tid,)))
    after = max_id()
    code, out, err = run(["codex", "exec", "--skip-git-repo-check", "-m", CODEX_MODEL, "resume", tid, ask.format(2)], WORK / "resume", **env)
    check(code == 0 and str(n + 2) in out, f"plain codex answered {out!r}, want {n + 2}. {err[-600:]}")
    check(not db_rows(after, "session_id = ?", (tid,)), "plain codex went through the proxy")


def test_normal_cli_state_untouched():
    c = Path(home("claude").get("CLAUDE_CONFIG_DIR", HOME / ".claude"))
    settings = (c / "settings.json").read_text(encoding="utf-8") if (c / "settings.json").exists() else ""
    check("apiKeyHelper" not in settings and "8484" not in settings, f"{c}/settings.json was modified")
    x = Path(home("codex").get("CODEX_HOME", HOME / ".codex"))
    cfg = (x / "config.toml").read_text(encoding="utf-8")
    check("openai_base_url" not in cfg and "8484" not in cfg, f"{x}/config.toml was modified")
    auth = json.loads((x / "auth.json").read_text(encoding="utf-8"))
    check(auth.get("auth_mode") == "chatgpt" and not auth.get("OPENAI_API_KEY"), "the ChatGPT login was replaced")


TESTS = [test_claude_print_mode, test_codex_exec_mode, test_claude_interactive, test_codex_interactive, test_normal_cli_state_untouched]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("-k", default="", help="only run tests whose name contains this")
    args = ap.parse_args()
    for d in ("plain", "resume"):
        (WORK / d).mkdir(parents=True, exist_ok=True)

    def one(fn):
        t0, err = time.time(), ""
        try:
            fn()
        except Exception:  # noqa: BLE001
            err = traceback.format_exc(limit=2)
        print(f"{'FAIL' if err else 'PASS'}  {fn.__name__}  ({time.time() - t0:.0f}s)\n{err}".rstrip(), flush=True)
        return not err

    with ThreadPoolExecutor(4) as ex:
        ok = list(ex.map(one, [t for t in TESTS if args.k in t.__name__]))
    print(f"{sum(ok)}/{len(ok)} passed")
    sys.exit(0 if all(ok) else 1)


if __name__ == "__main__":
    main()
