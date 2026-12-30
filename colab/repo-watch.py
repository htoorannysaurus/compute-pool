#!/usr/bin/env python3
"""Runs on the Colab runtime around a repo job started with COLAB_FALLBACK_RC: repo-watch.py LIMIT_S IDLE_S -- command
Exit 221 = stopped because it was stuck: over LIMIT_S in all, or IDLE_S with almost no CPU used by anything it started.
The caller then runs the job itself. Otherwise the command's own exit code."""
import os, signal, subprocess, sys, time
limit, idle, cmd = float(sys.argv[1]), float(sys.argv[2]), sys.argv[4]
HZ = os.sysconf("SC_CLK_TCK")
def procs():
    out = {}
    for d in os.listdir("/proc"):
        if not d.isdigit(): continue
        try: w = open(f"/proc/{d}/stat").read().rsplit(")", 1)[1].split()
        except (OSError, IndexError): continue
        out[int(d)] = (int(w[1]), int(w[3]), sum(int(x) for x in w[11:15]) / HZ)   # parent, session, cpu incl. finished children
    return out
known = set()
def tree(root):
    """Everything the job started, also what moved to its own session or lost its parent since the last look."""
    ps = procs(); known.intersection_update(ps); known.add(root); grew = True
    while grew:
        grew = False
        for p, (pp, sid, _) in ps.items():
            if p not in known and (pp in known or sid == root): known.add(p); grew = True
    return {p: ps[p][2] for p in known if p in ps}
c = subprocess.Popen(["bash", "-c", cmd], start_new_session=True)
def stop():
    for sig in (signal.SIGTERM, signal.SIGKILL):
        for p in tree(c.pid):
            try: os.kill(p, sig)
            except OSError: pass
        try: c.wait(3)
        except subprocess.TimeoutExpired: pass
def on_term(*_): stop(); sys.exit(143)
signal.signal(signal.SIGTERM, on_term); signal.signal(signal.SIGHUP, on_term)
t0 = mark = time.time(); base = 0.0
while True:
    try: rc = c.wait(3); sys.exit(rc if rc >= 0 else 128 - rc)
    except subprocess.TimeoutExpired: pass
    now, cpu = time.time(), sum(tree(c.pid).values())
    if abs(cpu - base) >= idle / 60: base, mark = cpu, now     # under 1 s of CPU a minute counts as doing nothing
    why = f"over the {limit / 60:.0f} min limit" if now - t0 > limit else f"nothing happened for {idle:.0f}s" if now - mark > idle else ""
    if why:
        print(f"[colab-run] stuck on Colab ({why}); stopping it there", file=sys.stderr, flush=True); stop(); sys.exit(221)
