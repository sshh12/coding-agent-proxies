"""Replay active periods in a local usage.db and print mean absolute errors.

Run from the checkout with Python 3.9+ and no third-party packages. Nothing is
written to the database. Each forecast sees only completed 15-minute buckets.
Windows overlap. This compares consumption over the next hours, not the time
at which someone actually stopped working or exhausted their allowance.
"""

import argparse
import collections
import datetime as dt
import pathlib
import sqlite3
import statistics

STEP = 15 * 60 * 1000
DAY = 96


def observations(db):
    series = collections.defaultdict(dict)
    sessions = collections.defaultdict(set)
    starts = {}
    # Use the overall weekly limit, excluding per-model limits on the same work.
    for ts, account, reset, used in db.execute(
        "SELECT ts, account, resets, used FROM limit_readings WHERE win='7d' ORDER BY ts"
    ):
        key = ("plan", account, round(reset / 3600000))
        starts[key] = reset / STEP - 7 * DAY
        series[key][ts // STEP] = used

    # Replay each managed key separately. Historical budget membership and
    # manually entered credit balances are not part of the request log.
    for ts, account, session, cost, fp, managed in db.execute("""
        SELECT ts, account, COALESCE(NULLIF(session_id,''),run_id), cost_usd, key_fp, managed
        FROM requests WHERE model != '' AND (managed=1 OR
            (billing='included' AND NOT (provider='openai' AND model='codex-auto-review')))
          AND input_tokens+output_tokens+cache_read_tokens+cache_write_5m_tokens+cache_write_1h_tokens>0
        UNION ALL SELECT ts, account, session_id, 0, '', 0 FROM history
        WHERE NOT (provider='openai' AND model='codex-auto-review')
    """):
        i = ts // STEP
        if managed:
            date = dt.datetime.fromtimestamp(ts / 1000)
            key = ("api", fp, date.year, date.month)
            starts[key] = dt.datetime(date.year, date.month, 1).timestamp() * 1000 / STEP
            series[key][i] = series[key].get(i, 0) + cost
        if session:
            sessions[fp if managed else account, i].add(session)
    return series, sessions, starts


def replay(db):
    results = collections.defaultdict(lambda: collections.defaultdict(list))
    series, sessions, starts = observations(db)
    for key, samples in series.items():
        kind, account = key[:2]
        first, last = min(samples), max(samples)
        if kind == "api" and sum(samples.values()) < 1:
            continue  # exclude test keys with less than $1 of recorded spend
        values = {}
        active = {}
        for i in range(first, last + 1):
            prev = values.get(i - 1, 0)
            values[i] = samples.get(i, prev) if kind == "plan" else prev + samples.get(i, 0)
            active[i] = len(sessions[account, i] | sessions[account, i - 1])

        for i in range(first + 16, last):  # four hours of context
            if not active[i]:
                continue
            elapsed = (i + 1 - starts[key]) / 4
            if elapsed <= 0:
                continue
            baseline = values[i] / elapsed
            if kind == "api":
                baseline = (values[i] - values.get(i - 7 * DAY, 0)) / min(168, elapsed)
            one, two, four = [max(0, values[i] - values[i - h * 4]) / h for h in (1, 2, 4)]
            blend = 0.6 * one + 0.3 * two + 0.1 * four
            mean_active = statistics.mean(active[j] for j in range(i - 7, i + 1))
            scale = min(1.5, max(0.67, active[i] / mean_active))
            predictions = {
                "baseline": baseline, "1h": one, "2h": two, "4h": four, "blend": blend,
                "session_scaled": blend * (0.5 + 0.5 * scale),
                "fast": 0.6 * one + 0.4 * max(0, values[i] - values[i - 2]) * 2,
            }
            for hours in (1, 2, 4):
                end = i + hours * 4
                if end > last:
                    continue
                actual = values[end] - values[i]
                continuous = all(active[j] for j in range(i + 1, end + 1))
                for method, rate in predictions.items():
                    error = abs(actual - hours * rate)
                    results[kind, hours, "active"][method].append(error)
                    if continuous:
                        results[kind, hours, "continuous"][method].append(error)
    return results


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("database", nargs="?", type=pathlib.Path, default=pathlib.Path("data/usage.db"))
    args = parser.parse_args()
    with sqlite3.connect(args.database.resolve().as_uri() + "?mode=ro", uri=True) as connection:
        errors = replay(connection)
    print("Mean absolute error in percentage points for plans and dollars for API keys")
    for (kind, hours, group), methods in sorted(errors.items()):
        print(kind, f"{hours}h", group, f"n={len(methods['baseline'])}",
              *(f"{name}={statistics.mean(values):.3f}" for name, values in methods.items()))
