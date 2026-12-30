#!/usr/bin/env python3
"""Compute dashboard: a home server, a PC, a MacBook and the Colab accounts of the pool.

Listens on 127.0.0.1:8845. It has no sign-in of its own: put it behind one before you open it to a network (README.md).
Read only towards Colab, colab-run and your machines: it never starts, stops or switches anything, never wakes a sleeping
machine, and never takes locks on their files."""
import statistics, shlex, json, os, re, select, socket, sqlite3, subprocess, sys, threading, time
from datetime import datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import pool_config as conf
import jobnames, quiet

HOME = Path.home()
HERE = Path(__file__).resolve().parent
PORT = int(os.environ.get("PORT", 8845))
DATA = Path(os.environ.get("COLAB_USAGE_DATA", HERE / "data"))
LOGS = Path(os.environ.get("COLAB_RUN_LOGS", HOME / ".local/state/colab-run"))      # colab-run's balance and job logs
KICK = Path(os.environ.get("COLAB_KICK_FILE", HOME / ".config/colab-remote/kick"))    # may a high job push a background job off?
LANES = Path(os.environ.get("COLAB_RUN_CACHE", HOME / ".cache/colab-remote"))       # its locks: which jobs run now
CLI_PY = os.environ.get("COLAB_CLI_PY", str(HOME / ".local/share/uv/tools/google-colab-cli/bin/python"))
READER = os.environ.get("COLAB_READER", str(HERE / "account_read.py"))
PC_READER = os.environ.get("COLAB_PC_READER", str(HERE / "pc_read.mjs"))
NODE = os.environ.get("NODE_BIN", "node")
HEAVY_STATE = Path(os.environ.get("HEAVY_STATE", HOME / ".local/state/heavy"))
HEAVY_CACHE = Path(os.environ.get("HEAVY_CACHE", HOME / ".cache"))
OFFLOAD_HISTORY = Path(os.environ.get("OFFLOAD_HISTORY", HOME / ".local/state/cpu-offload/history.jsonl"))
HOME_PROBE = str(conf.path("HOME_PROBE", HERE / "home_read.py"))
HOME_FRESH = 25         # default shared SSH probe interval while someone looks
HOME_FRESH_BY_HOST = {"mac": 15, "pc": 25}
HOME_STALE = 5 * 60     # mark a remote home reading old after 5 min without a fresh check
COLAB_DIR = conf.path("COLAB_REMOTE_DIR", HERE.parent / "colab")      # colab-run and its helpers
os.environ.setdefault("COLAB_REMOTE_DIR", str(COLAB_DIR))      # ssh_config finds proxy.sh through it
COLAB_SSH_CFG = Path(os.environ.get("COLAB_SSH_CFG", COLAB_DIR / "ssh_config"))
COLAB_LIVE_STALE = 30
COLAB_STREAM_IDLE = 15  # stop the 1 s SSH telemetry stream 15 s after the last browser visit
GATE_EVENTS = Path(os.environ.get("GATE_EVENTS", HOME / ".local/state/compute-gate/events.jsonl"))      # heavy work agents started outside `compute`
GATE_MODE = Path(os.environ.get("GATE_MODE", HOME / ".config/compute-gate/mode"))
GATE_UNIT = os.environ.get("GATE_UNIT", "compute-gate.service")
COMPUTED_DB = Path(os.environ.get("COMPUTED_DB", HOME / ".local/state/computed/computed.sqlite"))
CHAT_TITLES = conf.path("COMPUTE_CHAT_TITLES", HOME / ".local/state/computed/chats.json")      # optional {chat id: title}, for apps that set COMPUTE_CHAT_ID on their jobs
SCOPES = Path(f"/sys/fs/cgroup/user.slice/user-{os.getuid()}.slice/user@{os.getuid()}.service/app.slice")
COMPUTED_SOCK = Path(os.environ.get("COMPUTED_SOCK", HOME / ".local/state/computed/computed.sock"))
QUIET = os.environ.get("COMPUTE_QUIET", "0") == "1"      # replace job names with bland ones (quiet.py)
JOB_NOTES = Path(os.environ.get("COMPUTED_NAMES", HOME / ".local/state/computed/names.jsonl"))      # what each job is: chat, folder and command, written by `compute`

# Your own machines. An example; put yours in ~/.config/compute-pool/home.json with the same fields. The ids are fixed: server, pc, mac.
HOME_SPECS = conf.from_json("COMPUTE_HOME_FILE", "home.json", [
    dict(id="server", label="Home server", sub="home-server", cpu="6-core desktop CPU", cores=6, threads=12, ram=16, unified_mem=True,
         gpu="Integrated graphics", gpu_cores=7, slots=3, role="Tests, builds, services"),
    dict(id="pc", label="PC", sub="Linux or Windows", cpu="8-core desktop CPU", cores=8, threads=16, offload_threads=10, ram=32,
         gpu="Desktop graphics card", gpu_cores=2560, vram=8, slots=1, role="Heavy batch jobs; pauses for games"),
    dict(id="mac", label="MacBook Pro", sub="Laptop", cpu="Apple silicon", cores=10, threads=10, ram=32, unified_mem=True,
         gpu="Apple GPU", gpu_cores=16, slots=2, role="Xcode, Swift, Whisper, low-priority batch jobs"),
])
REMOTE = [m["id"] for m in HOME_SPECS if m["id"] in ("pc", "mac")]
OFFLOAD_NAMES = {"ffmpeg": "Video/audio job", "whisper-cli": "Transcription"}
KNOWN_OFFLOAD = {"python3", "python", "node", "bun", "cargo", "go", "make", "git", "sox", "flac", "magick", "tar", "bash"}
HEAVY_OUTCOMES = {"ok": ("Finished", True), "failed": ("Failed", False), "stopped": ("Stopped", None),
                  "limit": ("Past time limit", False), "memory": ("Stopped for memory", False)}
OFFLOAD_OUTCOMES = {"finished": ("Finished", True), "failed": ("Failed", False), "cancelled": ("Cancelled", None),
                    "stopped_gaming": ("Paused for a game", None)}

# via "cli": the colab CLI's saved sign-in. via "pc": the PC's Chrome (pc_read.mjs), only when the PC is on.
ACCOUNTS = {
    "primary": dict(name=os.environ.get("COLAB_PRIMARY_NAME", "Account 1"), via="cli", data=None, sessions=Path(os.environ.get("COLAB_SESSIONS_PRIMARY", HOME / ".config/colab-cli/sessions.json"))),
    "secondary": dict(name=os.environ.get("COLAB_SECONDARY_NAME", "Account 2"), via="cli", data=HOME / ".local/state/colab-secondary/data", sessions=HOME / ".local/state/colab-secondary/sessions.json"),
    "tertiary": dict(name=os.environ.get("COLAB_TERTIARY_NAME", "Account 3"), via="pc"),
}
ACCOUNTS = {k: v for k, v in ACCOUNTS.items() if k in conf.words("COLAB_ACCOUNTS", "primary")}
FRESH = 300             # Colab unit balance API: every 5 minutes while someone looks (colab-run also logs every 5 min)
LOG_GAP = 12 * 60       # with no visitor, read only when colab-run's 5-minute log has stopped for this long
PC_EVERY = 4 * 3600     # an account read through the PC: a few times a day
STALE = {"cli": 15 * 60, "pc": 5 * 3600}
# Units per hour per machine, measured in 2026. Colab reports only the account's total, so these are shown
# only when they add up to it.
RATES = {("NONE", True): 0.26, ("T4", True): 2.17, ("L4", True): 2.73, ("L4", False): 2.73}

# Every kind of machine colab-run can start, in the order it tries them for a GPU job (GPU_CHAIN there, then the T4). slots: jobs at once.
# mem: GB of GPU memory colab-run lets jobs set aside on it (a little under what the card has).
# Cores, memory and rate of the L4, T4 and CPU ones were measured in 2026. est: not measured, the page says "about".
KINDS = [
    dict(id="h100", label="H100 GPU", gpu="NVIDIA H100", gpu_cores=14592, vram=80, cores=26, ram=167, units=18, est=True, slots=13, mem=76, asks="h100"),
    dict(id="g4", label="G4 GPU", gpu="RTX PRO 6000", gpu_cores=24064, vram=96, cores=48, units=11, est=True, slots=16, mem=92, asks="g4"),
    dict(id="a100", label="A100 GPU", gpu="NVIDIA A100", gpu_cores=6912, vram=40, units=9.59, est=True, slots=6, mem=38, asks="a100"),
    dict(id="l4", label="L4 GPU", gpu="NVIDIA L4", gpu_cores=7424, vram=24, cores=12, ram=52, units=2.73, slots=5, mem=21, asks="l4"),
    dict(id="t4", label="T4 GPU", gpu="NVIDIA T4", gpu_cores=2560, vram=16, cores=8, ram=50, units=2.17, slots=4, mem=14),
    dict(id="cpu", label="CPU machine", cores=8, ram=50, units=0.26, slots=6),
    dict(id="cpu2", label="Second CPU machine", cores=8, ram=50, units=0.26, slots=6),
]
BOX = re.compile(r"^pool-(l4|h100|g4|a100|t4|cpu2?)(-1)?$")

lock = threading.Lock()
last = {}        # account -> newest reading made here {ts, balance, rate, active, machines}
tries = {}       # account -> {at, ok, fails}
reading = set()
home_last = {}   # "pc" | "mac" -> newest probe {ts, online, last_ok_ts, cpu_pct, load, mem_used, mem_total, gaming}
home_tries = {}
home_reading = set()
colab_live = {}  # box name -> newest live telemetry {ts, load, cores, mem_used, mem_total, gpu_pct, vram_used, vram_total}
colab_streams = set()
colab_stream_retry = {}
last_visit_ts = 0.0
telemetry_hist = {}  # node key ("server"|"pc"|"mac"|"pool-*") -> list of {t, cpu, ram, gpu?, vram?} (max 120 pts)
telemetry_flush_ts = 0.0
TELEMETRY_MAX = 120
TELEMETRY_FLUSH_S = 30


