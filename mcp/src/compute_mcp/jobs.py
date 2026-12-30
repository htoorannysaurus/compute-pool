"""Jobs: make the folder, start it, read it back. The scheduler (`compute`) picks the machine and keeps the line."""

import json
import os
import re
import secrets
import shutil
import subprocess
import sys
import threading
import time
from pathlib import Path

from . import config

ID = re.compile(r"[a-z0-9]{4}-[a-z0-9]{6}")
NAME = re.compile(r"[A-Za-z0-9_][A-Za-z0-9._-]{0,80}(?:/[A-Za-z0-9_][A-Za-z0-9._-]{0,80}){0,4}")
SECRET = re.compile(
    r"sk-[A-Za-z0-9_-]{20}|AIza[0-9A-Za-z_-]{30}|gh[pousr]_[A-Za-z0-9]{30}|xox[abpr]-[A-Za-z0-9-]{10}|AKIA[0-9A-Z]{16}|BEGIN [A-Z ]*PRIVATE KEY"
)
ACTIVE = ("waiting", "starting", "running", "stopping")
OURS = re.compile(rb"^(?:compute: |\[colab-run\] |\[cpu-offload\] ).*\n?", re.M)
HEAD = 200_000
PATH = f"{Path.home()}/.local/bin:/usr/local/bin:/usr/bin:/bin"  # not the connector's own Python
_lock = threading.Lock()


class JobError(Exception):
    """Something the caller can fix; the text is shown to it."""


def read(path: Path) -> dict:
    return json.loads(path.read_text())


def write(path: Path, data: dict) -> None:
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(data, indent=1))
    tmp.replace(path)


def folder(job_id: str) -> Path:
    if not ID.fullmatch(job_id or ""):
        raise JobError("That is not a job ID. compute_status lists the recent ones.")
    f = config.JOBS / job_id
    if not (f / "job.json").exists():
        raise JobError(f"No job {job_id}. Jobs are kept for {config.KEEP_DAYS} days.")
    return f


def rates() -> dict[str, float]:
    """Units an hour of each Colab machine, from colab-run's own table, for both accounts' names."""
    out = {}
    for name, rate in re.findall(r'dict\(name="(pool-[\w]+)".*?\brate=([\d.]+)', config.COLAB_RUN.read_text()):
        out[name] = out[name + "-1"] = float(rate)
    if not out:
        raise JobError("Could not read what the Colab machines cost, so no job was started.")
    return out


def log_parts(f: Path) -> bytes:
    """The start of the log, where the scheduler says where the job went."""
    with open(f / "log.txt", "rb") as h:
        return h.read(HEAD)


def command(job: dict, f: Path) -> list[str]:
    argv = [config.COMPUTE, "run", "--project", "claude-app", "--kind", "claude-app-gpu" if job["gpu_gb"] else "claude-app-cpu",
            "--label", "Private job" if job["private"] else job["title"], "--cpus", str(job["cpus"]), "--timeout", str(job["minutes"]),
            "--privacy", "local-only" if job["private"] else "cloud-ok"]
    if job["gpu_gb"]:
        argv += ["--vram", f"{job['gpu_gb']}G", "--no-spill"]
    elif job["internet"]:
        argv += ["--needs", "colab"]
    return [*argv, "--in", str(f / "in"), "--out", str(f / "out"), "--", "python3", str(f / "in" / "runner.py")]


def _unit(job_id: str) -> str:
    return f"compute-mcp-job-{job_id}.service"


def _systemctl(*args: str) -> subprocess.CompletedProcess:
    return subprocess.run(["systemctl", "--user", *args], capture_output=True, text=True, timeout=100)


def state(job_id: str) -> dict:
    f = folder(job_id)
    try:
        s = read(f / "state.json")
    except (OSError, ValueError):
        s = dict(status="waiting", at=f.stat().st_mtime)
    if s["status"] in ACTIVE and time.time() - s["at"] > 15 and _systemctl("is-active", _unit(job_id)).stdout.strip() not in ("active", "activating", "deactivating"):
        s = read(f / "state.json") if (f / "state.json").exists() else s
        if s["status"] in ACTIVE:
            s.update(status="failed", why="the server restarted while it ran", ended=time.time())
            write(f / "state.json", s)
            record(read(f / "job.json"), s)
    return s


