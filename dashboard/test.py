#!/usr/bin/env python3
"""python3 test.py : runs the real server on made-up logs and pretend readers. Takes a few seconds, touches nothing live."""
import fcntl, json, os, shutil, socket, sqlite3, subprocess, sys, tempfile, time, urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta
from pathlib import Path
HERE = Path(__file__).resolve().parent
for k in [k for k in os.environ if k.startswith(("COLAB", "COMPUTE"))]: del os.environ[k]      # not the settings of the machine this runs on
os.environ.update(COMPUTE_POOL_CONFIG="/dev/null", COLAB_ACCOUNTS="primary,secondary,tertiary", COMPUTE_PROJECT_GROUPS="ml-project=ml-", COMPUTE_PC_VMS="build-vm", COMPUTE_HOME_FILE="/nonexistent/home.json")
EMPTY = tempfile.mkdtemp(prefix="dash-test-empty-")      # nothing live is read or written, also by the parts that import server.py here
os.environ.update({k: EMPTY for k in ("COLAB_USAGE_DATA", "COLAB_RUN_LOGS", "COLAB_RUN_CACHE", "HEAVY_STATE", "HEAVY_CACHE")}, OFFLOAD_HISTORY=EMPTY + "/offload.jsonl", COMPUTED_DB=EMPTY + "/c.sqlite", COMPUTED_SOCK=EMPTY + "/c.sock", COMPUTED_NAMES=EMPTY + "/n.jsonl")
iso = lambda t: t.isoformat(timespec="seconds")
NOW = datetime.now()

def fixture(reply, age_min=2, logs=True, pc=True, rate=2.43, home_probe=None):
    d = Path(tempfile.mkdtemp(prefix="dash-test-")); (d / "logs").mkdir(); (d / "cache").mkdir(); (d / "data").mkdir(); (d / "heavy/live").mkdir(parents=True); (d / "hcache/cpu-offload").mkdir(parents=True)
    if logs:
        rows = []; first, second = 508.18, 301.13
        for n in range(4, 0, -1):          # four earlier days: primary 2.0 a day, secondary 1.0 a day
            t = (NOW - timedelta(days=n)).replace(hour=12, minute=0)
            for k in range(3): rows.append(dict(ts=iso(t + timedelta(minutes=5 * k)), account="primary", balance=round(first - k, 2), rate=2.17, active=1)); rows.append(dict(ts=iso(t + timedelta(minutes=5 * k)), account="secondary", balance=round(second - k / 2, 2), rate=0.0, active=0))
            first -= 2; second -= 1
        t = NOW - timedelta(minutes=age_min)
        rows += [dict(ts=iso(t), account="primary", balance=first, rate=rate, active=2 if rate else 0), dict(ts=iso(t), account="secondary", balance=second, rate=0.0, active=0)]
        (d / "logs/balance.jsonl").write_text("".join(json.dumps(r) + "\n" for r in rows) + '{"ts": "2026-01-0')     # half-written last line
        day = NOW - timedelta(days=1)
        (d / "logs/history.jsonl").write_text("".join(json.dumps(dict(ts=iso(day), box="pool-t4-1", caller=c, est_units=u)) + "\n" for c, u in [("ml-loader", .5), ("ml-loader:seats", .25), ("my-app", .1), (None, .05)]))
    if pc: (d / "data/last.json").write_text(json.dumps(dict(tertiary=dict(ts=time.time() - 9 * 3600, balance=96.62, rate=0, active=0, machines=None))))
    (d / "reader.py").write_text(reply)
    (d / "home_probe.py").write_text(home_probe or HOME_OK)
    return d

HOME_OK = '''import json,sys
if sys.argv[1]=="pc": print(json.dumps(dict(online=True, cpu_pct=14, mem_used=12.4, mem_total=32.0, gaming=False)))
else: print(json.dumps(dict(online=True, load=[1.42, 2.1, 2.5], mem_used=11.8, mem_total=32.0)))'''
HOME_GAMING = '''import json,sys
if sys.argv[1]=="pc": print(json.dumps(dict(online=True, cpu_pct=48, mem_used=18.2, mem_total=32.0, gaming=True)))
else: print(json.dumps(dict(online=False, via="tailscale")))'''
HOME_FAIL = 'import sys; print("probe failed", file=sys.stderr); sys.exit(1)'

OK = '''import json,sys
m=[dict(endpoint="x",kind="GPU",accelerator="T4",high_ram=True),dict(endpoint="y",kind="DEFAULT",accelerator="NONE",high_ram=True)]
print(json.dumps(dict(balance=%s if sys.argv[1]=="primary" else 297.33, rate=%s if sys.argv[1]=="primary" else 0, active=%d if sys.argv[1]=="primary" else 0, machines=m[:%d] if sys.argv[1]=="primary" else [])))'''
FAIL = 'import sys; print("RefreshError", file=sys.stderr); sys.exit(1)'

