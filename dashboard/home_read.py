#!/usr/bin/env python3
"""Read-only status probe for the PC (Windows or Linux) and the MacBook: CPU/load, RAM, and whether a game runs.

Checks Tailscale first, when you use it, so sleeping or away machines are never touched over SSH.
Prints one JSON object on stdout. Never writes anything on the remote host."""
import fcntl, json, os, re, subprocess, sys
from pathlib import Path
import pool_config as conf

# Names from ~/.ssh/config, or user@host. A PC that starts in two systems has a name for each; leave out what you don't have.
TARGETS = {
    "pc": os.environ.get("COMPUTE_PC_WINDOWS_HOST", ""),
    "pc-linux": os.environ.get("COMPUTE_PC_LINUX_HOST", ""),
    "mac": os.environ.get("COMPUTE_MAC_HOST", ""),
}
# While one of these programs runs on the PC, it gets no jobs. Exact process names, like "game.exe,othergame".
GAMES = [g for g in conf.words("COMPUTE_GAME_PROCESSES") if re.fullmatch(r"[\w. -]+", g)]
# Virtual machines on the PC that need their cores for themselves: words from their qemu command line, like "build-vm".
VMS = conf.words("COMPUTE_PC_VMS")


def tailscale_online(target):
    """True/False from local tailscaled, or None if that is not known (no Tailscale, or not a machine on it)."""
    host = target.rpartition("@")[2].lower()
    try:
        r = subprocess.run(["tailscale", "status", "--json"], capture_output=True, text=True, timeout=4, stdin=subprocess.DEVNULL)
        if r.returncode != 0:
            return None
        d = json.loads(r.stdout)
        for p in (d.get("Peer") or {}).values():
            if host in (p.get("TailscaleIPs") or []) or host == str(p.get("DNSName") or "").split(".")[0].lower():
                return bool(p.get("Online"))
    except (OSError, ValueError, subprocess.TimeoutExpired):
        pass
    return None


def ssh(target, cmd, timeout=9):
    return subprocess.run(
        ["ssh", "-o", "ConnectTimeout=4", "-o", "BatchMode=yes", target, cmd],
        capture_output=True, text=True, timeout=timeout, stdin=subprocess.DEVNULL,
    )


def _normalize_split(used_gb, items):
    """Build clean mem_split list whose parts sum to used_gb (accounting for RSS/WS shared-page overlap)."""
    # items: [(id, label, raw_gb), ...] for non-sys buckets; last bucket is remainder ("sys")
    non_sys = [(i, lbl, max(0.0, v)) for i, lbl, v in items[:-1]]
    sys_id, sys_lbl, _ = items[-1]
    raw_sum = sum(v for _, _, v in non_sys)
    # Leave a small floor for OS if process RSS/WS sums above total used due to shared libraries
    cap = used_gb * 0.9 if raw_sum > used_gb * 0.92 and used_gb > 0 else used_gb
    scale = (cap / raw_sum) if raw_sum > cap and raw_sum > 0 else 1.0
    out = []
    acc = 0.0
    for i, lbl, v in non_sys:
        g = round(v * scale, 1)
        acc += g
        out.append(dict(id=i, label=lbl, gb=g))
    out.append(dict(id=sys_id, label=sys_lbl, gb=round(max(0.0, used_gb - acc), 1)))
    return out


def job_here(host):
    """Whether cpu-offload runs a job there now: it holds a lock (the Mac has two). Then, and only then, is it worth asking what the jobs use."""
    for name in (f"{host}.lock", f"{host}-2.lock"):
        try:
            with open(Path.home() / f".cache/cpu-offload/{name}") as f: fcntl.flock(f, fcntl.LOCK_SH | fcntl.LOCK_NB)
        except BlockingIOError: return True
        except OSError: pass
    return False


def job_uses(ps_lines):
    """Cores and memory of each cpu-offload job: everything in the process group of its job.sh. Lines are pgid, rss, cpu%, command.
    Keyed by the process on the server that runs it, the end of the job's folder name ("" when the folder doesn't say)."""
    rows = [l.split(None, 3) for l in ps_lines]
    rows = [r for r in rows if len(r) == 4 and r[0].isdigit()]
    out = {}
    for r in rows:
        m = re.search(r"bash (\S*offload\S*/)?job\.sh$", r[3].strip())
        if not m: continue
        pid = re.search(r"-(\d+)/$", m[1] or ""); mine = [x for x in rows if x[0] == r[0]]
        out[pid[1] if pid else ""] = dict(cpu=round(sum(float(x[2]) for x in mine) / 100, 1), mb=round(sum(int(x[1]) for x in mine) / 1024))
    return out


