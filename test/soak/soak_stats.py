#!/usr/bin/env python3
"""Summarize Sublet soak history (.soak/history.jsonl) across hosts, OSes, and git SHAs."""

from collections import defaultdict
import json
import os
import sys


def main() -> int:
    path = sys.argv[1] if len(sys.argv) > 1 else ".soak/history.jsonl"
    if not os.path.exists(path):
        print(f"No soak history found at {path}", file=sys.stderr)
        return 1

    rows = []
    with open(path, "r", encoding="utf-8") as f:
        for line in f:
            raw = line.strip()
            if raw:
                rows.append(json.loads(raw))

    if not rows:
        print(f"No soak records in {path}")
        return 0

    dur = sum(r.get("duration_s", 0) for r in rows)
    passed = sum(1 for r in rows if r.get("result") == "pass")
    failed = len(rows) - passed
    ops = sum(r.get("ops_total", 0) for r in rows)
    deploys = sum(r.get("deploys", 0) for r in rows)
    rollbacks = sum(r.get("rollbacks", 0) for r in rows)
    nemesis = sum(r.get("nemesis_total", 0) for r in rows)
    iso = sum(r.get("isolation_checks", 0) for r in rows)
    http_reqs = sum(r.get("http_reqs", 0) for r in rows)
    http_5xx = sum(r.get("http_5xx", 0) for r in rows)
    http_body_errs = sum(r.get("http_body_errs", 0) for r in rows)
    ws_drops = sum(r.get("ws_drops", 0) for r in rows)
    peak_rss = max((r.get("peak_stats_rss_kb", 0) for r in rows), default=0)

    print(f"Soak runs:        {len(rows)} ({passed} pass, {failed} fail)")
    print(f"Cumulative time:  {dur / 3600.0:.2f} h ({dur:.1f} s)")
    print(f"Operations:       {ops} (deploys={deploys}, rollbacks={rollbacks}, nemesis={nemesis}, isolation={iso})")
    print(f"Live prober:      http_reqs={http_reqs}, http_5xx={http_5xx}, body_errs={http_body_errs}, ws_drops={ws_drops}, peak_stats_rss={peak_rss} KB")

    by_host = defaultdict(lambda: {"runs": 0, "pass": 0, "fail": 0, "dur": 0.0, "os": set(), "profiles": set()})
    by_sha = defaultdict(lambda: {"runs": 0, "pass": 0, "fail": 0, "dur": 0.0})
    for r in rows:
        h = r.get("host") or "(legacy)"
        st = by_host[h]
        st["runs"] += 1
        st["dur"] += r.get("duration_s", 0)
        if r.get("result") == "pass":
            st["pass"] += 1
        else:
            st["fail"] += 1
        if r.get("os"):
            st["os"].add(r["os"])
        if r.get("profile"):
            st["profiles"].add(r["profile"])

        sha = r.get("git_sha") or "unknown"
        ss = by_sha[sha]
        ss["runs"] += 1
        ss["dur"] += r.get("duration_s", 0)
        if r.get("result") == "pass":
            ss["pass"] += 1
        else:
            ss["fail"] += 1

    if len(by_host) > 1 or "(legacy)" not in by_host:
        print("\nBy host:")
        for h in sorted(by_host):
            st = by_host[h]
            os_str = ",".join(sorted(st["os"])) or "-"
            prof_str = ",".join(sorted(st["profiles"])) or "-"
            print(f"  {h:<16s}  os={os_str:<13s}  profile={prof_str:<8s}  {st['dur']/3600.0:6.2f}h  runs={st['runs']:3d} ({st['pass']} pass, {st['fail']} fail)")

    print("\nBy git SHA (most recent 8):")
    sha_order = []
    for r in rows:
        s = r.get("git_sha") or "unknown"
        if s in sha_order:
            sha_order.remove(s)
        sha_order.append(s)
    for s in sha_order[-8:]:
        ss = by_sha[s]
        print(f"  {s:<10s}  {ss['dur']/3600.0:6.2f}h  runs={ss['runs']:3d} ({ss['pass']} pass, {ss['fail']} fail)")

    print("\nRecent runs:")
    for r in rows[-12:]:
        host = r.get("host") or "-"
        prof = r.get("profile") or "-"
        print(
            f"  {r.get('ts','?')}  {host:<14s}  {prof:<7s}  {r.get('suite','?'):5s}  "
            f"{r.get('result','?'):4s}  {r.get('duration_s',0):6.1f}s  "
            f"sha={r.get('git_sha','?')}  seed={r.get('seed',0)}  ops={r.get('ops_total',0)}  fail={r.get('failures',0)}"
        )

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