def recent(limit: int) -> list[dict]:
    if not config.JOBS.is_dir():
        return []
    ids = sorted((p.name for p in config.JOBS.iterdir() if ID.fullmatch(p.name) and (p / "job.json").exists()),
                 key=lambda i: read(config.JOBS / i / "job.json")["at"], reverse=True)
    return [describe(i) for i in ids[:limit]]


def describe(job_id: str) -> dict:
    f = folder(job_id)
    job, s = read(f / "job.json"), state(job_id)
    now = s.get("ended") or time.time()
    out = dict(job_id=job_id, title=job["title"], status=s["status"])
    if s.get("why"):
        out["why"] = s["why"]
    if s.get("machine"):
        out["machine"] = s["machine"]
    if s.get("started"):
        out["minutes_run"] = round((now - s["started"]) / 60, 1)
        out["units_at_most"] = s.get("units", round(s.get("rate", 0) * (now - s["started"]) / 3600, 3))
    if "rc" in s:
        out["exit_code"] = s["rc"]
    out["limits"] = dict(minutes=job["minutes"], units=job["max_units"])
    return out


def record(job: dict, s: dict) -> None:
    """One line per finished job, kept for good. A private job leaves no title."""
    row = dict(id=job["id"], at=job["at"], title="Private job" if job["private"] else job["title"], machine=s.get("machine"), status=s["status"],
               why=s.get("why"), rc=s.get("rc"), minutes=round((s["ended"] - s["started"]) / 60, 1) if s.get("started") else 0, units=s.get("units", 0))
    with open(config.JOBS / "jobs.jsonl", "a") as h:
        h.write(json.dumps(row) + "\n")


def _units_today() -> float:
    """Spent by today's finished jobs, plus the whole limit of each job still going."""
    midnight = time.mktime((*time.localtime()[:3], 0, 0, 0, 0, 0, -1))
    total = 0.0
    try:
        rows = [json.loads(x) for x in (config.JOBS / "jobs.jsonl").read_text().splitlines()]
    except OSError:
        rows = []
    total += sum(r["units"] for r in rows if r["at"] >= midnight)
    return total + sum(j["max_units"] for j in _active())


def _active() -> list[dict]:
    out = []
    for p in config.JOBS.iterdir() if config.JOBS.is_dir() else []:
        if ID.fullmatch(p.name) and (p / "job.json").exists() and state(p.name)["status"] in ACTIVE:
            out.append(read(p / "job.json"))
    return out


def _clean() -> None:
    for p in config.JOBS.iterdir():
        if ID.fullmatch(p.name) and not p.is_symlink() and time.time() - p.stat().st_mtime > config.KEEP_DAYS * 86400:
            if not (p / "job.json").exists() or state(p.name)["status"] not in ACTIVE:
                shutil.rmtree(p)