def record_telemetry(key, pt):
    """Append one compact normalized point (% 0..100) to the rolling history and flush lazily every 30 s."""
    global telemetry_flush_ts
    now = pt["t"]
    with lock:
        arr = telemetry_hist.setdefault(key, [])
        if arr and now - arr[-1]["t"] < 0.8:
            return
        arr.append(pt)
        if len(arr) > TELEMETRY_MAX:
            del arr[:-TELEMETRY_MAX]
        should_flush = now - telemetry_flush_ts >= TELEMETRY_FLUSH_S
        snap = {k: list(v[-TELEMETRY_MAX:]) for k, v in telemetry_hist.items()} if should_flush else None
        if should_flush:
            telemetry_flush_ts = now
    if snap is not None:
        try:
            DATA.mkdir(parents=True, exist_ok=True)
            tmp = DATA / "telemetry.json.tmp"
            tmp.write_text(json.dumps(snap, separators=(",", ":")))
            tmp.replace(DATA / "telemetry.json")
        except OSError:
            pass


def load_last():
    try: last.update({k: v for k, v in json.loads((DATA / "last.json").read_text()).items() if k in ACCOUNTS})
    except (OSError, ValueError): pass
    try: home_last.update({k: v for k, v in json.loads((DATA / "home_last.json").read_text()).items() if k in REMOTE})
    except (OSError, ValueError): pass
    try:
        raw = json.loads((DATA / "telemetry.json").read_text())
        if isinstance(raw, dict):
            for k, v in raw.items():
                if isinstance(v, list):
                    telemetry_hist[k] = [x for x in v[-TELEMETRY_MAX:] if isinstance(x, dict) and "t" in x]
    except (OSError, ValueError): pass


def read_account(acct):
    """One reading. Returns None when it fails; the caller keeps the last good one."""
    a = ACCOUNTS[acct]
    env = dict(os.environ)
    env.pop("XDG_DATA_HOME", None)
    if a["via"] == "cli":
        if a["data"]: env["XDG_DATA_HOME"] = str(a["data"])
        cmd = [CLI_PY, "-I", READER, acct]
    else:
        cmd = [NODE, PC_READER, acct]
    try:
        r = subprocess.run(cmd, capture_output=True, text=True, timeout=50, env=env, cwd="/", stdin=subprocess.DEVNULL)
        d = json.loads(r.stdout) if r.returncode == 0 else {}
        if not isinstance(d.get("balance"), (int, float)): raise ValueError((r.stderr.strip().splitlines() or ["no answer"])[-1][:80])
        return dict(ts=time.time(), balance=d["balance"], rate=d.get("rate") or 0, active=int(d.get("active") or 0), machines=d.get("machines"))
    except (OSError, ValueError, subprocess.TimeoutExpired) as e:
        print(f"{acct}: reading failed ({'timed out' if isinstance(e, subprocess.TimeoutExpired) else e})", file=sys.stderr, flush=True)
        return None


def refresh(acct, keep=False):
    """Read once unless a reading is already under way or was just tried. keep: also add it to our own log."""
    now = time.time()
    with lock:
        t = tries.get(acct, {"at": 0, "fails": 0})
        wait = min(FRESH * 2 ** t["fails"], 900)           # back off while Colab or the PC does not answer
        if acct in reading or now - t["at"] < wait: return
        reading.add(acct); tries[acct] = {**t, "at": now}
    try:
        got = read_account(acct)
        with lock:
            tries[acct] = {"at": now, "fails": 0 if got else min(t["fails"] + 1, 6)}
            if got:
                last[acct] = got
                DATA.mkdir(parents=True, exist_ok=True)
                tmp = DATA / "last.json.tmp"; tmp.write_text(json.dumps(last)); tmp.replace(DATA / "last.json")
                if keep:
                    with open(DATA / "readings.jsonl", "a") as f:
                        f.write(json.dumps(dict(ts=datetime.fromtimestamp(got["ts"]).isoformat(timespec="seconds"), account=acct,
                                                balance=got["balance"], rate=got["rate"], active=got["active"])) + "\n")
    finally:
        with lock: reading.discard(acct)


def refresh_home(host, force=False):
    """One shared read-only probe of the PC or MacBook. Never blocks /api/state."""
    now = time.time()
    base = HOME_FRESH_BY_HOST.get(host, HOME_FRESH)
    with lock:
        t = home_tries.get(host, {"at": 0, "fails": 0})
        prev = home_last.get(host, {})
        if host == "pc" and prev.get("gaming"):
            base = max(base, 45)
        wait = min(base * 2 ** t["fails"], 300)
        if host in home_reading or (not force and now - t["at"] < wait): return
        home_reading.add(host); home_tries[host] = {**t, "at": now}
    try:
        r = subprocess.run([sys.executable, HOME_PROBE, host], capture_output=True, text=True, timeout=18, stdin=subprocess.DEVNULL)
        d = json.loads(r.stdout) if r.returncode == 0 else None
        if not isinstance(d, dict) or "online" not in d: raise ValueError((r.stderr.strip().splitlines() or ["no answer"])[-1][:80])
        with lock:
            prev = home_last.get(host, {})
            ts = time.time()
            rec = dict(ts=ts, online=bool(d["online"]), last_ok_ts=ts if d["online"] else prev.get("last_ok_ts"))
            if d["online"]:
                if d.get("busy") is not None: d["load"] = [d["busy"]]     # cores in use now; the scheduler keeps the load average
                for k in ("cpu_pct", "load", "mem_used", "mem_total", "gaming", "mem_split", "gpu_pct", "job_uses", "sub", "vm_cpus", "vm_name"):
                    if k in d: rec[k] = d[k]
            home_last[host] = rec
            home_tries[host] = {"at": now, "fails": 0 if d["online"] else min(t["fails"] + 1, 2)}
            DATA.mkdir(parents=True, exist_ok=True)
            tmp = DATA / "home_last.json.tmp"; tmp.write_text(json.dumps(home_last)); tmp.replace(DATA / "home_last.json")
        if d["online"]:
            pt = dict(t=round(ts, 1))
            if host == "pc" and "cpu_pct" in d:
                pt["cpu"] = min(100, max(0, int(d["cpu_pct"])))
            elif host == "mac" and isinstance(d.get("load"), list) and d["load"]:
                pt["cpu"] = min(100, round(100 * float(d["load"][0]) / 10.0))
            if d.get("gpu_pct") is not None: pt["gpu"] = d["gpu_pct"]
            if d.get("mem_total"):
                pt["ram"] = min(100, round(100 * float(d.get("mem_used") or 0) / float(d["mem_total"])))
            if len(pt) > 1:
                record_telemetry(host, pt)
    except (OSError, ValueError, subprocess.TimeoutExpired) as e:
        print(f"home {host}: probe failed ({'timed out' if isinstance(e, subprocess.TimeoutExpired) else e})", file=sys.stderr, flush=True)
        with lock:
            home_tries[host] = {"at": now, "fails": min(t["fails"] + 1, 4)}
    finally:
        with lock: home_reading.discard(host)


def ensure_colab_stream(box):
    """Run one lightweight 1-second telemetry stream over an ALREADY-OPEN SSH control socket while
    someone is viewing the dashboard. Stops automatically 15 s after the last browser visit or if
    the control socket closes. Never starts a runtime or keeps an idle VM alive."""
    if not COLAB_SSH_CFG.exists() or not (LANES / f"{box}.json").exists() or not (LANES / f"cm-{box}").exists():
        return
    now = time.time()
    with lock:
        if box in colab_streams or now - colab_stream_retry.get(box, 0) < 5:
            return
        colab_streams.add(box)
        colab_stream_retry[box] = now

    def runner():
        cmd = "exec python3 -u -c " + shlex.quote((COLAB_DIR / "usage_stream.py").read_text())
        proc = None
        try:
            proc = subprocess.Popen(
                ["ssh", "-F", str(COLAB_SSH_CFG), "-o", "ControlMaster=no", "-o", "BatchMode=yes",
                 "-o", "ConnectTimeout=3", box, cmd],
                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL,
                text=True, bufsize=1,
            )
            fd = proc.stdout.fileno()
            cur = {}
            buf = ""
            while True:
                if time.time() - last_visit_ts > COLAB_STREAM_IDLE or not (LANES / f"cm-{box}").exists():
                    break
                r, _, _ = select.select([fd], [], [], 2.0)
                if not r:
                    if proc.poll() is not None:
                        break
                    continue
                chunk = os.read(fd, 4096)
                if not chunk:
                    break
                buf += chunk.decode("utf-8", errors="replace")
                while "\n" in buf:
                    line, buf = buf.split("\n", 1)
                    line = line.strip()
                    if line == "---":
                        if "cores" in cur:
                            ts_now = time.time()
                            cur["ts"] = ts_now
                            with lock:
                                colab_live[box] = dict(cur)
                            pt = dict(t=round(ts_now, 1))
                            if cur.get("cores"):
                                pt["cpu"] = min(100, round(100 * cur.get("load", 0) / cur["cores"]))
                            if cur.get("mem_total"):
                                pt["ram"] = min(100, round(100 * cur.get("mem_used", 0) / cur["mem_total"]))
                            if "gpu_pct" in cur:
                                pt["gpu"] = min(100, max(0, int(cur["gpu_pct"])))
                            if cur.get("vram_total"):
                                pt["vram"] = min(100, round(100 * cur.get("vram_used", 0) / cur["vram_total"]))
                            record_telemetry(box, pt)
                        cur = {}
                    else:
                        parts = line.split()
                        try:
                            if len(parts) >= 6 and parts[0] == "CPU" and parts[3] == "RAM":
                                cur.update(load=float(parts[1]), cores=int(parts[2]), mem_used=float(parts[4]), mem_total=float(parts[5]))
                            elif len(parts) >= 4 and parts[0] == "GPU":
                                cur.update(gpu_pct=int(float(parts[1])), vram_used=float(parts[2]), vram_total=float(parts[3]))
                            elif len(parts) == 6 and parts[0] == "JOB":
                                cur.setdefault("jobs", {})[int(parts[1])] = dict(cpu=float(parts[2]), mb=int(parts[3]), gpu=int(parts[4]), vram_mb=int(parts[5]))
                        except ValueError:
                            pass
        except OSError:
            pass
        finally:
            if proc is not None:
                try:
                    proc.terminate()
                    proc.wait(timeout=2)
                except Exception:
                    try: proc.kill()
                    except Exception: pass
            with lock:
                colab_streams.discard(box)

    threading.Thread(target=runner, daemon=True).start()