def vm_uses(ps_lines):
    """Live VMs from VMS running on the PC (from ps, never PID files so stale files can't stick).
    Returns dict(cpus=int, mb=int, name=str)."""
    cpus = 0
    rss_kb = 0
    names = []
    for line in ps_lines:
        parts = line.split(None, 3)
        if len(parts) < 4 or not parts[1].isdigit():
            continue
        cmd = parts[3]
        if "qemu-system-x86_64" not in cmd:
            continue
        label = next((v for v in VMS if v in cmd), None)
        if not label:
            continue
        m = re.search(r"(?:^|\s)-smp\s+(\d+)", cmd)
        cpus += int(m.group(1)) if m else 4
        rss_kb += int(parts[1])
        if label not in names:
            names.append(label)
    return dict(cpus=cpus, mb=round(rss_kb / 1024), name=", ".join(names))


def probe_pc():
    games = ",".join("'" + g.removesuffix(".exe") + "'" for g in GAMES) or "''"
    ps = (
        "$os=Get-CimInstance Win32_OperatingSystem;"
        "$cpu=(Get-CimInstance Win32_Processor | Measure-Object LoadPercentage -Average).Average;"
        "$procs=Get-Process -ErrorAction SilentlyContinue;"
        "$ow=[bool]($procs | Where-Object { $_.ProcessName -in " + games + " });"
        "$sysNames=@('System','Idle','Registry','Memory Compression','csrss','smss','wininit','services','lsass','svchost','dwm','explorer','SearchHost','SearchIndexer','RuntimeBroker','ShellExperienceHost','StartMenuExperienceHost','MsMpEng','SecurityHealthService','spoolsv','conhost','WmiPrvSE','fontdrvhost','audiodg','sihost','ctfmon','taskhostw','dllhost','dasHost','TextInputHost','AggregatorHost','LsaIso','NisSrv','SgrmBroker','winlogon','lsaiso','CompPkgSrv','LockApp','WidgetService','Widgets','PhoneExperienceHost');"
        "$jobRe='^(vmmem|wsl|ffmpeg|whisper|python|node|claude|codex|agy|cpu-offload)';"
        "$j=0L;$u=0L;"
        "foreach($p in $procs){$n=$p.ProcessName;$w=[int64]$p.WorkingSet64;if($n -imatch $jobRe){$j+=$w}elseif($sysNames -notcontains $n){$u+=$w}};"
        "Write-Output \"cpu=$cpu free=$($os.FreePhysicalMemory) total=$($os.TotalVisibleMemorySize) ow=$ow jobs=$j user=$u\""
    )
    r = ssh(TARGETS["pc"], f"powershell -NoProfile -NonInteractive -Command \"{ps}\"", timeout=12)
    if r.returncode != 0:
        return dict(online=False, via="ssh")
    vals = dict(re.findall(r"(\w+)=([^\s]+)", r.stdout))
    if "total" not in vals:
        return dict(online=False, via="ssh")
    total_gb = float(vals["total"]) / 1048576
    free_gb = float(vals["free"]) / 1048576
    used_gb = round(max(0.0, total_gb - free_gb), 1)
    out = dict(
        online=True, sub="Windows",
        mem_used=used_gb,
        mem_total=round(total_gb, 1),
        gaming=vals.get("ow", "").lower() == "true",
    )
    if "jobs" in vals and "user" in vals:
        try:
            jobs_gb = float(vals["jobs"]) / 1073741824
            user_gb = float(vals["user"]) / 1073741824
            out["mem_split"] = _normalize_split(used_gb, [
                ("apps", "Your apps", user_gb),
                ("agents", "Agents", jobs_gb),
                ("sys", "Windows", 0.0),
            ])
        except ValueError:
            pass
    if job_here("pc"):
        try:
            u = job_uses(ssh(TARGETS["pc"], "wsl -d Ubuntu -- ps -eo pgid=,rss=,pcpu=,args=", timeout=6).stdout.splitlines())
            if u: out["job_uses"] = u
        except (OSError, ValueError, subprocess.TimeoutExpired): pass
    try:
        out["cpu_pct"] = int(round(float(vals["cpu"])))
    except (KeyError, ValueError):
        pass
    return out


