import re
#!/usr/bin/env python3
"""alerts.py: sync-loop alert recorder and thin reader (replaces long-lived wait-ended.sh daemon, issue 21).
Each sync round calls `python alerts.py check` to append new alerts to $BL_DATA/alerts.txt with timestamps.
`wait-ended.sh` calls `python alerts.py read` to print unseen alerts, mark them seen, and exit.
selfcheck.py calls `oldest_unseen_age_min()` to warn only when unseen alerts are older than 30 minutes.
"""
import json, os, subprocess, sys, time
from datetime import datetime, timedelta
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import blconfig as C, stagerule

STATE_FILE = ".alerts-state.json"
ALERTS_FILE = "alerts.txt"
SEEN_FILE = ".alerts-seen"

def _ssh_opts():
    key = os.environ.get("BL_SSH_KEY", "")
    opts = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15"]
    if key: opts += ["-i", os.path.expanduser(key)]
    return opts

def _server_verdict(proof):
    srv = os.environ.get("BL_SERVER", "")
    if not srv: return ""
    x = proof[len("prove:"):]
    if ":" not in x: return ""
    ref, tier = x.rsplit(":", 1)
    sj = os.environ.get("BL_SERVER_JOBS", "jobs")
    log = f"~/{sj}/runs/{tier}-{ref.replace('/', '-')}.log"
    try:
        r = subprocess.run(_ssh_opts() + [srv, f"tail -1 {log}"], capture_output=True, text=True, timeout=20)
        return (r.stdout or "").strip()[:400]
    except Exception:
        return ""

def _server_busy():
    srv = os.environ.get("BL_SERVER", "")
    if not srv: return 0
    pat = os.environ.get("BL_SERVER_BUSY_PATTERN", "prove-ref|task-grok|task-opus|codex exec")
    try:
        r = subprocess.run(_ssh_opts() + [srv, f"pgrep -fc '{pat}'"], capture_output=True, text=True, timeout=20)
        return int((r.stdout or "0").strip().splitlines()[-1])
    except Exception:
        return 0

def _busy(machine, data_dir, out_dir, running_rows, jobs_rows, now, check_ssh=True, server_busy_fn=None):
    n = sum(1 for r in running_rows if len(r) >= 2 and r[1].strip() == machine)
    if os.path.exists(os.path.join(data_dir, f".busy-{machine}")): n += 1
    checks_m = os.environ.get("BL_CHECKS_MACHINE") or C.PC2
    if machine == checks_m and os.path.exists(os.path.join(out_dir, "cut.lock")): n += 1
    since = (now - timedelta(minutes=6)).strftime("%Y-%m-%d %H:%M")
    n += sum(1 for c in jobs_rows if len(c) >= 2 and c[1].strip() == machine and c[0].strip() >= since)
    if n == 0 and machine == "server" and check_ssh:
        n = (server_busy_fn or _server_busy)()
    return n