parsed = {}


def jsonl_raw(path):
    """Raw JSONL rows, re-parsed only when the file changes."""
    try: st = path.stat(); key = (st.st_mtime_ns, st.st_size)
    except OSError: return []
    if parsed.get(("raw", path), (None,))[0] == key: return parsed[("raw", path)][1]
    out = []
    try:
        for l in path.read_text(encoding="utf-8", errors="replace").splitlines():
            try: out.append(json.loads(l))
            except ValueError: pass
    except OSError: pass
    parsed[("raw", path)] = (key, out)
    return out


def jsonl(path):
    """The rows of a log, parsed again only when the file has changed."""
    try: st = path.stat(); key = (st.st_mtime_ns, st.st_size)
    except OSError: return []
    if parsed.get(path, (None,))[0] == key: return parsed[path][1]
    rows = parse(path); parsed[path] = (key, rows)
    return rows


def parse(path):
    try: lines = path.read_text().splitlines()
    except OSError: return []
    out = []
    for l in lines:
        try: e = json.loads(l); e["t"] = datetime.fromisoformat(e["ts"]).timestamp(); out.append(e)
        except (ValueError, KeyError, TypeError): pass     # a half-written last line
    return out


def balances():
    """Every logged balance per account, oldest first: colab-run's log, and our own readings where that log has a gap."""
    rows = {a: [] for a in ACCOUNTS}
    for e in jsonl(LOGS / "balance.jsonl"):
        if not isinstance(e.get("balance"), (int, float)): continue
        a = e.get("account") or "primary"
        if a in rows: rows[a].append(e)
    own = {a: [] for a in ACCOUNTS}
    for e in jsonl(DATA / "readings.jsonl"):
        if e.get("account") in own: own[e["account"]].append(e)
    for a, mine in own.items():
        times = [e["t"] for e in rows[a]]
        rows[a] += [e for e in mine if not any(abs(e["t"] - t) < 600 for t in times)]
        rows[a].sort(key=lambda e: e["t"])
    return rows


GROUPS = conf.groups()


def project_of(caller):
    """colab-run names a job by its folder. Folders of one project (COMPUTE_PROJECT_GROUPS) are shown together."""
    caller = (caller or "").split(":")[0]      # "folder:step" counts for the folder
    if not caller: return "Early jobs, no name kept", None
    if caller == "tmp": return "Quick tests", None
    for name, prefixes in GROUPS:
        if caller == name: return name, None
        for p in prefixes:
            if caller.lower().startswith(p) and len(caller) > len(p): return name, caller[len(p):]
    return caller, None


def account_of_box(box):
    return "primary" if str(box).endswith("-1") else "secondary"


def is_expiry_drop(prev, cur):
    """True when a balance drop is a Colab credit expiry/reset rather than runtime burn (idle on both readings, or huge drop while idle)."""
    drop = prev["balance"] - cur["balance"]
    if drop <= 0: return False
    c_idle = cur.get("active") == 0 and (cur.get("rate") or 0) == 0
    p_idle = prev.get("active") == 0 and (prev.get("rate") or 0) == 0
    return (c_idle and p_idle and drop > 2.0) or (c_idle and drop > 25.0)


def per_day(rows):
    days = {}
    day = lambda d: days.setdefault(d, dict(day=d, accounts={}, jobs=0, projects={}, estimated=0.0))
    for a, rs in rows.items():
        prev = None
        for e in rs:
            d = day(e["ts"][:10])["accounts"]
            d.setdefault(a, 0.0)
            if prev is not None and e["balance"] < prev["balance"] and not is_expiry_drop(prev, e):
                d[a] += prev["balance"] - e["balance"]
            prev = e
    for e in jsonl(LOGS / "history.jsonl"):
        d = day(e["ts"][:10]); units = e.get("est_units") or 0
        name, part = project_of(e.get("caller"))
        p = d["projects"].setdefault(name, dict(name=name, jobs=0, units=0.0, parts={}))
        d["jobs"] += 1; d["estimated"] += units; p["jobs"] += 1; p["units"] += units
        if part:
            q = p["parts"].setdefault(part, dict(name=part, jobs=0, units=0.0)); q["jobs"] += 1; q["units"] += units
    out = []
    for d in sorted(days.values(), key=lambda d: d["day"], reverse=True)[:30]:
        big = lambda xs: sorted(xs, key=lambda x: -x["units"])
        d["projects"] = big([{**p, "parts": big(p["parts"].values())} for p in d["projects"].values()])
        d["used"] = sum(d["accounts"].values())
        out.append(d)
    return out


def argv(pid):
    try: return Path(f"/proc/{pid}/cmdline").read_bytes().decode(errors="replace").split("\0")[:-1]
    except OSError: return []


def what(args):
    """What kind of work it is, for the workshop's tools: pictures, a check, or anything else."""
    text = " ".join(next((args[i + 1:] for i, x in enumerate(args) if x.endswith("colab-run")), [])).split(" -- ")[-1]
    if re.search(r"screenshot|\bshots?\b|\brender", text): return "pictures"
    if re.search(r"\b(?:check|test|tests|lint|vitest|pytest)\b", text): return "check"
    return "job"


def caller(pid, args):
    """colab-run's own rule for who a waiting job belongs to: COLAB_CALLER, else its worktree, else its folder."""
    try:
        for kv in Path(f"/proc/{pid}/environ").read_bytes().split(b"\0"):
            if kv.startswith(b"COLAB_CALLER="): return kv[13:].decode()
        path = os.readlink(f"/proc/{pid}/cwd")
    except OSError: return None
    parts = Path(path).parts
    for anchor in ("worktrees", "scratch", "projects"):
        if anchor in parts and parts.index(anchor) + 1 < len(parts): return parts[parts.index(anchor) + 1]
    return Path(path).name


def label(c):
    project, part = project_of(c)
    return dict(project=project, name=part or project)


def locks():
    out = {}
    try:
        for l in Path("/proc/locks").read_text().splitlines():
            f = l.split()
            if "->" not in f and len(f) > 5: out[f[5]] = f[4]
    except OSError: pass
    return out


def waiting_file(name):
    """The rows of one of colab-run's waiting lists whose job is still alive, read without taking a lock. colab-run empties a list and
    writes it again in one go, so one that is empty and was changed just now is read again."""
    p = LANES / name
    for _ in range(5):
        try: text = p.read_text(); fresh = time.time() - p.stat().st_mtime < .1
        except OSError: return []
        if text or not fresh: break
        time.sleep(.005)
    out = []
    for l in text.splitlines():
        f = l.split()
        try: row = (int(f[0]), float(f[1]), *f[2:7])
        except (ValueError, IndexError): continue
        if argv(row[0]): out.append(row)
    return out


RANK = {"high": 0, "normal": 1, "background": 2}


def rules(gpu, prio=None, gb=None):
    """A job's priority and the GPU memory it set aside. Jobs without them count as normal with 1 GB, as in colab-run."""
    try: gb = float(gb)
    except (TypeError, ValueError): gb = 1.0
    return dict(prio=prio if prio in RANK else "normal", gb=gb if gpu else None)


def waiting_notes():
    """colab-run's notes on waiting jobs (pid -> caller, prio, vram), read without a lock. Half written: read again, then do without."""
    for _ in range(5):
        try: d = json.loads((LANES / "queue.meta.json").read_text()); return d if isinstance(d, dict) else {}
        except OSError: return {}
        except ValueError: time.sleep(.005)
    return {}


def kicking():
    try: return KICK.read_text().strip().lower() in ("1", "on", "true", "yes")
    except OSError: return False


def lock_pid(path, held):
    try: st = path.stat(); return int(held.get(f"{os.major(st.st_dev):02x}:{os.minor(st.st_dev):02x}:{st.st_ino}") or 0)
    except (OSError, ValueError): return 0


def lock_held(path, held):
    try: st = path.stat(); return f"{os.major(st.st_dev):02x}:{os.minor(st.st_dev):02x}:{st.st_ino}" in held
    except OSError: return False


_srv_split_cache = {"ts": 0.0, "val": None}
_SRV_AGENT_KEYS = ("heavy-", "compute-job-", "computed", "agy ", "/agy", "/claude", "codex", "colab-run", "vitest", "oxlint", "playwright", "tsgo", "cpu-offload")
_SRV_APP_KEYS = ("postgres", "mysql", "redis", "docker", "containerd", "cloudflared", "nginx", "caddy", "chrom", *(w.lower() for w in conf.words("COMPUTE_SERVER_APPS")))


def server_mem_split(used_gb):
    """Split home server RAM into Our apps, Agents/jobs, and OS (cached 2 s, reads /proc directly)."""
    now = time.time()
    if _srv_split_cache["val"] is not None and now - _srv_split_cache["ts"] < 2:
        return _srv_split_cache["val"]
    page_gb = os.sysconf("SC_PAGE_SIZE") / 1073741824
    apps_gb = 0.0
    agents_gb = 0.0
    try:
        for name in os.listdir("/proc"):
            if not name.isdigit():
                continue
            p = f"/proc/{name}"
            try:
                st = open(f"{p}/statm").read().split()
                rss = int(st[1])
                priv_gb = rss * page_gb
                if priv_gb < 0.0005:
                    continue
                cmd = open(f"{p}/cmdline", "rb").read().replace(b"\x00", b" ").decode(errors="ignore")
                cg = open(f"{p}/cgroup").read()
            except OSError:
                continue
            low = (cmd + " " + cg).lower()
            if any(k in low for k in _SRV_AGENT_KEYS):
                agents_gb += priv_gb
            elif any(k in low for k in _SRV_APP_KEYS):
                apps_gb += priv_gb
    except OSError:
        return None
    raw_sum = apps_gb + agents_gb
    cap = used_gb * 0.9 if raw_sum > used_gb * 0.92 and used_gb > 0 else used_gb
    scale = (cap / raw_sum) if raw_sum > cap and raw_sum > 0 else 1.0
    a_gb = round(apps_gb * scale, 1)
    g_gb = round(agents_gb * scale, 1)
    os_gb = round(max(0.0, used_gb - a_gb - g_gb), 1)
    res = [
        dict(id="apps", label="Apps", gb=a_gb),
        dict(id="agents", label="Agents", gb=g_gb),
        dict(id="sys", label="OS", gb=os_gb),
    ]
    _srv_split_cache["ts"] = now
    _srv_split_cache["val"] = res
    return res