HELD, KIDS = [], []
def busy(gpu, cpu, queue, new=False):
    """Real locks and real waiting processes, as colab-run leaves them."""
    d = fixture(OK % (500.0, 2.43, 2, 2)); c = d / "cache"
    (d / "sessions.json").write_text(json.dumps({"pool-t4-1": dict(endpoint="x"), "pool-cpu-1": dict(endpoint="y")}))
    for box, names in (("pool-t4-1", gpu), ("pool-cpu-1", cpu)):
        (c / f"{box}.json").write_text(json.dumps(dict(started=time.time() - 1500)))
        for i, n in enumerate(names):
            f = open(c / f"{box}.lane.{i}", "w"); fcntl.flock(f, fcntl.LOCK_EX); f.write(f"{n} 12:00:00" + (f" {os.getpid()} {['background', 'high', 'normal'][i % 3]} p {[8, 2.5, 1][i % 3] if 't4' in box else 0}" if new else "") + "\n"); f.flush(); os.utime(f.name, (time.time() - 40 * (i + 1),) * 2); HELD.append(f)
        (c / f"{box}.lane.9").write_text("ml-old 11:00:00\n")          # a job that is over: no lock
    mine = [subprocess.Popen(["sleep", "300"], env=dict(os.environ, COLAB_CALLER=n)) for n in queue]; KIDS.extend(mine)      # the cases run side by side
    # the front job is older than the one GPU line: only in its machine's own list. The others are in the line, one of them with no machine yet.
    if queue: (c / "gpu.line").write_text("".join(f"{k.pid} {time.time() - 11 + i} {'-' if i else 'pool-t4-1'} {n}\n" for i, (k, n) in enumerate(zip(mine[1:], queue[1:]))) + "999999999 1 - ml-gone\n")
    (c / "h100-refused").write_text(f"{time.time() - 600:.0f} no capacity (503)\n"); (c / "pool-cpu-1.queue").write_text("")
    if new:      # priorities: the line is sorted high, normal, background; the machine's own list has two columns, the rest is in queue.meta.json
        ks = mine; pr = ["high", "normal", "background"]; at = time.time() - 60
        (c / "gpu.line").write_text("".join(f"{k.pid} {at + 9 - i} {'pool-t4-1' if i == 1 else '-'} {n} {pr[i]} p {[1, 1, 20][i]}\n" for i, (k, n) in enumerate(zip(ks[:3], queue))))
        (c / "queue.meta.json").write_text(json.dumps({str(ks[3].pid): dict(asked=at, caller=queue[3], proj="p", prio="high", vram=12.0)})); (c / "pool-t4-1.queue").write_text(f"{ks[3].pid} {at}\n"); (d / "kick").write_text("on\n")
        with open(d / "logs/history.jsonl", "a") as f: f.write(json.dumps(dict(ts=iso(NOW), box="pool-t4-1", caller="ml-life", rc=76, kicked=True, est_units=.01)) + "\n")
        return d
    (c / "pool-t4-1.queue").write_text("".join(f"{k.pid} {time.time() - 12}\n" for k in mine if queue) + f"999999999 {time.time()}\n")
    return d

def port():
    with socket.socket() as s: s.bind(("127.0.0.1", 0)); return s.getsockname()[1]

def proc_born(pid):
    return Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19]

def home_busy():
    """Home server with pool + waiting-for-memory jobs, PC running a game, Mac asleep + recent local history."""
    d = busy(["big-model", "image-tags", "ml-loader"], ["ml-3d"], ["ml-cache", "ml-index", "batch-index", "web-app"], new=True)
    (d / "home_probe.py").write_text(HOME_GAMING)
    (d / "data/home_last.json").write_text(json.dumps(dict(mac=dict(ts=time.time() - 3600, online=True, last_ok_ts=time.time() - 3600, load=[1.1, 1.2, 1.3], mem_used=10.0, mem_total=32.0))))
    k1 = subprocess.Popen(["sleep", "300"]); k2 = subprocess.Popen(["sleep", "300"]); KIDS.extend([k1, k2])
    now = int(time.time())
    (d / "heavy/live/101").write_text(f"{k1.pid}\tpool\tbrowser checks\tdashboard\t{now - 90}\t{now - 85}\t600\t{proc_born(k1.pid)}\t1\n")
    (d / "heavy/live/102").write_text(f"{k2.pid}\tpool\ttests\tml-game\t{now - 25}\t0\t-1\t{proc_born(k2.pid)}\t2\n")
    f = open(d / "hcache/cpu-offload/mac.lock", "w"); fcntl.flock(f, fcntl.LOCK_EX); f.write("20261227-001122-abcd from pid 123: whisper-cli /secret/path.wav\n"); f.flush(); HELD.append(f)
    (d / "heavy/jobs.jsonl").write_text("".join(json.dumps(r) + "\n" for r in [
        dict(asked=now - 1200, waited=12, seconds=45, peak_mb=512, lane="pool", name="tests", place="dashboard", outcome="ok", code=0, slot=1),
        dict(asked=now - 600, waited=65, seconds=180, peak_mb=1536, lane="server", name="build", place="my-app", outcome="memory", code=137),
        dict(asked=now - 300, waited=0, seconds=75, peak_mb=1, lane="mac", name="Xcode build", place="my-ios-app", outcome="ok", code=0),
    ]))
    (d / "offload.jsonl").write_text("".join(json.dumps(r) + "\n" for r in [
        dict(start=iso(NOW - timedelta(minutes=20)), program="ffmpeg", machine="pc", copy_s=12.5, run_s=95.0, outcome="finished"),
        dict(start=iso(NOW - timedelta(minutes=8)), program="whisper-cli", machine="mac", copy_s=4.0, run_s=42.0, outcome="finished"),
    ]))
    return d

