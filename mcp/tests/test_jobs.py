"""Rules and limits, with a stand-in for `compute`. Real systemd user units run the jobs, so this needs a Linux machine with systemd and bwrap."""

import os
import time
from pathlib import Path

import pytest

from compute_mcp import access, config, jobs, tokens

FAKE = """#!/bin/bash
echo "$@" > ../args
echo "compute: #7 placed on ${WHERE:-server} (2 threads)" >&2
while [ "$1" != -- ]; do shift; done; shift
trap 'echo cleaned > ../cleaned; exit 143' TERM
"$@" & wait $!
"""


@pytest.fixture(autouse=True)
def setup(tmp_path, monkeypatch):
    fake = tmp_path / "compute"
    fake.write_text(FAKE)
    fake.chmod(0o755)
    monkeypatch.setattr(config, "JOBS", tmp_path / "jobs")
    monkeypatch.setattr(config, "COMPUTE", str(fake))
    monkeypatch.setattr(config, "COLAB_RUN", Path(__file__).resolve().parents[2] / "colab/colab-run")


def go(**kw):
    d = dict(title="A test", script="print('hi')\nopen('r.txt','w').write('x')", language="python", files={}, results_from=[], gpu_gb=0, cpus=2,
             minutes=5, max_units=5.0, internet=False, private=False)
    return jobs.start(**{**d, **kw})


def ended(i, limit=20):
    end = time.time() + limit
    while jobs.state(i)["status"] in jobs.ACTIVE and time.time() < end:
        time.sleep(0.2)
    return jobs.describe(i)


def test_runs_and_brings_results():
    i = go(files={"d/a.txt": "1"}, script="import os\nprint(open(os.environ['IN']+'/d/a.txt').read())\nopen('r.txt','w').write('x')")
    assert ended(i)["status"] == "done"
    assert "1" in jobs.log_tail(i, 100) and "placed on" not in jobs.log_tail(i, 1000)
    assert [p.name for p in jobs.results(jobs.folder(i))] == ["r.txt"]
    j = go(results_from=[i], script=f"import os\nprint(open(os.environ['IN']+'/{i}/r.txt').read())")
    assert ended(j)["status"] == "done"


def test_script_is_locked_in():
    i = go(script=f"import os,socket\nassert not os.path.exists({str(Path.home())!r} + '/.ssh')\ntry: socket.create_connection(('127.0.0.1',22),1)\nexcept OSError: pass\nelse: raise SystemExit('network')")
    assert ended(i)["status"] == "done", jobs.log_tail(i, 500)


def test_stop_lets_compute_clean_up():
    i = go(script="import time\ntime.sleep(60)")
    time.sleep(2.5)
    assert jobs.stop(i)["why"] == "stopped"
    assert (jobs.folder(i) / "cleaned").exists()


def test_failure_is_reported():
    d = ended(go(script="raise SystemExit(3)"))
    assert (d["status"], d["exit_code"]) == ("failed", 3)


@pytest.mark.parametrize("bad", [
    dict(script=" "), dict(private=True, gpu_gb=2), dict(private=True, internet=True), dict(files={"../x": "a"}), dict(files={"/etc/x": "a"}),
    dict(files={"a": "ghp_" + "a" * 30}), dict(files={"a": "b" * 1_000_001}), dict(results_from=["../../etc"]), dict(results_from=["0101-abcdef"]),
])
def test_refused(bad):
    with pytest.raises(jobs.JobError):
        go(**bad)


def test_private_never_reaches_colab():
    i = go(private=True, title="My secret words")
    ended(i)
    args = (jobs.folder(i) / "args").read_text()
    assert "--privacy local-only" in args and "secret words" not in args
    assert "secret words" not in (config.JOBS / "jobs.jsonl").read_text()
    with pytest.raises(jobs.JobError):
        go(results_from=[i])


def test_day_limit():
    config.JOBS.mkdir()
    (config.JOBS / "jobs.jsonl").write_text('{"at": %f, "units": 19.0}\n' % time.time())
    with pytest.raises(jobs.JobError, match="a day"):
        go(gpu_gb=4)


def test_every_machine_has_a_price():
    r = jobs.rates()
    assert r["pool-l4-1"] == 2.73 and r["pool-t4"] == 2.17 and len(r) >= 14


def test_results_never_follow_links():
    i = go(script="import os\nos.symlink('/etc/passwd','p.txt'); os.symlink('/etc','d'); open('ok.txt','w').write('')")
    ended(i)
    assert [p.name for p in jobs.results(jobs.folder(i))] == ["ok.txt"]


def test_sign_in(monkeypatch):
    monkeypatch.setattr(config, "MCP_TOKEN", "k" * 64)
    t = tokens.issue_access_token("c")
    assert tokens.validate_access_token(t) and not tokens.validate_access_token(t[:-3] + "abc") and not tokens.validate_access_token("k" * 64)
    assert access.redirect_allowed("https://claude.ai/api/mcp/auth_callback") and not access.redirect_allowed("https://evil.example/cb")
    with pytest.raises(access.AccessDenied):
        access.verify_access("x")
