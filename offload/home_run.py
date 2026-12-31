"""cpu-offload same: run one job on the PC or MacBook the way colab-run runs it on Colab, at the server's own paths.

`compute` calls this when its scheduler places a Python job on a home machine. The machine keeps a mirror of the job's
inputs under ~/offload-root (.noindex on the Mac), so big inputs are sent once and only changes after that. Neither machine has the server's
home folder at the right place, so that prefix is swapped for the mirror's in the command and in text inputs, and
swapped back in text results. Results reach the server only when the job succeeds; otherwise `compute` runs it on Colab.

Exit 97: this machine could not take the job (busy, asleep, a game running, copy failed). Any other code is the job's own.
"""
import json, os, re, shlex, shutil, subprocess, tempfile, time
from pathlib import Path

NOT_TAKEN = 97
HERE_HOME = str(Path.home())
FAR_HOME = {}   # each machine's home folder: COMPUTE_MAC_HOME / COMPUTE_PC_HOME, or asked once (see far_home)
MIRROR = {"mac": "offload-root.noindex", "pc": "offload-root"}     # .noindex: Spotlight leaves it alone
PLACES = {"mac": 2, "pc": 1}
SKIP = {"node_modules", ".git", "__pycache__"}
TEXT = {".py", ".sh", ".mjs", ".cjs", ".js", ".json", ".jsonl", ".txt", ".toml", ".yaml", ".yml", ".cfg", ".csv", ".md"}
TEXT_MAX = 20 << 20
MIRROR_MAX_GB = 30

PREP = r'''
import json, os, shutil, subprocess, sys
root, job = sys.argv[1], sys.argv[2]
m = json.load(open(job + "/manifest.json"))
keep = set(m["files"])
for d in m["dirs"]:                       # a file deleted on the server must not linger here
    os.makedirs(root + d, exist_ok=True)
    for at, dirs, files in os.walk(root + d, topdown=False):
        for f in files:
            p = os.path.join(at, f)
            if p[len(root):] not in keep: os.unlink(p)
        for x in dirs:
            p = os.path.join(at, x)
            if os.path.islink(p):
                if p[len(root):] not in keep: os.unlink(p)
            elif not os.listdir(p): os.rmdir(p)
os.makedirs(root + m["cwd"], exist_ok=True)
missing = [f for f in m["files"] if not os.path.lexists(root + f)]
if missing: print("missing after copy:", missing[:3], file=sys.stderr); sys.exit(1)
'''

RUN = r'''#!/bin/bash
job="$(cd "$(dirname "$0")" && pwd)"; root="$HOME/@MIRROR@"
py="$HOME/offload-env/py/bin"
"$py/python3" "$job/prep.py" "$root" "$job" || exit 97
cd "$root@CWD@" || exit 97
export PATH="$py:@PATH@$PATH" OFFLOAD_THREADS=@N@ OMP_NUM_THREADS=@N@ OFFLOAD_HOST=@HOST@ PYTHONDONTWRITEBYTECODE=1 COMPUTE_NODE=@HOST@
set -m
@PRIO@bash "$job/job.sh" </dev/null &
jp=$!
( cat >/dev/null; kill -TERM -$jp 2>/dev/null; sleep 5; kill -KILL -$jp 2>/dev/null ) &
wp=$!
# memory: every 2 s, the job's whole process group; the peak goes back to `compute`
( pk=0; while kill -0 $jp 2>/dev/null; do s=$(ps -A -o pgid=,rss= | awk -v g=$jp '$1==g{t+=$2}END{print t+0}'); [ "${s:-0}" -gt "$pk" ] && { pk=$s; echo $pk > "$job/peak_kb"; }; sleep 2; done ) </dev/null >/dev/null 2>&1 &
mp=$!
@WATCH@
wait $jp; rc=$?
kill $mp 2>/dev/null; wait $mp 2>/dev/null; [ -s "$job/peak_kb" ] && echo "[cpu-offload] peak memory: $(( $(cat "$job/peak_kb") / 1024 )) MB" >&2
kill -TERM -$wp ${gp:+-$gp} 2>/dev/null
[ -e "$job/preempted" ] && exit 97
echo $rc > "$job/rc"
exit $rc
'''


def inside(p, d):
    return p == d or p.startswith(d.rstrip("/") + "/")