def gaming():
    """The shell test for "a game runs"."""
    names = "|".join(re.escape(g[:15]) for g in GAMES)      # Linux keeps 15 characters of a name
    return f"pgrep -x '{names}' >/dev/null" if GAMES else "false"


# "unit KB" for every app and service of the login (uid 1000) and every ssh session but the desktop's own. QEMU is left to vm_uses.
UNITS = r"""cd /sys/fs/cgroup/user.slice/user-1000.slice; for f in user@1000.service/*/*/memory.stat user@1000.service/*/*/*/memory.stat session-*.scope/memory.stat; do
 d=${f%/memory.stat}; n=${d##*/}; case $n in *.slice|session-1.scope) continue;; esac; grep -qx qemu.* $(sed 's|^|/proc/|; s|$|/comm|' $d/cgroup.procs 2>/dev/null) /dev/null 2>/dev/null && continue
 p=${n%.scope}; p=${p##*-}; case $n in app-*Chrome-*.scope) grep -qa -- --headless /proc/$p/cmdline 2>/dev/null && n=headless:$p; grep -lqa -- --headless $(sed 's|^|/proc/|; s|$|/cmdline|' $d/cgroup.procs) 2>/dev/null && n=headless:$p;; esac
 echo "$n $(awk '/^(anon|shmem) /{s+=$2} END{print int(s/1024)}' $f)"; done"""


def probe_pc_linux():
    r = ssh(TARGETS["pc-linux"], "head -1 /proc/stat; sleep 0.4; head -1 /proc/stat; cat /proc/loadavg; grep -E '^(MemTotal|MemAvailable):' /proc/meminfo;"
            " echo gpu $(cat /sys/class/drm/card*/device/gpu_busy_percent | head -1); " + gaming() + " && echo game;"
            " echo __PS__; ps -eo pgid=,rss=,pcpu=,args=; echo __APPS__; " + UNITS)
    head, _, rest = r.stdout.partition("__PS__\n")
    ps, _, apps = rest.partition("__APPS__\n")
    lines = head.splitlines()
    mem = dict(re.findall(r"^(Mem\w+):\s+(\d+)", head, re.M))
    if len(lines) < 5 or len(mem) < 2: return dict(online=False, via="ssh")
    a, b = ([int(x) for x in l.split()[1:9]] for l in lines[:2])
    spent, idle = sum(b) - sum(a), b[3] + b[4] - a[3] - a[4]
    total, free = int(mem["MemTotal"]) / 1048576, int(mem["MemAvailable"]) / 1048576
    used = round(total - free, 1)
    # Each app's own memory, as the system counts it: adding up processes counts what they share many times over.
    # The agents' things: a browser without a window, jobs over ssh, their VMs.
    ps_lines = ps.splitlines()
    uses = job_uses(ps_lines)
    vm = vm_uses(ps_lines)
    units = [(n, int(kb) / 1048576) for n, kb in (l.split() for l in apps.splitlines() if len(l.split()) == 2)]
    theirs = lambda n: n.startswith(("agent-", "headless:", "session-"))
    own = sum(g for n, g in units if not theirs(n))
    ours = max(vm["mb"] / 1024, 0) + sum(g for n, g in units if theirs(n))
    out = dict(online=True, sub="Linux", cpu_pct=round(100 * (1 - idle / spent)) if spent else 0, mem_used=used, mem_total=round(total, 1),
               load=[float(x) for x in lines[2].split()[:3]], gaming="game" in lines,
               vm_cpus=vm["cpus"],
               mem_split=_normalize_split(used, [("apps", "Your apps", own), ("agents", "Agents", ours), ("sys", "Linux", 0.0)]))
    if vm["name"]:
        out["vm_name"] = vm["name"]
    gpu = re.search(r"^gpu (\d+)", head, re.M)
    if gpu: out["gpu_pct"] = min(100, int(gpu[1]))
    if uses: out["job_uses"] = uses
    return out