def serve(d, p, background="0"):
    e = dict(os.environ, PORT=str(p), COLAB_USAGE_DATA=str(d / "data"), COLAB_RUN_LOGS=str(d / "logs"), COLAB_RUN_CACHE=str(d / "cache"), COLAB_KICK_FILE=str(d / "kick"),
             COLAB_CLI_PY=sys.executable, COLAB_SESSIONS_PRIMARY=str(d / "sessions.json"), COLAB_READER=str(d / "reader.py"), COLAB_PC_READER=str(d / "none.mjs"), COLAB_USAGE_BACKGROUND=background,
             HEAVY_STATE=str(d / "heavy"), HEAVY_CACHE=str(d / "hcache"), OFFLOAD_HISTORY=str(d / "offload.jsonl"), HOME_PROBE=str(d / "home_probe.py"), COMPUTED_SOCK=str(d / "computed.sock"),
             GATE_EVENTS=str(d / "gate.jsonl"), GATE_MODE=str(d / "gate-mode"), GATE_UNIT="dbus.service" if (d / "gate.jsonl").exists() else "compute-gate-test-none.service", COMPUTED_DB=str(d / "computed.sqlite"), COMPUTE_CHAT_TITLES=str(d / "chats.json"))
    return subprocess.Popen([sys.executable, str(HERE / "server.py")], env=e, stderr=open(d / "err.log", "w"))

def get(p):
    for _ in range(50):
        try: return json.loads(urllib.request.urlopen(f"http://127.0.0.1:{p}/api/state", timeout=5).read())
        except OSError: time.sleep(.1)
    raise SystemExit("server did not start")

def gated():
    """What compute-gate writes: one job still going, one ended, one from last week, and two uses of an older command."""
    d = fixture(OK % (500.0, 0, 0, 0), rate=0); kid = subprocess.Popen(["sleep", "300"]); KIDS.append(kid)
    mine = f"{kid.pid}-" + Path(f"/proc/{kid.pid}/stat").read_text().rsplit(")", 1)[1].split()[19]
    at = lambda **k: (NOW.astimezone() - timedelta(**k)).isoformat(timespec="seconds")
    big = dict(agent="agy", thread="t-1", command="python3 bulk_convert.py", folder="scratch", why="cpu", cores=3.9, mem_mb=2210, mode="record")
    rows = [dict(big, at=at(days=9), kind="heavy", key="1-1"), dict(big, at=at(hours=30), kind="ended", key="2-2", run_sec=600),
            dict(big, at=at(minutes=70), kind="heavy", key="3-3", run_sec=22), dict(big, at=at(minutes=20), kind="ended", key="3-3", run_sec=3010),
            dict(at=at(minutes=9), kind="heavy", key="4-4", agent="claude", thread="t-2", command="blender", folder="ml-3d", why="memory", mem_mb=3400, cores=.6, run_sec=8, mode="record"),
            dict(big, at=at(minutes=3), kind="heavy", key=mine, run_sec=24)]
    rows += [dict(at=at(minutes=m), kind="door", agent="agy", thread="t-1", command="colab-run job", folder="ml-3d", mode="record") for m in (50, 40)]
    rows += [dict(at=at(minutes=m), kind="ssh", key="3-3", agent="agy", thread="t-1", command="ssh laptop", folder="ml-3d", why="ssh", run_sec=r, mode="record") for m, r in ((30, 20), (25, 300))]
    (d / "gate.jsonl").write_text("".join(json.dumps(r) + "\n" for r in rows) + '{"at": "20')
    c = sqlite3.connect(d / "computed.sqlite"); c.execute("CREATE TABLE jobs (queued_at REAL)"); c.executemany("INSERT INTO jobs VALUES (?)", [(time.time() - h * 3600,) for h in (1, 2, 40)]); c.commit(); c.close()
    (d / "chats.json").write_text(json.dumps({"t-1": "ML bulk import"}))
    return d