def start(*, title: str, script: str, language: str, files: dict[str, str], results_from: list[str], gpu_gb: int, cpus: int,
          minutes: int, max_units: float, internet: bool, private: bool) -> str:
    if not script.strip():
        raise JobError("The script is empty.")
    if private and (gpu_gb or internet):
        raise JobError("A private job stays on the home server, which has no GPU for jobs and gives them no internet. Leave those out, or ask the user whether this may go to Google Colab.")
    if sum(map(len, files.values())) + len(script) > config.MAX_INPUT_CHARS:
        raise JobError("Script and files together are over 1 million characters. Have the script download the data (internet=true) instead.")
    for name in files:
        if not NAME.fullmatch(name):
            raise JobError(f"'{name}' can't be used as a file name. Use letters, digits, dots, dashes and folders like data/a.csv.")
    if not private and any(SECRET.search(t) for t in [script, *files.values()]):
        raise JobError("This looks like it holds a key or password. Those never go into a job.")
    sources = []
    for other in results_from:
        f = folder(other)
        if state(other)["status"] in ACTIVE:
            raise JobError(f"Job {other} is still going, so its results aren't ready.")
        if read(f / "job.json")["private"] and not private:
            raise JobError(f"Job {other} was private, so a job that uses its results must be private too.")
        sources.append(f)
    rate = max(rates().values()) if gpu_gb else 0.26
    with _lock:
        config.JOBS.mkdir(mode=0o700, exist_ok=True)
        _clean()
        if len(_active()) >= config.MAX_ACTIVE:
            raise JobError(f"{config.MAX_ACTIVE} jobs from Claude chats are already going or waiting. Let one finish or stop one.")
        uses_colab = not private
        ceiling = max_units if gpu_gb else min(max_units, round(rate * minutes / 60 + 0.01, 2)) if uses_colab else 0.01
        spent = _units_today()
        if spent + ceiling > config.DAY_UNITS:
            raise JobError(f"Claude chats may use {config.DAY_UNITS:.0f} units a day together. Used or set aside today: {spent:.1f}; this job could use {ceiling:.1f}. Lower max_units, or wait for a job to finish.")
        job_id = f"{time.strftime('%m%d')}-{secrets.token_hex(3)}"
        f = config.JOBS / job_id
        (f / "in/files").mkdir(parents=True, mode=0o700)
        (f / "out").mkdir()
        shutil.copyfile(Path(__file__).with_name("runner.py"), f / "in/runner.py")
        main = "main.py" if language == "python" else "main.sh"
        (f / "in" / main).write_text(script)
        for name, text in files.items():
            p = f / "in/files" / name
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_text(text)
        for src in sources:
            for p in results(src):
                to = f / "in/files" / src.name / Path(*p.relative_to(src).parts[1:])
                to.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(p, to)
        write(f / "in/spec.json", dict(script=main, language=language, internet=internet))
        job = dict(id=job_id, at=time.time(), title=title, language=language, gpu_gb=gpu_gb, cpus=cpus, minutes=minutes, max_units=ceiling, internet=internet, private=private)
        write(f / "job.json", job)
        (f / "log.txt").touch()
        r = subprocess.run(["systemd-run", "--user", "--quiet", "--collect", f"--unit={_unit(job_id)}", "-p", "KillMode=mixed", "-p", "TimeoutStopSec=90",
                            f"--setenv=PATH={PATH}", f"--setenv=COMPUTE_MCP_JOBS={config.JOBS}", f"--setenv=COMPUTE_BIN={config.COMPUTE}",
                            f"--setenv=COLAB_RUN_FILE={config.COLAB_RUN}", f"--working-directory={f}", sys.executable, "-m", "compute_mcp.supervise", job_id],
                           capture_output=True, text=True, timeout=20)
        if r.returncode:
            shutil.rmtree(f)
            raise JobError(f"Could not start the job: {r.stderr.strip()[-200:]}")
    return job_id


def stop(job_id: str) -> dict:
    folder(job_id)
    if state(job_id)["status"] in ACTIVE:
        r = _systemctl("stop", _unit(job_id))
        if r.returncode and state(job_id)["status"] in ACTIVE:
            raise JobError(f"Could not stop it: {r.stderr.strip()[-200:]}")
    return describe(job_id)


def log_tail(job_id: str, chars: int) -> str:
    """What the script printed last, without the scheduler's own lines."""
    p = folder(job_id) / "log.txt"
    size = p.stat().st_size
    with open(p, "rb") as h:
        h.seek(max(0, size - chars * 4 - 20_000))
        text = OURS.sub(b"", h.read()).decode("utf-8", "replace")
    return text[-chars:]


def results(f: Path) -> list[Path]:
    """Finished files, and those of a job cut off by its time limit. Links are left out: they could point anywhere."""
    found = []
    for name in ("out", "out.partial"):
        top = f / name
        for root, dirs, names in os.walk(top):
            dirs[:] = [d for d in dirs if not os.path.islink(os.path.join(root, d))]
            found += [Path(root) / n for n in names if os.path.isfile(os.path.join(root, n)) and not os.path.islink(os.path.join(root, n))]
    return sorted(found)