cpu_was = {"at": 0, "f": (0, 0), "cores": None}

def busy_cores():
    """Cores this server uses now. The load average takes minutes to fall after a job ends, so an idle machine looked busy."""
    f = [int(x) for x in Path("/proc/stat").read_text().split("\n", 1)[0].split()[1:9]]; now, cur, w = time.time(), (sum(f), f[3] + f[4]), cpu_was
    if now - w["at"] > 0.8:
        w.update(cores=os.cpu_count() * max(0, 1 - (cur[1] - w["f"][1]) / max(1, cur[0] - w["f"][0])), at=now, f=cur)
    return round(w["cores"], 2)


def server_metrics():
    """Instant, read-only load, memory, disk and uptime of this home server."""
    out = dict(online=True, ts=time.time())
    try: out["load"] = [busy_cores()]
    except (OSError, ValueError, IndexError): pass
    try:
        mi = {}
        for l in Path("/proc/meminfo").read_text().splitlines():
            f = l.split()
            if len(f) >= 2: mi[f[0].rstrip(":")] = int(f[1])
        if "MemTotal" in mi and "MemAvailable" in mi:
            tot = mi["MemTotal"] / 1048576; avail = mi["MemAvailable"] / 1048576
            out["mem_total"] = round(tot, 1); out["mem_used"] = round(max(0.0, tot - avail), 1)
            sp = server_mem_split(out["mem_used"])
            if sp: out["mem_split"] = sp
        if mi.get("SwapTotal", 0) > 0:
            st = mi["SwapTotal"] / 1048576; sf = mi.get("SwapFree", 0) / 1048576
            out["swap_total"] = round(st, 1); out["swap_used"] = round(max(0.0, st - sf), 1)
    except (OSError, ValueError): pass
    try:
        sv = os.statvfs("/")
        out["disk_total"] = round(sv.f_blocks * sv.f_frsize / 1073741824)
        out["disk_free"] = round(sv.f_bavail * sv.f_frsize / 1073741824)
    except OSError: pass
    for f in Path("/sys/class/drm").glob("card[0-9]/device/gpu_busy_percent"):      # the graphics inside the main chip
        try: out["gpu_pct"] = min(100, int(f.read_text())); break
        except (OSError, ValueError): pass
    try: out["uptime_s"] = int(float(Path("/proc/uptime").read_text().split()[0]))
    except (OSError, ValueError, IndexError): pass
    return out


def offload_label(path):
    try:
        raw = path.read_text().split(": ", 1)[1].split()[0].rsplit("/", 1)[-1]
        if raw in OFFLOAD_NAMES: return OFFLOAD_NAMES[raw]
        if raw in KNOWN_OFFLOAD: return f"{raw} job"
    except (OSError, IndexError): pass
    return "Background job"


def home_jobs(held):
    """Running and waiting jobs on your own machines from their lock and live files. No locks taken."""
    by = {m["id"]: dict(running=[], waiting=[]) for m in HOME_SPECS}
    live = []
    live_dir = HEAVY_STATE / "live"
    if live_dir.is_dir():
        for f in sorted(live_dir.iterdir()):
            if "." in f.name or not f.is_file(): continue
            try:
                pid_s, lane, name, place, asked, started, limit, born, *slot = f.read_text().rstrip("\n").split("\t")
                if Path(f"/proc/{int(pid_s)}/stat").read_text().rsplit(")", 1)[1].split()[19] != born: continue
                live.append(dict(pid=int(pid_s), lane=lane, name=name, place="" if place == "-" else place, asked=int(asked),
                                 started=int(started), memory=limit == "-1", slot=slot[0] if slot else ""))
            except (OSError, ValueError, IndexError): continue
    live.sort(key=lambda j: j["asked"])

    def add_heavy(mid, lock_name, lanes):
        if mid not in by: return
        mine = [j for j in live if j["lane"] in lanes]
        for j in mine:
            item = dict(pid=j["pid"], machine=mid, name=j["name"], place=j["place"], lane=j["lane"], slot=j["slot"])
            if j["started"]: by[mid]["running"].append(dict(item, since=j["started"]))
            else: by[mid]["waiting"].append(dict(item, since=j["asked"], memory=j["memory"]))
        if lock_held(HEAVY_CACHE / lock_name, held) and not any(j["started"] or (j["memory"] and j["lane"] == "big") for j in mine):
            try: since = (HEAVY_CACHE / lock_name).stat().st_mtime
            except OSError: since = time.time()
            by[mid]["running"].append(dict(machine=mid, name="Another job", place="", lane=lanes[0], slot="", since=since))

    add_heavy("server", "heavy-checks.lock", ("server", "pool"))
    add_heavy("server", "heavy-checks-big.lock", ("big",))
    add_heavy("mac", "heavy-checks-mac.lock", ("mac",))

    for mid, rel in (("pc", "cpu-offload/pc.lock"), ("mac", "cpu-offload/mac.lock"), ("mac", "cpu-offload/mac-2.lock")):
        p = HEAVY_CACHE / rel
        if mid in by and lock_held(p, held):
            try: since = p.stat().st_mtime
            except OSError: since = time.time()
            by[mid]["running"].append(dict(pid=lock_pid(p, held), machine=mid, name=offload_label(p), place="", lane="offload", slot="", since=since))
    return by


def home_recent_and_week(now):
    """Last finished jobs and 7-day summary across your own machines."""
    h_rows = jsonl_raw(HEAVY_STATE / "jobs.jsonl")
    o_rows = jsonl_raw(OFFLOAD_HISTORY)
    week_cut = now - 7 * 86400
    week_h = [j for j in h_rows if isinstance(j.get("asked"), (int, float)) and j["asked"] >= week_cut and j.get("lane") != "colab"]
    first_h = min((j["asked"] for j in h_rows if isinstance(j.get("asked"), (int, float))), default=None)
    offloaded_wk = 0
    done = []

    for j in h_rows[-40:]:
        lane = j.get("lane")
        if lane == "colab" or not isinstance(j.get("asked"), (int, float)): continue
        mid = "mac" if lane == "mac" else "server"
        status, ok = HEAVY_OUTCOMES.get(j.get("outcome"), (str(j.get("outcome") or "Ended"), None))
        waited = j.get("waited") or 0; took = j.get("seconds") or 0
        done.append(dict(machine=mid, name=j.get("name") or "Job", place=j.get("place") or "", lane=lane,
                         slot=str(j.get("slot") or ""), at=j["asked"] + waited + took, took=took, waited=waited,
                         peak_gb=round(j["peak_mb"] / 1024, 1) if j.get("peak_mb") and mid == "server" else None,
                         ok=ok, status=status))

    for j in o_rows:
        try: t0 = datetime.fromisoformat(j["start"]).timestamp()
        except (KeyError, ValueError, TypeError): continue
        if t0 >= week_cut: offloaded_wk += 1
    for j in o_rows[-25:]:
        mid = j.get("machine")
        if mid not in ("pc", "mac"): continue
        try: t0 = datetime.fromisoformat(j["start"]).timestamp()
        except (KeyError, ValueError, TypeError): continue
        status, ok = OFFLOAD_OUTCOMES.get(j.get("outcome"), (str(j.get("outcome") or "Ended"), None))
        run_s = j.get("run_s") or 0; copy_s = j.get("copy_s") or 0
        prog = j.get("program") or "other"
        name = OFFLOAD_NAMES.get(prog, f"{prog} job" if prog != "other" else "Batch job")
        done.append(dict(machine=mid, name=name, place="", lane="offload", slot="", at=t0 + run_s + copy_s,
                         took=round(run_s + copy_s), waited=0, peak_gb=None, ok=ok, status=status))

    done.sort(key=lambda x: x["at"], reverse=True)
    week = dict(
        jobs=len(week_h), waited_s=sum(j.get("waited") or 0 for j in week_h),
        memory=sum(j.get("outcome") == "memory" for j in week_h),
        limit=sum(j.get("outcome") == "limit" for j in week_h),
        offloaded=offloaded_wk,
        since=first_h if first_h and first_h > week_cut else None,
    )
    return done[:15], week


def home_state(now, held):
    """Combined status for your own machines."""
    jobs = home_jobs(held)
    with lock: mine, busy, t = dict(home_last), set(home_reading), dict(home_tries)
    machines = []
    for spec in HOME_SPECS:
        mid = spec["id"]
        m = dict(spec, running=jobs[mid]["running"], waiting=jobs[mid]["waiting"])
        if mid == "server":
            sm = server_metrics()
            m.update(sm, stale=False, failing=False, checking=False)
            pt = dict(t=round(now, 1))
            if sm.get("load"):
                pt["cpu"] = min(100, round(100 * sm["load"][0] / spec["threads"]))
            if sm.get("mem_total"):
                pt["ram"] = min(100, round(100 * sm.get("mem_used", 0) / sm["mem_total"]))
            if sm.get("gpu_pct") is not None: pt["gpu"] = sm["gpu_pct"]
            if len(pt) > 1:
                record_telemetry("server", pt)
        else:
            rec = mine.get(mid)
            m["checking"] = mid in busy
            m["failing"] = t.get(mid, {}).get("fails", 0) > 0 and (not rec or rec.get("online"))
            if rec:
                m.update(rec)
                m["stale"] = now - rec["ts"] > HOME_STALE
            else:
                m["online"] = None; m["stale"] = False
            if mid == "pc":
                base_threads = spec.get("offload_threads", 10)
                vm_cpus = int(m.get("vm_cpus") or 0) if m.get("online") and not m.get("gaming") else 0
                vm_cpus = max(0, min(vm_cpus, base_threads))
                m["offload_threads"] = base_threads - vm_cpus
                if vm_cpus > 0:
                    m["vm_cpus"] = vm_cpus
                    m["vm_name"] = m.get("vm_name") or "VM"
                else:
                    m.pop("vm_cpus", None)
                    m.pop("vm_name", None)
        with lock:
            m["history"] = list(telemetry_hist.get(mid, [])[-60:])
        machines.append(m)
    recent_h, week_h = home_recent_and_week(now)
    return dict(machines=machines, recent=recent_h, week=week_h, checking=bool(busy))