CASES = {
    "gate": gated,
    "running": lambda: fixture(OK % (500.0, 2.43, 2, 2)),
    "busy": lambda: busy(["ml-trainer", "ml-test-speed", "ml-loader", "ml-loader"], ["ml-3d", "ml-ranker", "batch-render", "my-app", "ml-sampler", "ml-stemmer"], ["ml-embedder", "ml-cache", "web-app"]),
    "priority": lambda: busy(["big-model", "image-tags", "ml-loader"], ["ml-3d"], ["ml-cache", "ml-index", "batch-index", "web-app"], new=True),
    "home": home_busy,
    "one": lambda: busy(["ml-trainer"], [], []),
    "idle": lambda: fixture(OK % (500.0, 0, 0, 0), rate=0),
    "failing": lambda: fixture(FAIL, age_min=95, home_probe=HOME_FAIL),
    "nothing": lambda: fixture(FAIL, logs=False, pc=False, home_probe=HOME_FAIL),
}

def run(name):
    d = CASES[name](); p = port(); s = serve(d, p); bad = []
    def check(what, got, want):
        if got != want: bad.append(f"{what}: got {got!r}, want {want!r}")
    try:
        get(p); time.sleep(1.2); st = get(p); a = {x["id"]: x for x in st["accounts"]}; days = {x["day"]: x for x in st["days"]}
        if name == "running":
            small = json.loads(urllib.request.urlopen(f"http://127.0.0.1:{p}/api/state?view=now", timeout=5).read())
            check("the short version keeps what is on now and drops the history", (sorted(small), len(small["days"]), [k for m in small["home"]["machines"] for k in ("history", "mem_split") if k in m]),
                  (["accounts", "computed", "days", "home", "hours", "now", "recent", "running", "waiting"], 1, []))
            check("primary", (a["primary"]["balance"], a["primary"]["rate"], a["primary"]["stale"]), (500.0, 2.43, False))
            check("rates", [m.get("rate") for m in a["primary"]["machines"]], [2.17, .26])
            y = days[iso(NOW - timedelta(days=1))[:10]]
            check("yesterday", {k: round(v, 2) for k, v in y["accounts"].items()}, {"primary": 2.0, "secondary": 1.0})
            check("projects", [(q["name"], q["jobs"], round(q["units"], 2)) for q in y["projects"]], [("ml-project", 2, .75), ("my-app", 1, .1), ("Early jobs, no name kept", 1, .05)])
            oh = {x["day"]: x for x in st["on_hours"]}[y["day"]]; check("yesterday on", (oh["on"], oh["gpu"], oh["spans"][0][2]), (600, 600, 2))      # two 5-minute steps, not the silence after
            import server
            mid = datetime(2026, 12, 27).timestamp(); r = lambda *xs: [dict(t=mid + m * 60, active=n, rate=v) for m, n, v in xs]
            two = server.on_hours(dict(primary=r((-10, 1, .26), (0 - 4, 2, 2.43), (6, 1, .26), (16, 0, 0), (26, 0, 0), (60, 1, .26), (70, 0, 0)), secondary=r((1, 0, 0), (11, 1, .26), (21, 0, 0))))
            check("on over midnight, two accounts, a silence", [(x["day"], x["on"] / 60, x["gpu"] / 60, x["measured"] / 60) for x in two], [("2026-12-27", 31, 6, 36), ("2026-12-26", 10, 4, 10)])
            f = Path(tempfile.mkdtemp(prefix="dash-test-")); now = mid + 7200; c = sqlite3.connect(f / "c.sqlite"); c.execute("CREATE TABLE jobs (queued_at, started_at, ended_at, req_vram_gb, node_id)")
            c.executemany("INSERT INTO jobs VALUES (?,?,?,?,?)", [(mid - 7200, mid - 7199, mid - 7000, 0, "server"), (mid - 600, mid + 600, mid + 700, 4, "pool-l4-1"), (mid + 300, mid + 900, None, 0, "server"), (mid + 6900, None, None, 0, None), (mid + 4000, None, mid + 4030, 0, None)]); c.commit(); c.close()
            (f / "history.jsonl").write_text(json.dumps(dict(ts=iso(datetime.fromtimestamp(mid + 700)), box="pool-l4-1", total_s=100, queue_s=60)) + "\n" + json.dumps(dict(ts=iso(datetime.fromtimestamp(mid + 3000)), box="pool-cpu2-1", total_s=100, queue_s=30)) + "\n")      # the same job, a minute more inside colab-run
            server.COMPUTED_DB, server.LOGS = f / "c.sqlite", f; w = server.wait_days(now); shutil.rmtree(f)
            check("waits", [(x["day"], x["on"], x["gpu"], x["longest"], x["over_minute"], x["still"]) for x in w], [("2026-12-27", 1260, 660, 1260, 3, 1), ("2026-12-26", 600, 600, 0, 0, 0)])
            import home_read
            check("two jobs on the Mac", home_read.job_uses(["9 2048 0.0 bash /srv/j/offload-root.noindex/jobs/20261228-1-111/job.sh", "9 1022976 350.0 Python a.py", "7 0 0.0 bash /srv/j/offload-root-2.noindex/jobs/20261228-2-222/job.sh", "7 512000 90.0 Python b.py", "1 5 1.0 zsh"]), {"111": dict(cpu=3.5, mb=1001), "222": dict(cpu=.9, mb=500)})
            check("vm_uses finds live agent-box and ignores non-VM procs", home_read.vm_uses([
                "100 2097152 12.0 qemu-system-x86_64 -name build-vm -smp 4 -m 8192 -drive file=/srv/vms/disk.qcow2",
                "101 50000 0.5 /usr/bin/chrome",
            ]), dict(cpus=4, mb=2048, name="build-vm"))
            check("vm_uses is zero when no QEMU runs", home_read.vm_uses(["101 50000 0.5 /usr/bin/chrome"]), dict(cpus=0, mb=0, name=""))
            check("each finds its own", (server.home_use(dict(running=[1, 2], job_uses={str(os.getpid()): "mine", "1": "other"}), os.getppid()), server.home_use(dict(running=[1, 2], job_uses={"": 1, "1": 2}), 5)), ("mine", None))
            h = st["hours"]; check("hours", (len(h), h[-1]["t"] <= st["now"] < h[-1]["t"] + 3600, all(abs(sum(x["accounts"].values()) - x["used"]) < 1e-6 for x in h)), (24, True, True))
            check("finished jobs", [(j["name"], j["ok"]) for j in st["recent"]][-1], ("loader", None))
            stamp = a["primary"]["ts"]; [get(p) for _ in range(20)]; time.sleep(.5)
            check("one shared reading for 20 visits", get(p)["accounts"][0]["ts"], stamp)
            hm = {m["id"]: m for m in st["home"]["machines"]}
            check("home machines online", (hm["server"]["online"], hm["pc"]["online"], hm["pc"]["cpu_pct"], hm["mac"]["online"], hm["mac"]["mem_used"]), (True, True, 14, True, 11.8))
        if name == "home":
            hm = {m["id"]: m for m in st["home"]["machines"]}
            check("server running/waiting", ([j["name"] for j in hm["server"]["running"]], [(j["name"], j["memory"]) for j in hm["server"]["waiting"]]), (["browser checks"], [("tests", True)]))
            check("pc gaming", (hm["pc"]["online"], hm["pc"]["gaming"], hm["pc"]["cpu_pct"]), (True, True, 48))
            check("mac asleep keeps last_ok_ts & shows offload lock", (hm["mac"]["online"], hm["mac"]["last_ok_ts"] is not None, [j["name"] for j in hm["mac"]["running"]]), (False, True, ["Transcription"]))
            check("no private command path leaked", "/secret/path" in json.dumps(st), False)
            check("home week", (st["home"]["week"]["jobs"], st["home"]["week"]["memory"], st["home"]["week"]["offloaded"]), (3, 1, 2))
            check("home recent count", len(st["home"]["recent"]), 5)
        if name == "busy":
            g, c = a["primary"]["machines"]; near = lambda j, s: abs(st["now"] - j["since"] - s) < 5
            check("running", ([j["name"] for j in g["running"]], [j["name"] for j in c["running"]]), (["loader", "loader", "test-speed", "trainer"], ["stemmer", "sampler", "my-app", "batch-render", "ranker", "3d"]))
            check("going since", (near(g["running"][-1], 40), near(c["running"][0], 240)), (True, True))
            check("waiting", [(j["name"], j["kind"]) for j in st["waiting"]], [("embedder", "t4"), ("cache", "t4"), ("web-app", None)]); check("on that machine", [j["name"] for j in g["queue"]], ["embedder", "cache"])
            check("running list", (len(st["running"]), st["running"][0]["kind"], st["running"][0]["account"]), (10, "cpu", "primary")); check("kinds", (g["id"], c["id"]), ("t4", "cpu")); check("none free", [round((st["now"] - t) / 60) for t in st["refused"].values()], [10])
            f = d / "cache/gpu.line"; h = open(f); fcntl.flock(h, fcntl.LOCK_EX); t0 = time.time(); check("needs no lock", (len(get(p)["waiting"]), time.time() - t0 < 1), (3, True)); h.close()
            check("finished", [j["name"] for j in st["done"]], ["Early jobs, no name kept", "my-app", "loader"])
        if name == "priority":
            check("order", [(j["name"], j["prio"], j["gb"], j["kind"]) for j in st["waiting"]], [("web-app", "high", 12, "t4"), ("cache", "high", 1, None), ("index", "normal", 1, "t4"), ("batch-index", "background", 20, None)])
            check("running", sorted((j["name"], j["prio"], j["gb"]) for j in st["running"] if j["kind"] == "t4"), [("big-model", "background", 8), ("image-tags", "high", 2.5), ("loader", "normal", 1)])
            check("CPU jobs have no GPU memory", [j["gb"] for j in st["running"] if j["kind"] == "cpu"], [None]); check("pushing", st["kicking"], True); check("a pushed job did not fail", (st["recent"][0]["ok"], st["recent"][0]["kicked"]), (None, True))
        if name == "busy": check("old jobs", ({j["prio"] for j in st["running"] + st["waiting"]}, {j["gb"] for j in st["waiting"]}, st["kicking"]), ({"normal"}, {1}, False))
        if name == "one": check("one", [len(m["running"]) for m in a["primary"]["machines"]], [1, 0])
        if name == "idle": check("primary", (a["primary"]["balance"], a["primary"]["rate"], a["primary"]["machines"]), (500.0, 0, []))
        if name == "failing":
            check("primary keeps its last number", (round(a["primary"]["balance"], 2), a["primary"]["stale"], a["primary"]["failing"]), (500.18, True, True))
            check("its time", round((st["now"] - a["primary"]["ts"]) / 60), 95)
            check("tertiary keeps its last number", (a["tertiary"]["balance"], a["tertiary"]["stale"]), (96.62, True))
        g = st["gate"]
        if name == "gate":
            check("counts", (g["mode"], g["watching"], g["heavy"], g["doors"], g["through"]), ("record", True, 3, 3, 2))
            check("runs", [(r["command"], r["running"], r["chat"], r["took"]) for r in g["runs"]], [("python3 bulk_convert.py", True, "ML bulk import", 24), ("blender", False, "", 8), ("python3 bulk_convert.py", False, "ML bulk import", 3010), ("python3 bulk_convert.py", False, "ML bulk import", 600)])
            check("groups", [(r["command"], r["times"], r["door"]) for r in g["groups"]], [("python3 bulk_convert.py", 2, False), ("blender", 1, False), ("colab-run job", 2, True), ("ssh laptop", 1, True)])
        else: check("no recording yet", (g["watching"], g["since"], g["runs"], g["through"]), (False, None, [], None))
        if name == "nothing": check("no number, not zero", [("balance" in x) for x in st["accounts"]], [False] * 3)
        check("no address or token", any(w in json.dumps(st) for w in ("@", "token", "endpoint")), False)
        if name in ("failing", "nothing") and "RefreshError" not in (d / "err.log").read_text(): bad.append("failure not logged")
    finally: s.terminate(); s.wait(); shutil.rmtree(d)
    print(("ok   " if not bad else "FAIL ") + name, *bad, sep="\n     " if bad else " "); return not bad