def files_under(p):
    if not os.path.isdir(p) or os.path.islink(p):
        return [p]
    out = []
    for at, dirs, files in os.walk(p):
        links = [d for d in dirs if os.path.islink(os.path.join(at, d))]
        dirs[:] = [d for d in dirs if d not in SKIP and d not in links]
        out += [os.path.join(at, f) for f in files + links if not f.endswith(".blend1")]
    return out


def swap(data, far_root, back=False):
    here, far = HERE_HOME.encode(), (far_root + HERE_HOME).encode()
    if back:
        return data.replace(far, here)
    return re.sub(re.escape(here) + rb"(?![\w.-])", lambda m: far, data)


def names_home(path, cache):
    """Whether a text file mentions the server's home folder. Remembered by size and time, so big folders are read once."""
    st = os.lstat(path)
    if os.path.splitext(path)[1] not in TEXT or st.st_size > TEXT_MAX or os.path.islink(path):
        return False
    key = [st.st_size, st.st_mtime_ns]
    old = cache.get(path)
    if old and old[:2] == key:
        return old[2]
    hit = HERE_HOME.encode() in Path(path).read_bytes()
    cache[path] = key + [hit]
    return hit


def far_home(co, host):
    """The machine's home folder, where the mirror lives: COMPUTE_MAC_HOME / COMPUTE_PC_HOME, or asked once and kept."""
    if host not in FAR_HOME:
        FAR_HOME[host] = os.environ.get(f"COMPUTE_{host.upper()}_HOME") or co.sh(co.ssh_argv(host, co.remote_cmd(host, ["pwd"])), 30).stdout.strip()
    return FAR_HOME[host]


