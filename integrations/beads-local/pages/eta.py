"""eta.py: when a running job is expected to finish (owner 9 Dec: "it should also tell us the expected time for a job to finish").

The estimate is the time within which 3 in 4 earlier jobs of the same builder kind and size finished (start in jobs.tsv, end = when the
collection fetched its result: the mtime of collected/<job>/). With fewer than 3 such jobs it falls back to the same size on any
builder, then to a default per size (S 1 h, M 2 h, L 4 h). A job past its estimate is shown as overdue.
"""
import os, statistics
from datetime import datetime, timedelta

DEFAULT_MIN = {"S": 60, "M": 120, "L": 240}

def _sizes(data):
    out = {}
    try:
        for l in open(os.path.join(data, "job-size.tsv"), encoding="utf-8", errors="replace"):
            c = l.rstrip("\n").split("\t")
            if len(c) >= 2 and not l.startswith("#"): out[c[0]] = c[1].strip()
    except OSError: pass
    return out

def _finished(data):
    """job -> recorded finish datetime from collected/index.tsv (avoids late-collection mtime skew)."""
    out = {}
    try:
        for l in open(os.path.join(data, "collected", "index.tsv"), encoding="utf-8", errors="replace"):
            c = l.rstrip("\n").split("\t")
            if len(c) >= 2:
                try: out[c[1].strip()] = datetime.strptime(c[0].strip(), "%Y-%m-%d %H:%M")
                except ValueError: pass
    except OSError: pass
    return out

def history(data):
    """[(kind, size, minutes)] for every collected job with a recorded start."""
    sizes = _sizes(data); fin = _finished(data); col = os.path.join(data, "collected"); out = []
    try: rows = open(os.path.join(data, "jobs.tsv"), encoding="utf-8", errors="replace").read().splitlines()
    except OSError: return out
    for l in rows:
        c = l.split("\t")
        if len(c) < 8: continue
        try: st = datetime.strptime(c[0].strip(), "%Y-%m-%d %H:%M")
        except ValueError: continue
        for d in (f"{c[2]}-{c[3]}", c[3]):
            end = fin.get(d)
            if end is None:
                p = os.path.join(col, d)
                if os.path.isdir(p): end = datetime.fromtimestamp(os.path.getmtime(p))
            if end is not None:
                m = (end - st).total_seconds() / 60
                if 2 < m < 24 * 60: out.append((c[2], sizes.get(c[3], ""), m))
                break
    return out

class Estimator:
    def __init__(self, data):
        self.h = history(data)
    @staticmethod
    def _p75(xs): xs = sorted(xs); return xs[min(len(xs) - 1, int(0.75 * len(xs)))]
    def minutes(self, kind, size):
        """(expected minutes, how it was worked out): the 75th percentile, so three jobs in four finish by then; a larger size
        never gets a shorter estimate than a smaller one (some large jobs in the history stopped early)."""
        m, how = self._one(kind, size)
        smaller = {"M": "S", "L": "M"}.get(size)
        if smaller:
            ms, _ = self.minutes(kind, smaller)
            if m < ms * 1.5: m, how = ms * 1.5, how + f"; raised to 1.5x the size-{smaller} estimate"
        return m, how
    def _one(self, kind, size):
        same = [m for k, s, m in self.h if k == kind and s == size]
        if len(same) >= 3: return self._p75(same), f"3 in 4 of {len(same)} earlier {kind} {size} jobs finished within this"
        anyb = [m for k, s, m in self.h if s == size]
        if len(anyb) >= 3: return self._p75(anyb), f"3 in 4 of {len(anyb)} earlier size-{size} jobs finished within this"
        return DEFAULT_MIN.get(size, 120), f"default for size {size or 'unknown'} (not enough history)"
    def finish(self, kind, size, started, now=None):
        """(finish datetime, text for the page, tooltip)"""
        now = now or datetime.now(); m, how = self.minutes(kind, size); t = started + timedelta(minutes=m)
        if t >= now: txt = f"expected about {t:%H:%M}" if t.date() == now.date() else f"expected about {t:%d %b %H:%M}"
        else: txt = f"over its estimate by {int((now - t).total_seconds() // 60)} min"
        return t, txt, how
    def pieces(self, kind, size, started, now=None):
        """The parts the page words itself: (finish datetime, estimated minutes, minutes left (negative = over), tooltip)."""
        now = now or datetime.now(); m, how = self.minutes(kind, size); t = started + timedelta(minutes=m)
        return t, m, (t - now).total_seconds() / 60, how