def names_test(check, S):
    """Every job says what it does. Never a wrapper's name, a secret, a path or a private folder."""
    import jobnames as N
    home = N.HOME
    mac = lambda name: ["ssh", "-o", "BatchMode=yes", "-R", "9:127.0.0.1:8844", "laptop", "export PATH=/opt/homebrew/bin:$PATH; cd ~/browser-tests && KEY=s3cret OUT=run/x/out node " + name]
    said = lambda project, caller, cmd=None, **k: (lambda n: (n["title"], n["detail"], n["area"]))(N.name_job(project, caller, dict(cmd=cmd or [], **{x: k.pop(x) for x in ("cwd", "label", "kind", "private") if x in k}), **k))
    for got, want in [
        (said("my-app", "ssh", mac("test_login_page.mjs")), ("Checking login page", "", "My app")), (said("my-app", "ssh", ["compute", "mac", *mac("verify_fix2.mjs")], chat="Fix pass 2"), ("Fix pass 2", "Checking fix 2", "My app")),
        (said("ml-project", "bash", ["bash", "-lc", "set -e; cd x; python3 train_small_model.py && python3 x.py"]), ("Training small model", "", "ML project")),
        (said("my-app", "env", ["env", "A=s3cret", "node", "/srv/scratch/bench/search_perf.mjs"]), ("Speed test: search", "", "My app")),
        (said("ml-project", "embed-big-batch"), ("Embed big batch", "", "ML project")),
        (said("my-app", "tests", ["vp", "test", "run", "src/features/compute"]), ("Tests: compute", "", "My app")), (said("side-tool", "build", ["cargo", "build"]), ("Building Side tool", "", "")),
        (said("notes", "whisper", ["bash", "-c", "whisper-cli --token s3cret a.wav"]), ("Transcribing audio", "", "Notes")),
        (said("my-app", "node", ["node", "a.mjs"], label="Drawing the new charts", chat="Charts"), ("Drawing the new charts", "Charts", "My app")),
        (said("my-app", "ssh"), ("My app job", "", "")), (said("mac", "ssh"), ("Unnamed job", "", "")), (said("my-app", "ssh", chat="My app: charts"), ("My app: charts", "", "")),
        (said("photos", "python3", ["python3", "thumbs.py"], cwd=home + "/private/photos", chat="Faces", label="Faces"), ("Private job", "", "")), (said("my-app", "bash", private="Health", chat="Results"), ("Health job", "", "")),
        (said("misc", "python3", ["python3", home + "/notes/finance/tax.py"], chat="Tax"), ("Finance job", "", "")), (said("misc", "python3", ["python3", "notes/health/a.py"], cwd=home), ("Health job", "", "")),
        (said("web-app", "node", ["node", "-e", "s3cret()"]), ("Web app job", "", "")),
    ]: check(want[0], got, want)
    for bad in ["curl -H 'Authorization: Bearer s3cret' x", "a --api-key s3cret", "TOKEN=s3cret b", "https://me:s3cret@example.com", "curl -u me:s3cret x", "sk-ant-s3cret-s3cret-s3cret"]: check("no secret", "s3cret" in N.without_secrets(bad), False)
    # a finished job is one row, named from its note, and its twin in the older log goes
    d = Path(tempfile.mkdtemp(prefix="dash-names-")); (d / "n.jsonl").write_text(json.dumps(dict(id=7, chat="t1", cmd=mac("verify_charts.mjs"))) + "\n" + json.dumps(dict(id=8, private="Finance")) + '\n{"id": 9, "ch')
    was = S.records, S.chat_titles; S.records = N.Records(d / "n.jsonl"); S.chat_titles = lambda ids: {i: "New charts" for i in ids}
    at = time.time() - 60; job = lambda i, node="mac", **k: dict(dict(id=i, node_id=node, project="ml-project", caller="ssh", status="done", queued_at=at - 9, started_at=at - 8, ended_at=at + i), **k)
    home_ = dict(machines=[dict(id="mac", running=[], waiting=[])], recent=[dict(machine="mac", name="a job", place="", lane="mac", at=at + 7.4, took=7, ok=True), dict(machine="server", name="tests", place="my-app", lane="pool", at=at + 7, took=7, ok=True)])
    rec = [dict(S.label("ml-project"), at=at + 20, kind="l4", account="primary", took=9, units=.2, ok=True, kicked=False)]
    S.merge_computed(dict(recent=[job(7), job(8), job(20, "pool-l4-1", caller="node")]), [], [], home_, rec); S.add_details([], rec + home_["recent"])
    check("recent", sorted((j["title"], j["detail"], j.get("machine")) for j in home_["recent"]), [("Finance job", "", "mac"), ("New charts", "Checking charts", "mac"), ("Tests", "", "server")])
    check("a private row has nothing else", {k: v for k, v in next(j for j in home_["recent"] if j["title"] == "Finance job").items() if k in ("name", "place", "raw", "job_id")}, dict(name="Finance job", place=""))
    check("recent Colab", [(j["title"], j["units"]) for j in rec], [("ML project job", .2)])
    with open(d / "n.jsonl", "a") as f: f.write('at": "t1"}\n')
    many = [dict(machine="server", at=at + i) for i in range(20)] + [dict(machine="pc", at=at - 99)]
    check("a busy machine leaves room for the others", [sum(j["machine"] == m for j in S.newest(many, lambda j: j["machine"])) for m in ("server", "pc")], [S.KEEP_ENDED, 1])
    for cmd, want in [("compute mac -- ssh x", "mac"), ("/x/compute run --cpus 2 --needs macos,local -- a --needs pc", "mac"), ("compute server --label Hi -- a", "server"), ("compute run --vram 4G -- mac", None), ("compute pool -- vp test", None), ("", None)]: check("only on: " + cmd, S.only_on(cmd.split()), want)
    check("a line still being written", S.records.read().get(9), dict(id=9, chat="t1"))
    S.records, S.chat_titles = was; shutil.rmtree(d)


