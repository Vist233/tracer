#!/usr/bin/env python3
"""Outcomes per second and the recovery time of a run with a fault window, from the raw results.

outage.py RESULT_DIR START_S END_S
"""
import collections
import glob
import json
import sys

folder, start, end = sys.argv[1], float(sys.argv[2]), float(sys.argv[3])
for path in sorted(glob.glob(folder + "/raw-*.jsonl")):
    rows = [json.loads(line) for line in open(path)]
    inside = [r for r in rows if start <= r["at_us"] / 1e6 < end]
    after = [r for r in rows if r["at_us"] / 1e6 >= end]
    firsts = [r["at_us"] / 1e6 - end for r in after if r["class"] == "ok"]
    late_bad = [r["at_us"] / 1e6 - end for r in after if r["class"] != "ok"]
    ok = sorted(r["ttft_us"] / 1000 for r in rows if r["class"] == "ok")
    refused = sorted(r["total_us"] / 1000 for r in rows if r["class"] != "ok")
    q = lambda v, p: v[min(int(len(v) * p), len(v) - 1)] if v else float("nan")
    print(path.split("/")[-1])
    print("  inside the window:", dict(collections.Counter(r["class"] for r in inside)))
    print("  after it:", dict(collections.Counter(r["class"] for r in after)),
          f"first ok {min(firsts, default=float('nan')):.2f} s, last not ok {max(late_bad, default=0):.2f} s after the end")
    print(f"  ttft ms p50 {q(ok, .5):.1f} p99 {q(ok, .99):.1f}; refusal ms p50 {q(refused, .5):.2f} p99 {q(refused, .99):.2f}")
