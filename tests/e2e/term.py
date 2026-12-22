"""A real Windows pseudo-console (ConPTY via pywinpty) with a virtual screen (pyte),
so tests can drive interactive TUIs exactly like a person in a terminal would."""

import os
import re
import threading
import time
from pathlib import Path

import pyte
from winpty import PtyProcess

ROOT = Path(__file__).resolve().parents[2]
BIN = ROOT / "bin"
ANSI = re.compile(r"\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][0-9A-Za-z]|\x1b[=>78]")


def strip_ansi(s: str) -> str:
    return ANSI.sub("", s).replace("\r", "")


def clean_env(**extra) -> dict:
    """The environment of a fresh terminal: no inherited Claude/Codex session vars."""
    drop = re.compile(r"^(CLAUDE|CLAUDECODE|ANTHROPIC_|CODEX_)", re.I)
    env = {k: v for k, v in os.environ.items() if not drop.match(k)}
    env["PATH"] = str(BIN) + os.pathsep + env.get("PATH", "")
    env.update({k: str(v) for k, v in extra.items()})
    return env


class Term:
    def __init__(self, argv, cwd, env=None, cols=160, rows=50):
        self.cols, self.rows = cols, rows
        self.screen = pyte.Screen(cols, rows)
        self.stream = pyte.Stream(self.screen)
        self.raw = []
        self.lock = threading.Lock()
        self.proc = PtyProcess.spawn(argv, cwd=str(cwd), env=env or clean_env(), dimensions=(rows, cols))
        self.reader = threading.Thread(target=self._pump, daemon=True)
        self.reader.start()

    def _pump(self):
        while True:
            try:
                data = self.proc.read(65536)
            except (EOFError, OSError):
                break
            except Exception:
                break
            if data:
                with self.lock:
                    self.raw.append(data)
                    try:
                        self.stream.feed(data)
                    except Exception:
                        pass
            elif not self.proc.isalive():
                break

    def screen_text(self) -> str:
        with self.lock:
            return "\n".join(line.rstrip() for line in self.screen.display)

    def all_text(self) -> str:
        with self.lock:
            return strip_ansi("".join(self.raw))

    def dump(self) -> str:
        return f"----- screen -----\n{self.screen_text()}\n------------------"

    def wait_for(self, pattern, timeout=90.0, where="both"):
        rx = re.compile(pattern, re.S | re.I | re.M)
        deadline = time.time() + timeout
        while time.time() < deadline:
            texts = []
            if where in ("screen", "both"):
                texts.append(self.screen_text())
            if where in ("all", "both"):
                texts.append(self.all_text())
            for t in texts:
                m = rx.search(t)
                if m:
                    return m
            if not self.proc.isalive() and not self.reader.is_alive():
                break
            time.sleep(0.25)
        raise TimeoutError(f"timed out waiting for /{pattern}/\n{self.dump()}")

    def wait_any(self, patterns: dict, timeout=90.0):
        """Wait until one of several patterns appears; returns its key."""
        deadline = time.time() + timeout
        while time.time() < deadline:
            s, a = self.screen_text(), self.all_text()
            for key, pat in patterns.items():
                if re.search(pat, s, re.S | re.I) or re.search(pat, a, re.S | re.I):
                    return key
            time.sleep(0.25)
        raise TimeoutError(f"timed out waiting for any of {list(patterns)}\n{self.dump()}")

    def send(self, s: str):
        self.proc.write(s)

    def type(self, s: str, delay=0.015):
        for ch in s:
            self.proc.write(ch)
            time.sleep(delay)

    def wait_exit(self, timeout=30.0) -> int:
        deadline = time.time() + timeout
        while time.time() < deadline:
            if not self.proc.isalive():
                self.reader.join(5)
                return self.proc.exitstatus
            time.sleep(0.2)
        raise TimeoutError(f"process did not exit\n{self.dump()}")

    def kill(self):
        try:
            if self.proc.isalive():
                self.proc.terminate(force=True)
        except Exception:
            pass