def jobs_now(held=None):
    """(running, waiting) over all machines, from colab-run's own files, so it also holds while Colab does not answer.
    GPU jobs wait in one line (gpu.line): high, normal, background, and within each the first to ask first. Jobs older than that line are only in their machine's own list.
    Each CPU machine has its own line."""
    held, run, wait, notes = held if held is not None else locks(), [], {}, waiting_notes()
    where = lambda box: dict(box=box, kind=BOX.match(box)[1], account=account_of_box(box)) if BOX.match(box or "") else dict(box=None, kind=None, account=None)
    for p in sorted(LANES.glob("pool-*.lane.*")):
        box = p.name.split(".lane.")[0]
        try: st = p.stat(); pid = held.get(f"{os.major(st.st_dev):02x}:{os.minor(st.st_dev):02x}:{st.st_ino}"); text = p.read_text().split() if pid else []
        except OSError: continue
        if text: run.append(dict(label(text[0]), pid=int(pid), since=st.st_mtime, what=what(argv(pid)), **where(box), **rules(not box.startswith("pool-cpu"), *(text[3:4] or [None]), *text[5:6])))
    def add(pid, at, box, who, gpu, prio=None, gb=None):
        if pid in wait: return
        a = argv(pid); n = notes.get(str(pid)); n = n if isinstance(n, dict) else {}; who = who if who and who != "?" else n.get("caller")
        wait[pid] = dict(label(who if who and who != "?" else caller(pid, a)), pid=pid, since=at, what=what(a), gpu=gpu, **where(box), **rules(gpu, prio or n.get("prio"), gb or n.get("vram")))
    for r in waiting_file("gpu.line"): add(r[0], r[1], r[2] if len(r) > 2 else None, r[3] if len(r) > 3 else None, True, r[4] if len(r) > 4 else None, r[6] if len(r) > 6 else None)
    for p in sorted(LANES.glob("pool-*.queue")):
        for r in waiting_file(p.name): add(r[0], r[1], p.stem, None, not p.stem.startswith("pool-cpu"))
    return sorted(run, key=lambda j: j["since"]), sorted(wait.values(), key=lambda j: (RANK[j["prio"]], j["since"]))


def refused():
    """When Colab last said it had none of a kind free (the primary account, the one that asks for the bigger GPUs)."""
    out = {}
    for k in KINDS:
        if "asks" not in k: continue
        try: at, _, why = (LANES / f"{k['asks']}-refused").read_text().partition(" "); at = float(at)
        except (OSError, ValueError): continue
        if "no capacity" in why: out[k["id"]] = at
    return out


def describe(acct, machines, running, queued):
    """Machines with the jobs on them. Names come from the CLI's own list, matched on the machine's address."""
    names = {}
    try:
        for n, v in json.loads(Path(ACCOUNTS[acct]["sessions"]).read_text()).items(): names[v.get("endpoint")] = n
    except (OSError, ValueError, KeyError, AttributeError): pass
    now = time.time()
    with lock:
        live_snap = dict(colab_live)
        hist_snap = {k: list(v[-60:]) for k, v in telemetry_hist.items()}
    out = []
    for m in machines:
        name = names.get(m["endpoint"]); ours = bool(name and (LANES / f"{name}.json").exists()); started = None
        if ours:
            try: started = json.loads((LANES / f"{name}.json").read_text()).get("started")
            except (OSError, ValueError): pass
        run, wait = ([j for j in js if ours and j["box"] == name] for js in (running, queued))
        kind = BOX.match(name or ""); gpu = str(m["accelerator"]).lower()
        kind = kind[1] if kind else "cpu" if gpu == "none" else gpu if gpu in [k["id"] for k in KINDS] else None
        lv = live_snap.get(name) if ours else None
        if lv and now - lv.get("ts", 0) > COLAB_LIVE_STALE: lv = None
        out.append(dict(id=kind, box=name, kind=m["kind"], accelerator=m["accelerator"], high_ram=m["high_ram"], known=ours, started=started, running=run, queue=wait, live=lv, history=hist_snap.get(name, []) if ours else []))
    return sorted(out, key=lambda m: m["kind"] == "DEFAULT")