def probe_mac():
    r = ssh(TARGETS["mac"], "sysctl -n vm.loadavg hw.memsize; vm_stat; echo __PS__; pmset -g batt | head -1; ioreg -r -d 1 -w 0 -c IOAccelerator | grep -oE 'Device Utilization %.=[0-9]+'; ps -axo pid=,comm=; echo __TOP__; top -l 1 -n 2000 -stats pid,mem; echo __JOB__; ps -axo pgid=,rss=,pcpu=,command=", timeout=9)
    if r.returncode != 0:
        return dict(online=False, via="ssh")
    head, _, ps_block = r.stdout.partition("__PS__\n")
    ps_block, _, job_block = ps_block.partition("__JOB__\n")
    lines = head.splitlines()
    if len(lines) < 3:
        return dict(online=False, via="ssh")
    load_m = re.findall(r"[0-9]+(?:\.[0-9]+)?", lines[0])
    try:
        total_bytes = int(lines[1].strip())
    except ValueError:
        return dict(online=False, via="ssh")
    ps_m = re.search(r"page size of (\d+) bytes", lines[2])
    page_size = int(ps_m.group(1)) if ps_m else 16384
    pages = {}
    for l in lines[3:]:
        m = re.match(r"^\s*([^:]+):\s*(\d+)", l)
        if m:
            pages[m.group(1).strip()] = int(m.group(2))
    # Activity Monitor formula: App Memory (Anonymous - Purgeable) + Wired + Compressor occupied
    used_pages = (
        max(0, pages.get("Anonymous pages", 0) - pages.get("Pages purgeable", 0))
        + pages.get("Pages wired down", 0)
        + pages.get("Pages occupied by compressor", 0)
    )
    used_gb = round(used_pages * page_size / 1073741824, 1)
    out = dict(
        online=True,
        mem_used=used_gb,
        mem_total=round(total_bytes / 1073741824, 1),
    )
    if ps_block:
        out["on_battery"] = "Battery Power" in ps_block.splitlines()[0]
        names, _, sizes = ps_block.partition("__TOP__\n")
        # Each process's own memory, as Activity Monitor shows it. `ps` counts what processes share once for each of them.
        own = {m[1]: float(m[2]) * {"B": 0, "K": 1, "M": 1024, "G": 1048576}[m[3]] for m in re.finditer(r"^(\d+)\s+([\d.]+)([BKMG])[+-]?\s*$", sizes, re.M)}
        job_re = re.compile(r"(?:^|/)(?:xcodebuild|swift|swift-frontend|clang|ld|simctl|Simulator|launchd_sim|SpringBoard|whisper|ffmpeg|claude|codex|agy|node|python|qemu|cpu-offload)(?:$|[-./ \d])|/CoreSimulator/|/Xcode\.app/|/ms-playwright/|/offload", re.I)
        jobs_kb = apps_kb = 0
        for pl in names.splitlines():
            pid, _, comm = pl.strip().partition(" ")
            kb, comm = own.get(pid, 0), comm.strip()
            if comm.startswith(("/Applications/", "/System/Applications/")) and "/Xcode" not in comm:
                apps_kb += kb
            elif job_re.search(comm):
                jobs_kb += kb
            elif comm.startswith("/Users/"):
                apps_kb += kb
        out["mem_split"] = _normalize_split(used_gb, [
            ("apps", "Your apps", apps_kb / 1048576),
            ("agents", "Agents", jobs_kb / 1048576),
            ("sys", "macOS", 0.0),
        ])
    gpu = re.search(r'Device Utilization %"=(\d+)', ps_block)
    if gpu: out["gpu_pct"] = min(100, int(gpu.group(1)))
    try: out["busy"] = round(sum(float(l.split(None, 3)[2]) for l in job_block.splitlines()) / 100, 2)
    except (ValueError, IndexError): pass
    if job_here("mac"):
        u = job_uses(job_block.splitlines())
        if u: out["job_uses"] = u
    if len(load_m) >= 3:
        out["load"] = [round(float(x), 2) for x in load_m[:3]]
    return out


def main():
    host = sys.argv[1] if len(sys.argv) > 1 else ""
    if host not in ("pc", "mac"):
        sys.exit(2)
    if host == "pc" and TARGETS["pc-linux"] and tailscale_online(TARGETS["pc-linux"]) is not False:
        try: res = probe_pc_linux()
        except (OSError, ValueError, subprocess.TimeoutExpired): res = {}
        if res.get("online"):
            print(json.dumps(res)); return
    if not TARGETS[host]:
        print(json.dumps(dict(online=False, via="not set up")))
        return
    ts_up = tailscale_online(TARGETS[host])
    if ts_up is False:
        print(json.dumps(dict(online=False, via="tailscale")))
        return
    try:
        res = probe_pc() if host == "pc" else probe_mac()
    except (OSError, subprocess.TimeoutExpired):
        res = dict(online=False, via="ssh")
    print(json.dumps(res))


if __name__ == "__main__":
    main()