def run(a, co):
    """co is the cpu-offload module: its machines, ssh and locks."""
    host, h = a.on, co.HOSTS[a.on]
    log = lambda m: co.log(f"{host}: {m}")
    # Two jobs may share the Mac. Each place has a mirror of its own: preparing one job removes files the other may still use.
    for n in range(1, PLACES[host] + 1):
        slot = co.Slot(host, n)
        if slot.try_take(f"compute job from pid {os.getpid()}"): break
    else:
        log("busy with other jobs"); return NOT_TAKEN
    mirror = MIRROR[host] if n == 1 else MIRROR[host].replace("offload-root", f"offload-root-{n}")
    command = " ".join(a.command)
    command = command[3:] if command.startswith("-- ") else command
    cwd = os.path.abspath(a.cwd)
    full = lambda p: os.path.normpath(os.path.join(cwd, os.path.expanduser(p)))
    ins, outs = [full(p) for p in a.inp], [full(p) for p in a.out]
    for p in ins:
        if not os.path.exists(p):
            log(f"input missing: {p}"); return 2

    ok, why = co.check_host(host, [])
    if not ok:
        log(why); return NOT_TAKEN
    root = f"{far_home(co, host)}/{mirror}"
    # after check_host, which finds out whether the PC runs Windows or Linux
    ssh = "ssh " + " ".join(shlex.quote(x) for x in co.ssh_argv(host, "")[1:-2])
    far_rsync = ["--rsync-path=wsl -d Ubuntu --cd ~ -- rsync"] if host == "pc" and not h["linux"] else []

    t0 = time.time()
    jid = time.strftime("%Y%m%d-%H%M%S-") + str(os.getpid())
    cache_f = co.STATE / "names-home.json"
    try: cache = json.loads(cache_f.read_text())
    except (OSError, ValueError): cache = {}
    for d in outs: os.makedirs(d, exist_ok=True)
    everything = sorted({f for p in ins + outs for f in files_under(p)})
    swapped = [f for f in everything if names_home(f, cache)]
    tmp_cache = cache_f.with_suffix(f".{os.getpid()}"); tmp_cache.write_text(json.dumps(cache)); tmp_cache.replace(cache_f)
    dirs = [p for p in ins if os.path.isdir(p)] + outs

    with tempfile.TemporaryDirectory(prefix="home-run-") as tmp:
        stage = Path(tmp) / "stage"; job = stage / "jobs" / jid; job.mkdir(parents=True)
        for f in swapped:
            t = Path(f"{stage}{f}"); t.parent.mkdir(parents=True, exist_ok=True)
            t.write_bytes(swap(Path(f).read_bytes(), root)); shutil.copystat(f, t)
        (job / "manifest.json").write_text(json.dumps(dict(files=everything, dirs=dirs, cwd=cwd)))
        (job / "prep.py").write_text(PREP)
        (job / "job.sh").write_bytes(swap(command.encode(), root) + b"\n")
        text = RUN
        for k, v in dict(MIRROR=mirror, CWD=cwd, PATH=h["path"], N=str(a.threads or h["threads"]), HOST=host, PRIO=h["prio"], WATCH=co.game_watch(host, "$job")).items(): text = text.replace(f"@{k}@", v)
        (job / "run.sh").write_text(text)
        far = f"{h['ssh']}:{mirror}"
        made = co.sh(co.ssh_argv(host, co.remote_cmd(host, ["mkdir", "-p", f"{mirror}/jobs"])), 60)
        if made.returncode != 0:
            log("could not reach it"); return NOT_TAKEN
        size = co.sh(co.ssh_argv(host, co.remote_cmd(host, ["du", "-sk", mirror])), 60).stdout.split()
        if size and size[0].isdigit() and int(size[0]) > MIRROR_MAX_GB << 20:
            log("clearing the old copies of inputs")
            co.sh(co.ssh_argv(host, co.remote_cmd(host, ["rm", "-rf", mirror])), 300)
        listing = Path(tmp) / "files"; skip = set(swapped)
        listing.write_bytes(b"\0".join(f.lstrip("/").encode() for f in everything if f not in skip))
        base = ["rsync", "-a", "--no-owner", "--no-group", "-e", ssh, *far_rsync]
        for argv in (base + ["--from0", f"--files-from={listing}", "/", far + "/"], base + [f"{stage}/", far + "/"]):
            r = subprocess.run(argv, capture_output=True, text=True)
            if r.returncode != 0:
                log(f"copy failed: {r.stderr.strip()[-300:]}"); return NOT_TAKEN
        log(f"{len(everything)} files ready in {time.time() - t0:.0f}s; running")

        t1 = time.time()
        p = subprocess.Popen(co.ssh_argv(host, co.remote_cmd(host, ["bash", f"{mirror}/jobs/{jid}/run.sh"])), stdin=subprocess.PIPE)
        try:
            rc = p.wait(a.timeout * 60 if a.timeout else None)
        except subprocess.TimeoutExpired:
            log(f"stopped after {a.timeout} min"); rc = 124
        finally:
            p.stdin.close()             # the far side stops the job when this closes
            p.wait()
        def bring(i, d):
            """One output folder of the job, into the temp folder, with this server's paths. None if the copy failed."""
            got = Path(tmp) / f"out{i}"; got.mkdir()
            r = subprocess.run(base + [f"{far}{d}/", f"{got}/"], capture_output=True, text=True)
            if r.returncode != 0:
                log(f"could not copy results back: {r.stderr.strip()[-300:]}"); return None
            mark = (root + HERE_HOME).encode()
            for f in files_under(str(got)):
                if os.path.splitext(f)[1] in TEXT and not os.path.islink(f):
                    data = Path(f).read_bytes()
                    if mark in data:
                        st = os.stat(f); Path(f).write_bytes(swap(data, root, back=True)); os.utime(f, ns=(st.st_atime_ns, st.st_mtime_ns))
            return got

        if rc == 124:                   # out of time: what it did finish goes beside each output folder, never into it
            for i, d in enumerate(outs):
                got = bring(i, d)
                if got is None: continue
                subprocess.run(["rsync", "-a", "-m", f"--compare-dest={d}/", f"{got}/", f"{d}.partial/"], check=False)
                n = len(files_under(f"{d}.partial"))
                log(f"out of time; {n} finished files are in {d}.partial" if n else f"out of time; nothing new for {d}")
            return rc
        seen = co.sh(co.ssh_argv(host, co.remote_cmd(host, ["cat", f"{mirror}/jobs/{jid}/rc"])), 30).stdout.strip()
        if seen != str(rc):             # the machine went away (sleep, a game), not the job
            log("lost the machine partway"); return NOT_TAKEN
        if rc == 0:
            for i, d in enumerate(outs):
                if bring(i, d) is None: return NOT_TAKEN
            for i, d in enumerate(outs):
                subprocess.run(["rsync", "-a", f"{Path(tmp) / f'out{i}'}/", f"{d}/"], check=True)
        co.sh(co.ssh_argv(host, co.remote_cmd(host, ["rm", "-rf", f"{mirror}/jobs/{jid}"])), 30)
        log(f"finished in {time.time() - t1:.0f}s, rc={rc}")
        return rc
