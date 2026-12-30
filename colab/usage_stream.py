"""Runs on a Colab machine while someone looks at the page: every second, the whole machine and each colab-run job on it.
colab-run starts a job under a shell tagged COLABJOB<its pid here>x<time>; everything below that shell is the job."""
import os, re, subprocess, threading, time
TICK, PAGE = os.sysconf("SC_CLK_TCK"), os.sysconf("SC_PAGE_SIZE")
gpu = {}                                    # pid -> (share of the GPU %, its memory MB)


def watch_gpu():
    p = subprocess.Popen(["nvidia-smi", "pmon", "-s", "um", "-d", "2"], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    cols, seen = [], {}
    for line in p.stdout:
        f = line.split()
        if line.startswith("#"):
            if "pid" in f: cols = f[1:]
            continue
        try: r = dict(zip(cols, f)); pid = int(r["pid"])
        except (KeyError, ValueError): continue
        num = lambda k: int(r[k]) if r.get(k, "-").isdigit() else 0
        last = seen.setdefault(pid, []); last.append(num("sm")); del last[:-5]      # the last 10 s: jobs take turns, so one reading jumps about
        gpu[pid] = (sum(last) / len(last), num("fb"), time.time())


def procs():
    out = {}
    for d in os.listdir("/proc"):
        if not d.isdigit(): continue
        try:
            f = open(f"/proc/{d}/stat").read().rsplit(")", 1)[1].split(); m = open(f"/proc/{d}/statm").read().split()
            out[int(d)] = (int(f[1]), int(f[11]) + int(f[12]), (int(m[1]) - int(m[2])) * PAGE)   # parent, CPU ticks, own memory
        except (OSError, IndexError, ValueError): pass
    return out


tags = {}                                   # pid -> job, or None: read once


def tag(pid):
    if pid not in tags:
        try: m = re.search(rb"COLABJOB(\d+)x", open(f"/proc/{pid}/cmdline", "rb").read(400))
        except OSError: m = None
        tags[pid] = int(m[1]) if m else None
    return tags[pid]


has_gpu = any(os.access(os.path.join(p, "nvidia-smi"), os.X_OK) for p in os.environ.get("PATH", "").split(":"))
if has_gpu: threading.Thread(target=watch_gpu, daemon=True).start()
old, old_at, was = {}, 0, None


def busy_cores():
    """Cores in use since the last call. Not the load average: that takes minutes to fall after a job ends."""
    global was
    f = [int(x) for x in open("/proc/stat").readline().split()[1:9]]; now = (sum(f), f[3] + f[4]); last, was = was or (0, 0), now
    return os.cpu_count() * max(0, 1 - (now[1] - last[1]) / max(1, now[0] - last[0]))


busy_cores(); time.sleep(0.3)
while True:
    now, all_ = time.time(), procs()
    for p in [p for p in tags if p not in all_]: del tags[p]
    jobs = {}
    for pid, (up, ticks, mem) in all_.items():
        at = pid; j = None
        for _ in range(40):
            j = tag(at)
            if j or at not in all_ or all_[at][0] in (0, at): break
            at = all_[at][0]
        if not j: continue
        u = jobs.setdefault(j, [0.0, 0, 0, 0]); u[1] += mem
        if pid in old and old_at: u[0] += max(0, ticks - old[pid]) / TICK / (now - old_at)
        g = gpu.get(pid)
        if g and now - g[2] < 6: u[2] += g[0]; u[3] += g[1]
    old, old_at = {p: v[1] for p, v in all_.items()}, now
    mi = {l.split(":")[0]: int(l.split()[1]) for l in open("/proc/meminfo") if ":" in l}
    out = [f"CPU {busy_cores():.2f} {os.cpu_count()} RAM {(mi['MemTotal'] - mi['MemAvailable']) / 1048576:.1f} {mi['MemTotal'] / 1048576:.1f}"]
    if has_gpu:
        r = subprocess.run(["nvidia-smi", "--query-gpu=utilization.gpu,memory.used,memory.total", "--format=csv,noheader,nounits"], capture_output=True, text=True).stdout.split(",")
        if len(r) == 3: out.append(f"GPU {r[0].strip()} {float(r[1]) / 1024:.1f} {float(r[2]) / 1024:.1f}")
    out += [f"JOB {j} {c:.2f} {m // 1048576} {round(g)} {v}" for j, (c, m, g, v) in jobs.items()]
    print("\n".join(out), "---", sep="\n", flush=True)
    time.sleep(1)
