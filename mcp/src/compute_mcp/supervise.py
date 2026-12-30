"""Runs one job from start to finish, in its own systemd unit so a restart of the connector does not touch it.

It starts `compute run`, watches the time and the units, and stops the job at its limits. Units are counted as the
whole price of the Colab machine for as long as the script runs there, also when other jobs share it, so the
count is never too low while it runs. State goes to state.json; everything printed goes to log.txt.
"""

import json
import os
import re
import signal
import subprocess
import sys
import time

from . import config, jobs

PLACED = re.compile(rb"^compute: #(\d+) placed on (\S+)", re.M)
RUNNING = re.compile(rb"^\[colab-run\] running on (\S+?):", re.M)
STOP_WAIT = 60


def main() -> None:
    job_id = sys.argv[1]
    folder = jobs.folder(job_id)
    job = jobs.read(folder / "job.json")
    rates = jobs.rates()
    state = dict(status="waiting", at=time.time())
    stopped: list[str] = []
    signal.signal(signal.SIGTERM, lambda *_: stopped.append("stopped"))

    def save(**kw) -> None:
        state.update(kw)
        jobs.write(folder / "state.json", state)

    save()
    log = open(folder / "log.txt", "ab")
    env = dict(os.environ, COLAB_GPU_KEEP_MIN="5")  # a GPU machine this job turns on goes off again soon after
    proc = subprocess.Popen(jobs.command(job, folder), cwd=folder / "in", stdin=subprocess.DEVNULL, stdout=log, stderr=log, env=env)
    began = None
    asked_to_stop = None
    while proc.poll() is None:
        time.sleep(1)
        now = time.time()
        if asked_to_stop:
            if now - asked_to_stop > STOP_WAIT:
                proc.kill()
            continue
        head = jobs.log_parts(folder)
        placed, running = PLACED.findall(head), RUNNING.findall(head)
        if placed and state.get("compute_id") != int(placed[-1][0]):
            save(compute_id=int(placed[-1][0]), machine=placed[-1][1].decode(), status="starting")
            began = None
        if placed and began is None:
            cloud = state["machine"].startswith("pool-")
            if not cloud or running:
                began = now
                if cloud:
                    state["machine"] = running[-1].decode()
                state["rate"] = rates.get(state["machine"], max(rates.values())) if cloud else 0.0
                save(status="running", started=now)
        why = stopped[0] if stopped else None
        if began:
            units = state["rate"] * (now - began) / 3600
            if units >= job["max_units"]:
                why = why or "unit limit"
        elif now - state["at"] > config.MAX_WAIT_MINUTES * 60:
            why = why or "no machine in time"
        if os.path.getsize(folder / "log.txt") > config.MAX_LOG_BYTES:
            why = why or "printed too much"
        if why:
            state["why"] = why
            save(status="stopping")
            asked_to_stop = now
            proc.send_signal(signal.SIGTERM)
    log.close()
    rc = proc.returncode
    end = time.time()
    if state.get("why"):
        status = "stopped"
    elif rc == 124:
        status, state["why"] = "stopped", "time limit"
    else:
        status = "done" if rc == 0 else "failed"
    units = state.get("rate", 0) * (end - began) / 3600 if began else 0
    save(status=status, rc=rc, ended=end, units=round(units, 3))
    jobs.record(job, state)


if __name__ == "__main__":
    main()