def per_hour(rows, now):
    """Units used in each of the last 24 clock hours, from the same drops as per_day. None for an hour before counting started."""
    top = int(now // 3600) * 3600; first = min((rs[0]["t"] for rs in rows.values() if rs), default=now)
    out = [dict(t=top - 3600 * i, accounts={}, used=0.0, known=top - 3600 * i + 3600 > first) for i in range(23, -1, -1)]
    for a, rs in rows.items():
        for prev, e in zip(rs, rs[1:]):
            i = 23 - (top - int(e["t"] // 3600) * 3600) // 3600
            if e["balance"] < prev["balance"] and not is_expiry_drop(prev, e) and 0 <= i < 24:
                d = prev["balance"] - e["balance"]; h = out[i]; h["accounts"][a] = h["accounts"].get(a, 0) + d; h["used"] += d
    return out


GAP = 900      # readings come every 5 minutes; a longer silence is time nobody measured, so it is not counted as on or off


def on_hours(rows):
    """Per day, newest first: how long at least one Colab machine was on, on any account, and how long one with a GPU was.
    A reading holds until the next one. Seconds; `spans` are the measured stretches [from, to, 0 off | 1 on | 2 on with a GPU]."""
    runs = []                   # [from, to, 0 none on | 1 on | 2 on with a GPU], back-to-back readings of one account joined
    for rs in rows.values():
        for e, nxt in zip(rs, rs[1:]):
            if not 0 < nxt["t"] - e["t"] <= GAP: continue
            level = 0 if not e.get("active") else 2 if (e.get("rate") or 0) >= 1 else 1      # CPU machines are 0.17 to 0.26 an hour each, the smallest GPU 2.17
            if runs and runs[-1][1] == e["t"] and runs[-1][2] == level: runs[-1][1] = nxt["t"]
            else: runs.append([e["t"], nxt["t"], level])
    return by_day(runs)


def by_day(runs):
    """Overlapping stretches [from, to, level 0 | 1 | 2] cut at midnight, the highest level winning. Newest day first."""
    midnight = lambda t, plus=0: datetime.combine(datetime.fromtimestamp(t).date() + timedelta(days=plus), datetime.min.time()).timestamp()
    cuts = {t for r in runs for t in r[:2]}
    if cuts:
        m = midnight(min(cuts))
        while m <= max(cuts): cuts.add(m); m = midnight(m, 1)
    cuts, days, change = sorted(cuts), {}, {}
    for a, b, level in runs: change.setdefault(a, [0, 0, 0])[level] += 1; change.setdefault(b, [0, 0, 0])[level] -= 1
    d, open_ = None, [0, 0, 0]  # how many runs of each level cover the stretch we are at
    for a, b in zip(cuts, cuts[1:]):
        open_ = [n + c for n, c in zip(open_, change.get(a, (0, 0, 0)))]
        level = next((l for l in (2, 1, 0) if open_[l]), None)
        if level is None: continue
        if not d or a >= d["end"]: d = days[midnight(a)] = dict(day=datetime.fromtimestamp(a).date().isoformat(), start=midnight(a), end=midnight(a, 1), on=0.0, gpu=0.0, measured=0.0, spans=[])
        d["measured"] += b - a; d["on"] += b - a if level else 0; d["gpu"] += b - a if level == 2 else 0
        if d["spans"] and d["spans"][-1][1:] == [a, level]: d["spans"][-1][1] = b
        else: d["spans"].append([a, b, level])
    return [days[k] for k in sorted(days, reverse=True)[:30]]


def wait_days(now):
    """Per day, newest first: how long at least one job stood in line (`on`), or in line for a GPU (`gpu`), as in on_hours; the longest single
    wait and how many jobs waited over a minute, on the day the wait ended. Waits of 5 seconds or less are only the start-up."""
    waits = [[q, s or e or now, gpu, node, not (s or e)] for q, s, e, gpu, node in every("waits", 5, lambda: ask(COMPUTED_DB,
        "SELECT queued_at, started_at, ended_at, req_vram_gb > 0, node_id FROM jobs WHERE queued_at > ?", (now - 31 * 86400,))) or []]
    first = min((w[0] for w in waits), default=now); by_node = {}
    for w in waits: by_node.setdefault(w[3], []).append(w)
    for e in jsonl(LOGS / "history.jsonl"):
        if "queue_s" not in e: continue
        a = e["t"] - (e.get("total_s") or 0); b = a + e["queue_s"]; first = min(first, a)
        if b - a <= 5: continue
        # a job the scheduler sent may wait again inside colab-run: one wait, not two
        same = next((w for w in by_node.get(e.get("box"), []) if w[1] - w[0] > 5 and -2 <= a - w[1] < 10), None)
        if same: same[1] = b
        else: box = BOX.match(str(e.get("box"))); waits.append([a, b, not box or not box[1].startswith("cpu"), None, False])
    waits = [w for w in waits if w[1] - w[0] > 5]
    if first >= now: return []
    days = by_day([[first, now, 0]] + [[a, min(b, now), 2 if gpu else 1] for a, b, gpu, *_ in waits])
    for d in days:
        mine = [w for w in waits if d["start"] <= w[1] < d["end"]]
        d.update(longest=max((w[1] - w[0] for w in mine), default=0), over_minute=sum(w[1] - w[0] > 60 for w in mine), still=sum(w[4] for w in mine))
    return days


def recent():
    """The last finished jobs, newest first. ok is None when colab-run did not note how it ended."""
    out = []
    for e in reversed(jsonl(LOGS / "history.jsonl")[-15:]):
        box = BOX.match(str(e.get("box")))
        out.append(dict(label(e.get("caller")), at=e["t"], kicked=bool(e.get("kicked")), ok=None if e.get("rc") is None or e.get("kicked") else e["rc"] == 0, took=e.get("total_s"), waited=e.get("queue_s"),
                        units=e.get("est_units"), box=box and box[0], kind=box and box[1], account=account_of_box(e.get("box")) if box else None))
    return out


def finished():
    """The newest finished job of each project, for the workers who walk out or take a break."""
    out = {}
    for e in reversed(jsonl(LOGS / "history.jsonl")):
        w = label(e.get("caller")); out.setdefault(w["name"], dict(w, at=e["t"], units=e.get("est_units") or 0))
        if len(out) == 4: break
    return list(out.values())


def computed_status():
    """Read live nodes, leases, queues, learned limits, and recent jobs from computed in one socket call."""
    if not COMPUTED_SOCK.exists():
        return None
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        s.settimeout(1.2)
        s.connect(str(COMPUTED_SOCK))
        s.sendall(b'{"op":"status","limit":150}\n')      # more than the lists show: enough for every machine, and to find each job's twin in the older logs
        chunks = []
        while True:
            b = s.recv(65536)
            if not b:
                break
            chunks.append(b)
            if b"\n" in b:
                break
        line = b"".join(chunks).split(b"\n", 1)[0]
        d = json.loads(line.decode("utf-8"))
        return d if isinstance(d, dict) and d.get("ok") else None
    except (OSError, ValueError):
        return None
    finally:
        s.close()


VALUE_FLAGS = {"--cpus", "--vram", "--gpu-mem", "--prio", "--priority", "--needs", "--project", "--kind", "--label", "--items", "--privacy", "--on", "--in", "--out", "--timeout", "--cwd", "--profile"}
KEEP_ENDED = 8      # finished jobs kept for each machine
SHELLS = {"bash", "sh", "zsh"}; RUNNERS = {"env", "timeout", "nice", "ionice", "nohup", "exec", "time", "command", "npx", "bunx", "uv", "xvfb-run"}
PLAIN = re.compile(r"[A-Za-z][\w:-]{0,23}$"); SCRIPT = re.compile(r"[\w./@+ -]+\.(py|sh|js|cjs|mjs|ts|tsx|rb|go|blend)$")


def program(words, deep=0):
    """The program and script a command runs, like "bash stage.sh". Never the rest of the command: that can hold a password."""
    words = list(words)
    if len(words) == 1 and re.search(r"\s", words[0]): words = ["sh", "-c", words[0]]      # colab-run gets the command as one string
    while words and (re.match(r"\w+=", words[0]) or words[0].rsplit("/", 1)[-1] in RUNNERS or words[0].startswith("-") or re.match(r"\d+[smh]?$", words[0])): words.pop(0)
    if not words: return ""
    name = words[0].rsplit("/", 1)[-1]
    if name in SHELLS and deep < 3:
        inline = next((words[i + 1] for i, w in enumerate(words[:-1]) if re.match(r"-\w*c$", w)), None)
        if inline is not None:
            for part in re.split(r"&&|\|\||[;|\n]", inline):
                try: w = shlex.split(part)
                except ValueError: w = part.split()
                while w and re.match(r"\w+=", w[0]): w.pop(0)
                if w and w[0] not in ("cd", "export", "set", "source", ".", "mkdir", "echo", "ulimit", "trap", "(", "{"): return program(w, deep + 1)
            return "a short shell command"
    if not re.match(r"[\w.+-]{1,40}$", name): return "a short shell command"
    file = next((w for w in words[1:8] if SCRIPT.match(w)), None)
    if file: return f"{name} {file.rsplit('/', 1)[-1]}"
    return f"{name} {words[1]}" if len(words) > 1 and name in ("pnpm", "npm", "yarn", "vp", "go", "cargo", "git", "docker", "bun", "expo", "make") and PLAIN.match(words[1]) else name


def command_facts(args):
    """What `compute` or colab-run was told: the program, its time limit, and how many files go there and back."""
    i = next((n + 1 for n, a in enumerate(args) if a.rsplit("/", 1)[-1] in ("compute", "colab-run")), None)
    if i is None: return {}
    out = dict(kind="", on="", limit=0, files_in=0, files_out=0)
    if i < len(args) and args[i] in ("run", "repo", "big", "pool", "server", "mac", "gpu", "pc", "colab"): i += 1
    while i < len(args) and args[i].startswith("-"):
        a = args[i]; i += 1
        if a == "--": break
        if a in VALUE_FLAGS and i < len(args):
            v = args[i]; i += 1
            if a == "--in": out["files_in"] += 1
            elif a == "--out": out["files_out"] += 1
            elif a == "--kind": out["kind"] = v
            elif a == "--label": out["label"] = v
            elif a == "--on": out["on"] = v
            elif a == "--timeout" and v.isdigit(): out["limit"] = int(v)
    return dict(out, runs=program(args[i:]))


def only_on(args):
    """The one machine a waiting job can run on, when it asked for one: `compute mac`, `compute server`, or --needs."""
    i = next((n + 1 for n, a in enumerate(args) if a.rsplit("/", 1)[-1] == "compute"), len(args)); needs = []
    if args[i:i + 1] == ["server"]: return "server"
    if args[i:i + 1] == ["mac"]: return "mac"
    i += 1
    while i < len(args) and args[i].startswith("-") and args[i] != "--":
        if args[i] == "--needs": needs += args[i + 1:i + 2]
        i += 2 if args[i] in VALUE_FLAGS else 1
    needs = {x.strip().lower() for n in needs for x in n.split(",")}
    return "mac" if needs & {"macos", "mac"} else "pc" if "pc" in needs else None


def newest(rows, machine):
    """The last jobs of every machine, newest first: a busy one must not push the others out."""
    seen, out = {}, []
    for j in sorted(rows, key=lambda j: j.get("at") or 0, reverse=True):
        k = machine(j); seen[k] = seen.get(k, 0) + 1
        if seen[k] <= KEEP_ENDED: out.append(j)
    return out


def stat_of(pid):
    """(parent, seconds since the epoch when it started)."""
    try: f = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split(); return int(f[1]), BOOT + int(f[19]) / os.sysconf("SC_CLK_TCK")
    except (OSError, IndexError, ValueError): return 0, 0


BOOT = next(int(l.split()[1]) for l in Path("/proc/stat").read_text().splitlines() if l.startswith("btime"))


def compute_procs():
    """Every `compute` command running now: pid -> when it started."""
    out = {}
    for p in Path("/proc").iterdir():
        if not p.name.isdigit(): continue
        try:
            if (p / "comm").read_text().strip() == "compute": out[int(p.name)] = stat_of(p.name)[1]
        except OSError: continue
    return out


def owner(pid, procs):
    """The `compute` command a job's process belongs to, if any."""
    for _ in range(12):
        if pid in procs: return pid
        if not pid or pid == 1: return None
        pid = stat_of(pid)[0]


def chat_id(pid):
    try: env = Path(f"/proc/{pid}/environ").read_bytes().split(b"\0")
    except OSError: return ""
    for kv in env:
        if kv.startswith(b"COMPUTE_CHAT_ID="): return kv[16:].decode(errors="replace")
    return ""


def usual_times():
    """Median run time of finished jobs, by project and kind, once there are three."""
    by = {}
    for proj, kind, took in ask(COMPUTED_DB, "SELECT project, caller, ended_at - started_at FROM jobs WHERE status = 'done' AND started_at IS NOT NULL ORDER BY id DESC LIMIT 1000"): by.setdefault((proj, kind), []).append(took)
    return {k: round(statistics.median(v)) for k, v in by.items() if len(v) >= 3}


scope_cpu = {}      # scheduler job -> (when, CPU seconds so far, cores in use)

def server_use(job_id):
    """What a scheduler job on this server uses now: cores and memory of its own group."""
    try:
        d = next(SCOPES.glob(f"compute-job-{job_id}-*.scope")); now = time.time()
        used = int((d / "cpu.stat").read_text().split()[1]) / 1e6; at, was, cores = scope_cpu.get(job_id, (0, used, None))
        if now - at > 0.8:
            if at: cores = max(0.0, (used - was) / (now - at))
            scope_cpu[job_id] = (now, used, cores)
            for k in [k for k, v in scope_cpu.items() if now - v[0] > 60]: del scope_cpu[k]
        return dict(cpu=None if cores is None else round(cores, 1), mb=scope_mb(job_id))
    except (OSError, ValueError, IndexError, StopIteration): return None


def home_use(m, pid):
    """What one job uses on the PC or Mac. pid is the process here that runs it, or the `compute` that started that one."""
    uses = m.get("job_uses") or {}
    if len(m["running"]) == 1 and len(uses) == 1: return next(iter(uses.values()))
    for k, u in uses.items():
        try:
            if k and (int(k) == pid or int(Path(f"/proc/{k}/stat").read_text().rsplit(")", 1)[1].split()[1]) == pid): return u
        except (OSError, ValueError, IndexError): pass


def add_use(jobs, home):
    """How much of its machine each running job uses now, where the machine can tell."""
    with lock: live = {b: dict(v) for b, v in colab_live.items() if time.time() - v.get("ts", 0) <= COLAB_LIVE_STALE}
    machines = {m["id"]: m for m in home.get("machines") or []}
    for j in jobs:
        u = None
        if j.get("box") in live:
            lv = live[j["box"]]; g = (lv.get("jobs") or {}).get(j.get("pid"))
            if g: u = dict(cpu=round(g["cpu"], 1), cores=lv["cores"], mb=g["mb"], mem_gb=lv["mem_total"], **(dict(gpu=g["gpu"], vram_mb=g["vram_mb"], vram_gb=lv["vram_total"]) if lv.get("vram_total") else {}))
        elif m := machines.get(j.get("machine")):
            g = server_use((j.get("info") or {}).get("id")) if m["id"] == "server" else home_use(m, j.get("pid")) if not m.get("stale") else None
            if g: u = dict(g, cores=m["threads"], mem_gb=m.get("mem_total") or m["ram"])
        if u: j.setdefault("info", {})["use"] = u


def scope_mb(job_id):
    """Memory a scheduler job on this server uses now, from its own group."""
    try: return round(int((next(SCOPES.glob(f"compute-job-{job_id}-*.scope")) / "memory.current").read_text()) / 1048576)
    except (OSError, ValueError, StopIteration): return None


def folder_of(pid):
    try: return os.readlink(f"/proc/{pid}/cwd")
    except OSError: return ""


def add_details(jobs, ended=()):
    """Name each job and say more about the ones on now, from the process that runs them and what `compute` wrote down (jobnames.py makes the words).
    `pid` stays here; the page does not need it."""
    ids, notes, known = set(), {}, records.read()
    for j in ended:
        r = notes[id(j)] = known.get(j.pop("job_id", None)) or {}
        if r.get("chat"): ids.add(r["chat"])
    for j in jobs:
        pid = j.pop("cmd_pid", None) or j.get("pid"); j.pop("pid", None)
        d = j.setdefault("info", {})
        if pid:
            args = argv(pid); f = command_facts(args); d.update({k: v for k, v in f.items() if v and k not in ("kind", "on", "label")}); d["chat"] = chat_id(pid)
            if args: notes[id(j)] = dict(cmd=args, cwd=folder_of(pid), kind=f.get("kind"), label=f.get("label"), chat=d["chat"])
            if d["chat"]: ids.add(d["chat"])
        r = known.get(d.get("id"))
        if r:
            notes[id(j)] = dict(notes.get(id(j)) or {}, **r); d["chat"] = d.get("chat") or r.get("chat") or ""
            if d["chat"]: ids.add(d["chat"])
    ids = sorted(ids)
    names = every("jobchats:" + ",".join(ids), 60, lambda: chat_titles(ids)) or {}
    for k in [k for k in gate_cache if k.startswith("jobchats:") and k != "jobchats:" + ",".join(ids)]: gate_cache.pop(k, None)
    for j in jobs:
        c = j["info"].pop("chat", ""); c = names.get(c, "A chat" if c else "")
        if c: j["info"]["chat"] = c
        if name_it(j, notes.get(id(j)), names.get((notes.get(id(j)) or {}).get("chat"), "")): j["info"] = {k: v for k, v in j["info"].items() if k not in ("chat", "runs")}
    for j in ended: name_it(j, notes[id(j)], names.get(notes[id(j)].get("chat"), ""))


def name_it(j, record, chat):
    """Put title, detail and area on a job. True for one from a private folder: then nothing else here may say what it was."""
    project, kind = j.pop("raw", None) or (j.get("place") or j.get("project"), "" if j["name"] == j.get("project") else j["name"])
    n = jobnames.name_job(project, kind, record, chat=chat); j.update(title=n["title"], detail=n["detail"], area=n["area"])
    if n["private"]: j["name"] = n["title"]; j.update({k: "" if k == "place" else n["title"] for k in ("place", "project") if k in j})
    return n["private"]


def merge_computed(cs, running, queued, home, rec):
    """Merge live leases, queued jobs, and SQLite history from computed into the dashboard state."""
    if not cs:
        return
    home_by = {m["id"]: m for m in home.get("machines") or []}
    procs = every("procs", 2, compute_procs) or {}
    placed = [j for m in home_by.values() for j in (m.get("running") or []) + (m.get("waiting") or [])] + running + queued
    by_cmd = {}                                # compute command -> the job its colab-run, heavy or cpu-offload already shows
    for j in placed:
        c = owner(j.get("pid"), procs)
        if c: j["cmd_pid"] = c; by_cmd[c] = j
    usual, free = every("usual", 30, usual_times) or {}, dict(procs)

    def command_of(j):
        """The scheduler names the process that asked. When it does not say, take the command of that kind that started just before the job was written down."""
        if j.get("pid"): return j["pid"] if j["pid"] in procs else None
        at, best = j.get("queued_at") or 0, None
        for pid, born in free.items():
            if -0.1 <= at - born <= 5 and (best is None or born > free[best]):
                f = command_facts(argv(pid)); kind, on = f.get("kind"), f.get("on") or ""
                if (not kind or kind == j.get("caller")) and (not on.startswith("pool-") or not j.get("node_id") or on == j["node_id"]): best = pid
        if best: del free[best]
        return best

    def facts(j):
        start = j.get("started_at"); d = dict(id=j.get("id"), cores=j.get("req_cpus"), usual=usual.get((j.get("project"), j.get("caller"))))
        if start and start - (j.get("queued_at") or start) >= 1: d["waited"] = round(start - j["queued_at"])
        return {k: v for k, v in d.items() if v}

    def box_meta(node_id):
        m = BOX.match(node_id or "")
        return dict(box=node_id, kind=m[1], account=account_of_box(node_id)) if m else dict(box=None, kind=None, account=None)

    for j in cs.get("running") or []:
        node = j.get("node_id") or ""
        proj = j.get("project") or "misc"
        caller = j.get("caller") or "job"
        since = j.get("started_at") or j.get("queued_at") or time.time()
        pid = command_of(j); shown = by_cmd.get(pid); info = facts(j)
        if shown:                              # the same job, already found by its lock: one row, with the better name
            shown["info"] = info; shown["raw"] = (proj, caller)
            if shown.get("machine"): shown.update(name=caller, place=proj)
            else: shown.update(project=label(proj)["project"], name=caller)
        elif node in home_by:
            home_by[node]["running"].append(dict(cmd_pid=pid, info=info, machine=node, name=caller, place=proj, lane="compute", slot=str(j.get("id") or ""), since=since))
        elif BOX.match(node):                  # given a machine, but colab-run has no place there yet: connecting or sending files
            running.append(dict(project=label(proj)["project"], name=caller, cmd_pid=pid, info=dict(info, starting=True), since=since, what="job", **box_meta(node),
                                **rules(not node.startswith("pool-cpu"), j.get("priority"), j.get("req_vram_gb"))))

    for j in cs.get("queued") or []:
        node = j.get("node_id") or ""
        proj = j.get("project") or "misc"
        caller = j.get("caller") or "job"
        since = j.get("queued_at") or time.time()
        vram = j.get("req_vram_gb") or 0; pid = command_of(j); info = facts(j)
        if node in home_by:
            home_by[node]["waiting"].append(dict(cmd_pid=pid, info=info, machine=node, name=caller, place=proj, lane="compute", slot="", since=since, memory=False))
        else:
            queued.append(dict(only_on=only_on(argv(pid)) if pid else None, project=label(proj)["project"], name=caller, cmd_pid=pid, info=info, since=since, what="job", gpu=bool(vram > 0), **box_meta(node),
                               **rules(bool(vram > 0), j.get("priority"), vram or None)))

    # Merge SQLite finished/lost jobs so crashed runs also show up in recent history.
    def twin(rows, at, took):
        """The same run in heavy's or colab-run's own log, which does not say what it was. Taken out, so it shows once."""
        i = next((i for i, x in enumerate(rows) if not x.get("job_id") and abs((x.get("at") or 0) - at) <= 3 and (x.get("took") or 0) <= took + 3), None)
        return rows.pop(i) if i is not None else {}

    status_map = {"done": ("Finished", True), "failed": ("Failed", False), "lost": ("Stopped early", None)}
    h_rec = home.get("recent") or []
    for j in cs.get("recent") or []:
        node = j.get("node_id") or ""
        st_lbl, ok = status_map.get(j.get("status"), (str(j.get("status") or "Ended"), None))
        at = j.get("ended_at") or j.get("queued_at") or 0
        started = j.get("started_at") or j.get("queued_at") or at
        took = max(0, round(at - started))
        waited = max(0, round(started - (j.get("queued_at") or started)))
        if node in home_by:
            old = twin([x for x in h_rec if x["machine"] == node], at, took); h_rec[:] = [x for x in h_rec if x is not old]
            peak_gb = round(j["peak_ram_mb"] / 1024, 1) if j.get("peak_ram_mb") else old.get("peak_gb")
            h_rec.append(dict(job_id=j.get("id"), machine=node, name=j.get("caller") or "job", place=j.get("project") or "", lane="compute",
                              slot="", at=at, took=took, waited=waited, peak_gb=peak_gb, ok=ok, status=st_lbl))
        elif BOX.match(node):
            m = BOX.match(node); old = twin([x for x in rec if x.get("kind") == m[1] and x.get("account") == account_of_box(node)], at, took); rec[:] = [x for x in rec if x is not old]
            rec.append(dict(label(j.get("project") or "misc"), job_id=j.get("id"), raw=(j.get("project") or "misc", j.get("caller") or "job"), at=at, kicked=old.get("kicked", False), ok=None if old.get("kicked") else ok, took=took, waited=waited,
                            units=old.get("units") if j.get("est_units") is None else j["est_units"], box=node, kind=m[1], account=account_of_box(node)))
    home["recent"] = newest(h_rec, lambda j: j["machine"])
    rec[:] = newest(rec, lambda j: j.get("box") or j.get("kind"))


records = jobnames.Records(JOB_NOTES)
gate_cache = {}      # name -> (read at, value): these are looked up at most every few seconds, not on every poll

def every(name, seconds, read):
    at, value = gate_cache.get(name, (0, None))
    if time.time() - at > seconds:
        try: value = read()
        except (OSError, ValueError, sqlite3.Error, subprocess.SubprocessError): value = None
        gate_cache[name] = (time.time(), value)
    return value


def ask(db, sql, args=()):
    c = sqlite3.connect(f"file:{db}?mode=ro", uri=True, timeout=1)
    try: return c.execute(sql, args).fetchall()
    finally: c.close()


def gate_watching():
    r = subprocess.run(["systemctl", "--user", "is-active", GATE_UNIT], capture_output=True, text=True, timeout=3)
    return r.stdout.strip() == "active"


def chat_titles(ids):
    if not ids: return {}
    try: d = json.loads(CHAT_TITLES.read_text())
    except (OSError, ValueError): return {}
    return {i: str(d[i]) for i in ids if d.get(i)}


def still_runs(key):
    """key: pid and start time, so a pid used again does not count."""
    pid, _, start = key.partition("-")
    if not pid.isdigit(): return False
    try: return Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19] == start
    except (OSError, IndexError): return False


def gate_state(now):
    """What the compute gate wrote down in the last 7 days. It holds command names only, never whole commands."""
    try: mode = GATE_MODE.read_text().strip()
    except OSError: mode = ""
    mode = mode if mode in ("enforce", "off") else "record"
    runs, links, doors, first = {}, {}, [], None
    for e in jsonl_raw(GATE_EVENTS.with_name(GATE_EVENTS.name + ".1")) + jsonl_raw(GATE_EVENTS):
        try: t = datetime.fromisoformat(e["at"]).timestamp()
        except (KeyError, TypeError, ValueError): continue
        first = min(first or t, t)
        if now - t > 7 * 86400 or e.get("kind") == "error": continue
        row = dict(at=t, kind=e.get("kind"), agent=e.get("agent") or "", thread=e.get("thread") or "", command=e.get("command") or "?", place=e.get("folder") or "",
                   why=e.get("why"), cores=e.get("cores") or 0, mb=e.get("mem_mb") or 0, took=e.get("run_sec") or 0, allowed=bool(e.get("allowed")))
        if row["kind"] == "door": doors.append(row)
        elif row["kind"] == "ssh": links[e.get("key")] = row      # a direct connection to the PC or Mac: written at 20 s and again at its end
        elif e.get("key"):
            old = runs.get(e["key"], {})
            row["limited"] = old.get("limited", False) or row["kind"] == "limited"
            row["began"] = old.get("began", t - row["took"])
            runs[e["key"]] = row
    for k, r in runs.items(): r["running"] = r["kind"] != "ended" and still_runs(k)
    doors += links.values()
    heavy = sorted(runs.values(), key=lambda r: r["at"], reverse=True)
    doors.sort(key=lambda r: r["at"], reverse=True)
    day = lambda l: [r for r in l if now - r["at"] < 86400 or r.get("running")]
    groups = {}
    for r in day(heavy) + day(doors):
        door = r["kind"] in ("door", "ssh")
        g = groups.setdefault((door, r["agent"], r["command"], r["place"]), dict(door=door, agent=r["agent"], command=r["command"], place=r["place"], times=0, cores=0, mb=0, took=0, chats=set()))
        g["times"] += 1; g["chats"].add(r["thread"])
        for k in ("cores", "mb", "took"): g[k] = max(g[k], r[k])
    groups = [dict(g, chats=len(g["chats"])) for g in sorted(groups.values(), key=lambda g: (g["door"], -g["times"], g["command"]))]
    shown = [{k: v for k, v in r.items() if k != "kind"} for r in heavy[:40]]
    ids = sorted({r["thread"] for r in shown if r["thread"]})
    names = every("titles:" + ",".join(ids), 60, lambda: chat_titles(ids)) or {}
    for k in [k for k in gate_cache if k.startswith("titles:") and k != "titles:" + ",".join(ids)]: gate_cache.pop(k, None)
    for r in shown: r["chat"] = names.get(r.pop("thread"), "")
    through = every("through", 10, lambda: ask(COMPUTED_DB, "SELECT count(*) FROM jobs WHERE queued_at > ?", (time.time() - 86400,))[0][0])
    return dict(mode=mode, watching=bool(every("watching", 10, gate_watching)), since=first, through=through, heavy=len(day(heavy)), doors=len(day(doors)),
                groups=groups, runs=shown)


def state():
    now = time.time()
    rows = balances()
    held = locks()
    with lock: mine, busy, t = dict(last), set(reading), dict(tries)
    accounts = []; running, queued = jobs_now(held)
    home = home_state(now, held)
    rec = recent()
    cs = computed_status()
    merge_computed(cs, running, queued, home, rec)
    add_use(running + [j for m in home.get("machines") or [] for j in m["running"]], home)
    add_details(running + queued + [j for m in home.get("machines") or [] for j in m["running"] + m["waiting"]], rec + (home.get("recent") or []))
    for a, info in ACCOUNTS.items():
        newest = mine.get(a)
        r = rows[a][-1] if rows[a] else None
        if r and (not newest or r["t"] > newest["ts"]):
            # colab-run's row is newer. It has no machine list; ours still holds if the count and the rate are the same.
            same = newest and newest["active"] == r.get("active") and abs(newest["rate"] - (r.get("rate") or 0)) < 0.01
            newest = dict(ts=r["t"], balance=r["balance"], rate=r.get("rate") or 0, active=r.get("active") or 0,
                          machines=[] if not r.get("active") else (newest["machines"] if same else None))
        x = dict(id=a, name=info["name"], slow=info["via"] == "pc", failing=t.get(a, {}).get("fails", 0) > 0)
        if newest:
            ms = describe(a, newest["machines"], running, queued) if newest["machines"] is not None and info["via"] == "cli" else newest["machines"]
            if ms:
                rates = [RATES.get((m["accelerator"], m["high_ram"])) for m in ms]
                if all(rates) and abs(sum(rates) - newest["rate"]) < 0.03:
                    for m, v in zip(ms, rates): m["rate"] = v
            x.update(ts=newest["ts"], balance=newest["balance"], rate=newest["rate"], active=newest["active"], machines=ms,
                     stale=now - newest["ts"] > STALE[info["via"]],
                     most=max([e["balance"] for e in rows[a]] + [newest["balance"]]))
        accounts.append(x)
    first = min((rs[0]["t"] for rs in rows.values() if rs), default=None)
    comp_meta = dict(online=True, version=cs.get("version"), pid=cs.get("pid"), nodes=cs.get("nodes"), limits=cs.get("limits")) if cs else dict(online=False)
    out = dict(now=now, refreshing=bool((busy - {a for a, i in ACCOUNTS.items() if i["via"] == "pc"}) or home["checking"]), accounts=accounts, running=running, waiting=queued,
                kinds=[{k: v for k, v in x.items() if k != "asks"} for x in KINDS], refused=refused(), kicking=kicking(), hours=per_hour(rows, now), recent=rec,
                days=per_day(rows), on_hours=on_hours(rows), wait_days=every("wait_days", 10, lambda: wait_days(now)) or [], done=finished(), since=first, home=home, computed=comp_meta, gate=gate_state(now))
    return quiet.state(out) if QUIET else out


def visit():
    """Someone is looking: keep the 1 s Colab telemetry streams alive, refresh home machines, and check unit balances every 5 min."""
    global last_visit_ts
    now = time.time()
    last_visit_ts = now
    for a, info in ACCOUNTS.items():
        if info["via"] == "cli" and now - last.get(a, {}).get("ts", 0) > FRESH:
            threading.Thread(target=refresh, args=(a,), daemon=True).start()
    for host in REMOTE:
        base = HOME_FRESH_BY_HOST.get(host, HOME_FRESH)
        if host == "pc" and home_last.get(host, {}).get("gaming"):
            base = max(base, 45)
        if now - home_last.get(host, {}).get("ts", 0) > base:
            threading.Thread(target=refresh_home, args=(host,), daemon=True).start()
    for p in LANES.glob("cm-pool-*"):
        box = p.name[3:]
        if BOX.match(box) and (LANES / f"{box}.json").exists():
            ensure_colab_stream(box)


def background():
    """Without visitors: fill holes in colab-run's log, and look at an account read through the PC a few times a day."""
    while True:
        try:
            rows, now = balances(), time.time()
            for a, info in ACCOUNTS.items():
                age = now - (rows[a][-1]["t"] if rows[a] else 0)
                if age > (PC_EVERY if info["via"] == "pc" else LOG_GAP): refresh(a, keep=True)
        except Exception as e:
            print(f"background: {type(e).__name__}", file=sys.stderr, flush=True)
        time.sleep(300)


ASSETS = {"/assets/workshop.js": "text/javascript; charset=utf-8", "/assets/archivo.woff2": "font/woff2", "/assets/newsreader.woff2": "font/woff2"}    # the page asks for them by version


def state_now():
    """/api/state?view=now: only what is on right now, for other programs (the MCP connector). No history, no day counts, no learned limits: about a tenth of the size."""
    s = state()
    s = {k: s[k] for k in ("now", "accounts", "running", "waiting", "hours", "recent", "days", "home", "computed")}
    s["days"] = [{k: d[k] for k in ("day", "used") if k in d} for d in s["days"][:1]]
    s["computed"] = {k: v for k, v in s["computed"].items() if k != "limits"}
    s["home"] = dict(s["home"], machines=[{k: v for k, v in m.items() if k not in ("history", "mem_split")} for m in s["home"]["machines"]])
    s["accounts"] = [dict(a, machines=[{k: v for k, v in m.items() if k != "history"} for m in a["machines"]]) if a.get("machines") else a for a in s["accounts"]]
    return s


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/":
            html = re.sub(r"assets/([\w.]+)", lambda m: f"{m[0]}?v={int((HERE / m[0]).stat().st_mtime)}", (HERE / "page.html").read_text())
            return self.reply(200, "text/html; charset=utf-8", html.encode())
        if path in ASSETS: return self.reply(200, ASSETS[path], (HERE / path[1:]).read_bytes(), "private, max-age=31536000, immutable")
        if path == "/api/refresh":
            host = REMOTE[0] if REMOTE else None
            for part in self.path.partition("?")[2].split("&"):
                if part.startswith("host=") and part[5:] in REMOTE:
                    host = part[5:]
            if host: threading.Thread(target=refresh_home, args=(host, True), daemon=True).start()
            return self.reply(200, "application/json", b'{"ok":true}')
        if path == "/api/state":
            visit()
            time.sleep(0.02)      # lets a reading that just started show as refreshing
            now_only = "view=now" in self.path.partition("?")[2].split("&")
            return self.reply(200, "application/json", json.dumps(state_now() if now_only else state()).encode())
        self.reply(404, "text/plain", b"Not found")

    do_HEAD = do_GET

    def reply(self, code, kind, body, cache="no-store"):
        self.send_response(code)
        for k, v in {"Content-Type": kind, "Content-Length": len(body), "Cache-Control": cache, "X-Content-Type-Options": "nosniff",
                     "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY",
                     "Content-Security-Policy": "default-src 'none'; script-src 'self' 'unsafe-inline'; font-src 'self'; style-src 'unsafe-inline'; img-src data:; connect-src 'self'; base-uri 'none'; form-action 'none'"}.items():
            self.send_header(k, str(v))
        self.end_headers()
        if self.command != "HEAD": self.wfile.write(body)

    def log_message(self, *a): pass


if __name__ == "__main__":
    load_last()
    if os.environ.get("COLAB_USAGE_BACKGROUND", "1") == "1": threading.Thread(target=background, daemon=True).start()
    ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
