"""Rough numeric study on Mooncake traces: is a resource price worth it?
A: quota windows (static cost; exact fractional optimum known).  B: a GPU pool as a fluid queue, with prefix caches.
Prices: DeepSeek flash off-peak. GPU: three 4090s scaled from the A100 measurements. Not a substitute for E6."""
import json
import random
import sys
from collections import OrderedDict

P_IN, P_C, P_OUT = 0.15e-6, 0.003e-6, 0.60e-6
R_IN, R_OUT, N = 17000 / 1.6, 2664 / 1.5, 3


def load(f):
    r = [json.loads(x) for x in open(f)]
    return [(a["input_length"], a["output_length"], a["hash_ids"]) for a in r]


def hit(cache, h):
    n = 0
    for b in h:
        if b not in cache:
            break
        n += 1
    return n


def put(cache, h, cap):
    for b in h:
        cache[b] = 1
        cache.move_to_end(b)
    while len(cache) > cap:
        cache.popitem(last=False)


def api_costs(tr):
    c, out = OrderedDict(), []
    for i, o, h in tr:
        k = min(hit(c, h) * 512, i)
        put(c, h, 10**9)
        out.append(((i - k) * P_IN + k * P_C + o * P_OUT, i, o, k))
    return out


def fifo(items, q):
    s = 0
    for v, u in items:
        if u <= q:
            q -= u
            s += v
    return s


def opt(items, q):
    s = 0
    for v, u in sorted(items, key=lambda x: -x[0] / x[1]):
        t = min(u, q)
        s += v * t / u
        q -= t
    return s


def resolve(items, q, hist=250):
    """Threshold = the density at which recent demand, scaled to what is left, equals what is left."""
    s, past, n = 0, [], len(items)
    for k, (v, u) in enumerate(items):
        lam = 0
        if len(past) >= 30 and k % 10 == 0 or k < 30:
            pass
        if len(past) >= 30:
            left = n - k
            need, lam = 0, 0
            w = left / len(past)
            for d, uu in sorted(past, reverse=True):
                need += uu * w
                if need > q:
                    lam = d
                    break
        if u <= q and v / u >= lam:
            q -= u
            s += v
        past.append((v / u, u))
        past = past[-hist:]
    return s


def study_a(name, tr):
    ac = api_costs(tr)[:4000]
    print(f"## A {name}: quota worth, saving as % of the best possible (first 4000 requests)")
    for meter, f in (("dollars (credits at API rates)", lambda c, i, o, k: c), ("tokens, cached counts", lambda c, i, o, k: i + o), ("requests", lambda c, i, o, k: 1),
                     ("tokens, uncached only", lambda c, i, o, k: i - k + o)):
        items = [(c, f(c, i, o, k)) for c, i, o, k in ac]
        tot = sum(u for _, u in items)
        row = []
        for share in (0.25, 0.5, 0.75, 1.1):
            q = tot * share
            b = opt(items, q)
            row.append(f"quota {share:.2f}: first-come {100*fifo(items,q)/b:.0f}, re-solved {100*resolve(items,q)/b:.0f}")
        print(f"  {meter:32s} " + " | ".join(row))


def study_b(name, tr, load_x, policy, seed=1, cap_blocks=3 * 1200000 // 512, lam_fixed=0.0):
    rnd = random.Random(seed)
    tr = tr[:8000]
    work = sum(i / R_IN + o / R_OUT for i, o, _ in tr) / len(tr) / N  # no cache: mean seconds of the pool per request
    rate = load_x / work
    t, busy, spent, gpu_n, late = 0.0, 0.0, 0.0, 0, 0
    g, a = OrderedDict(), OrderedDict()
    past = []
    for i, o, h in tr:
        t += rnd.expovariate(rate)
        kg = hit(g, h) // 4 * 4 * 512  # vLLM blocks of about 2048 tokens
        ka = min(hit(a, h) * 512, i)
        kg = min(kg, i)
        sec = ((i - kg) / R_IN + o / R_OUT) / N
        money = (i - ka) * P_IN + ka * P_C + o * P_OUT
        wait = max(busy - t, 0) + (i - kg) / R_IN / N
        ok = wait <= 2.0
        v = money / sec
        lam = lam_fixed
        if policy == "resolved" and len(past) >= 50:
            span = t - past[0][2]
            need = 0
            for d, s, _ in sorted(past, reverse=True):
                need += s
                if need > span:
                    lam = d
                    break
        past.append((v, sec, t))
        past = past[-250:]
        if policy == "api only":
            ok = False
        if ok and v >= lam:
            busy = max(busy, t) + sec
            put(g, h, cap_blocks)
            gpu_n += 1
        else:
            spent += money
            put(a, h, 10**9)
    return spent, gpu_n / len(tr)


if __name__ == "__main__":
    for f in sys.argv[1:]:
        tr = load(f)
        nm = f.split("/")[-1].split("_")[0]
        study_a(nm, tr)
        print(f"## B {nm}: API money for 8000 requests ($), three scaled 4090s, promise 2 s")
        for x in (0.3, 0.6, 1, 2, 4):
            base, _ = study_b(nm, tr, x, "api only")
            gr, n1 = study_b(nm, tr, x, "greedy")
            rs, n2 = study_b(nm, tr, x, "resolved")
            best = min((study_b(nm, tr, x, "fixed", lam_fixed=l)[0], l) for l in (0, 1e-5, 3e-5, 1e-4, 2e-4, 4e-4, 8e-4, 1.5e-3, 3e-3))
            print(f"  offered {x}x: api only {base:.2f} | greedy {gr:.2f} (gpu {n1:.0%}) | re-solved price {rs:.2f} (gpu {n2:.0%}) | best fixed price in hindsight {best[0]:.2f} at {best[1]:g}")