def check_round(data_dir=None, out_dir=None, now=None, check_ssh=True, verdict_fn=None, server_busy_fn=None):
    data_dir = data_dir or C.DATA
    out_dir = out_dir or C.OUT
    now = now or datetime.now()
    state_path = os.path.join(data_dir, STATE_FILE)
    alerts_path = os.path.join(data_dir, ALERTS_FILE)

    jobs_rows = [l.split("\t") for l in stagerule.read(os.path.join(data_dir, "jobs.tsv")).splitlines() if l.count("\t") >= 7]
    job_states = {}
    for c in jobs_rows:
        job_states[c[3].strip()] = (c[7].strip(), c[1].strip(), c[4].strip())

    run_lines = stagerule.read(os.path.join(data_dir, "running.tsv")).splitlines()[1:]
    running_rows = [l.split(",") for l in run_lines if "," in l]
    proofs = sorted({r[2].strip() for r in running_rows if len(r) >= 3 and r[2].strip().startswith("prove:")})

    sc_lines = sorted({
        l.strip() for l in stagerule.read(os.path.join(data_dir, "selfcheck.txt")).splitlines()[1:]
        if l.strip() and l.strip() != "OK" and not l.strip().startswith(("waiter:", "alerts:"))
    })
    replan = stagerule.read(os.path.join(data_dir, ".replan-due")).strip()

    first_run = not os.path.exists(state_path)
    prev = {}
    if not first_run:
        try: prev = json.load(open(state_path, encoding="utf-8"))
        except (OSError, ValueError): first_run = True

    new_alerts = []
    idle_streak = dict(prev.get("idle_streak") or {})
    idle_alerted = dict(prev.get("idle_alerted") or {})
    keep_proofs = set(proofs)

    if not first_run:
        prev_jobs = prev.get("jobs") or {}
        for name, (st, machine, act) in sorted(job_states.items()):
            if st in ("ended", "FAILED-TO-START", "lost") and prev_jobs.get(name) != st:
                new_alerts.append(f"job {st}: {name} ({machine}, action {act})")

        vfn = verdict_fn or (_server_verdict if check_ssh else (lambda _p: ""))
        for p in sorted(set(prev.get("proofs") or []) - set(proofs)):
            v = vfn(p)
            if v.startswith("Tier "):
                new_alerts.append(f"proof finished: {p[len('prove:'):]} | {v}")
            else:
                keep_proofs.add(p)

        for m in ("server", C.PC2):
            if _busy(m, data_dir, out_dir, running_rows, jobs_rows, now, check_ssh=check_ssh, server_busy_fn=server_busy_fn) == 0:
                idle_streak[m] = idle_streak.get(m, 0) + 1
                if idle_streak[m] >= 2 and not idle_alerted.get(m):
                    idle_alerted[m] = True
                    new_alerts.append(f"idle: {m} has had no job or proof for two checks")
            else:
                idle_streak[m] = 0
                idle_alerted[m] = False

        # one alert per problem, not one per round: ages and counts are left out of the comparison, and overlaps between running
        # jobs are information for the Health tab (fix jobs may share files on purpose, owner 10 Dec), not alerts
        _key = lambda x: re.sub(r"\(\d+ min\)|\d+ open action\(s\)[^:]*:.*", "", x).strip()
        prev_sc = {_key(x) for x in (prev.get("selfcheck") or [])}
        for l in sc_lines:
            if l.startswith("overlap:"): continue
            if _key(l) not in prev_sc:
                new_alerts.append(f"selfcheck: {l}")

        if replan and replan != (prev.get("replan") or ""):
            new_alerts.append(f"replan: {replan} (re-organise build-plan.txt, then delete .replan-due)")

    stamp = now.strftime("%Y-%m-%d %H:%M")
    if new_alerts:
        with open(alerts_path, "a", encoding="utf-8", newline="\n") as f:
            for msg in new_alerts:
                f.write(f"{stamp}\t{msg}\n")

    new_state = {
        "jobs": {k: v[0] for k, v in job_states.items()},
        "proofs": sorted(keep_proofs),
        "selfcheck": sc_lines,
        "replan": replan,
        "idle_streak": idle_streak,
        "idle_alerted": idle_alerted,
    }
    tmp = state_path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f: json.dump(new_state, f)
    os.replace(tmp, state_path)
    return new_alerts

def unseen_alerts(data_dir=None):
    data_dir = data_dir or C.DATA
    lines = [l for l in stagerule.read(os.path.join(data_dir, ALERTS_FILE)).splitlines() if l.strip()]
    seen_p = os.path.join(data_dir, SEEN_FILE)
    try: seen = int(stagerule.read(seen_p).strip() or "0")
    except ValueError: seen = 0
    if seen < 0 or seen > len(lines): seen = 0
    return lines[seen:], len(lines)

def read_unseen(data_dir=None, mark_seen=True):
    data_dir = data_dir or C.DATA
    unseen, total = unseen_alerts(data_dir)
    if unseen and mark_seen:
        with open(os.path.join(data_dir, SEEN_FILE), "w", encoding="utf-8") as f:
            f.write(f"{total}\n")
    return unseen

def oldest_unseen_age_min(data_dir=None, now=None):
    data_dir = data_dir or C.DATA
    now = now or datetime.now()
    unseen, _ = unseen_alerts(data_dir)
    if not unseen: return 0, None
    ts_str = unseen[0].split("\t", 1)[0].strip()
    try:
        ts = datetime.strptime(ts_str, "%Y-%m-%d %H:%M")
        return len(unseen), max(0.0, (now - ts).total_seconds() / 60.0)
    except ValueError:
        return len(unseen), None

def main():
    cmd = sys.argv[1] if len(sys.argv) > 1 else "read"
    if cmd == "check":
        added = check_round()
        if added: print(f"alerts: {len(added)} new alert(s) written to alerts.txt")
    elif cmd == "read":
        peek = "--peek" in sys.argv[2:]
        for l in read_unseen(mark_seen=not peek):
            print(l)
    else:
        sys.exit("Usage: python alerts.py check | read [--peek]")

if __name__ == "__main__":
    main()