def details():
    """What a job says about itself: the program and script, never the rest of the command. One row for a job the scheduler and colab-run both know."""
    sys.path.insert(0, str(HERE)); import server as S
    bad = []
    def check(what, got, want):
        if got != want: bad.append(f"{what}: {got!r}, wanted {want!r}")
    for cmd, want in [(["bash", "/tmp/stage.sh"], "bash stage.sh"), (["OMP_NUM_THREADS=4 python3 -u /tmp/a.py --key s3cret"], "python3 a.py"), (["pnpm", "check"], "pnpm check"), (["TOK=s3cret", "x=s3cret"], ""),
                      (["bash", "-c", "cd /x && TOK=s3cret curl -H 'Auth: s3cret' https://a"], "curl"), (["timeout", "60", "node", "tools/ci.mjs"], "node ci.mjs"), (["psql", "s3cret"], "psql")]: check(cmd, S.program(cmd), want)
    check("facts", S.command_facts("/x/compute run --on pool-cpu-1 --kind imp --timeout 35 --in a --in b --out c -- bash s.sh".split()), dict(kind="imp", on="pool-cpu-1", limit=35, files_in=2, files_out=1, runs="bash s.sh"))
    now = time.time(); S.compute_procs = lambda: {11: now - 9.01, 12: now - 9.0}; S.usual_times = lambda: {("ml-project", "imp"): 80}
    S.argv = lambda pid: f"compute run --on {'pool-cpu-1' if pid == 11 else 'pool-l4-1'} --kind imp -- python3 {pid}.py".split() if pid in (11, 12) else []
    names_test(check, S); S.gate_cache.clear()
    S.stat_of = lambda pid: ({21: 11}.get(pid, 0), 0); S.chat_id = lambda pid: ""
    lease = lambda i, node: dict(id=i, node_id=node, project="ml-project", caller="imp", req_cpus=4, queued_at=now - 8.9, started_at=now - 8.9)
    run = [dict(project="ml-project", name="ml-project", pid=21, box="pool-cpu-1", since=now - 8)]
    S.merge_computed(dict(running=[lease(1, "pool-l4-1"), lease(2, "pool-cpu-1")]), run, [], dict(machines=[]), []); S.add_details(run)
    check("one row each", [(j["box"], j["name"], j["info"]) for j in run], [("pool-cpu-1", "imp", dict(id=2, cores=4, usual=80, runs="python3 11.py")), ("pool-l4-1", "imp", dict(id=1, cores=4, usual=80, starting=True, runs="python3 12.py"))])
    run = []; S.merge_computed(dict(running=[dict(lease(3, "pool-cpu2-1"), pid=11)]), run, [], dict(machines=[]), []); S.add_details(run)
    check("placed elsewhere than --on", [(j["box"], j["info"].get("runs")) for j in run], [("pool-cpu2-1", "python3 11.py")])
    # PC offload_threads drops 10 -> 6 when a VM is on, and returns to 10 on off / gaming / offline
    old_hl = dict(S.home_last)
    try:
        now_t = time.time()
        S.home_last["pc"] = dict(ts=now_t, online=True, gaming=False, vm_cpus=4, vm_name="build-vm")
        pc_on = next(m for m in S.home_state(now_t, {})["machines"] if m["id"] == "pc")
        check("pc with VM on", (pc_on["offload_threads"], pc_on.get("vm_cpus"), pc_on.get("vm_name")), (6, 4, "build-vm"))
        S.home_last["pc"] = dict(ts=now_t, online=True, gaming=True, vm_cpus=4, vm_name="build-vm")
        pc_ow = next(m for m in S.home_state(now_t, {})["machines"] if m["id"] == "pc")
        check("pc with a game resets offload_threads", (pc_ow["offload_threads"], pc_ow.get("vm_cpus")), (10, None))
        S.home_last["pc"] = dict(ts=now_t, online=False)
        pc_off = next(m for m in S.home_state(now_t, {})["machines"] if m["id"] == "pc")
        check("pc offline resets offload_threads", (pc_off["offload_threads"], pc_off.get("vm_cpus")), (10, None))
    finally:
        S.home_last.clear(); S.home_last.update(old_hl)
    print(("ok   " if not bad else "FAIL ") + "details", *bad, sep="\n     " if bad else " "); return not bad

if __name__ == "__main__":
    if sys.argv[1:2] == ["serve"]:       # python3 test.py serve failing 8861 : a pretend page to look at
        serve(CASES[sys.argv[2]](), int(sys.argv[3])).wait(int(sys.argv[4]) if sys.argv[4:] else None); sys.exit()
    with ThreadPoolExecutor() as ex: good = all([*ex.map(run, CASES), details()])
    for k in KIDS: k.kill()
    shutil.rmtree(EMPTY)
    sys.exit(0 if good else 1)
