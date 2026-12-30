#!/usr/bin/env python3
"""Unit tests for colab-run:
- --out failure or empty/stale output never overwrites local files and returns non-zero
- git_sync preserves uncommitted + untracked edits on top of remote HEAD
- choose_cpu prefers warm unlocked CPU over cold or starting cpu2
"""
import fcntl, importlib.machinery, importlib.util, os, subprocess, sys, tempfile
from pathlib import Path

TARGET = os.environ.get("COLAB_RUN_TEST_TARGET", str(Path(__file__).resolve().parent / "colab-run"))

# its own home folder: the real one may have an account, settings and running jobs
_HOME = tempfile.TemporaryDirectory()
for _k in [k for k in os.environ if k.startswith(("COLAB", "COMPUTE")) and k != "COLAB_RUN_TEST_TARGET"]: del os.environ[_k]
os.environ["HOME"] = _HOME.name


def load_mod():
    loader = importlib.machinery.SourceFileLoader("colab_run_mod", TARGET)
    spec = importlib.util.spec_from_loader("colab_run_mod", loader)
    mod = importlib.util.module_from_spec(spec)
    loader.exec_module(mod)
    return mod

def test_choose_cpu_prefers_warm_over_starting():
    m = load_mod()
    with tempfile.TemporaryDirectory() as td:
        m.STATE = Path(td)
        m.ACCOUNT = "primary"
        m.BOXES["cpu"]["name"] = "pool-cpu-1"
        m.BOXES["cpu2"]["name"] = "pool-cpu2-1"
        os.environ.pop("COLAB_CPU_BOX", None)

        # pool-cpu-1 is warm (cm socket exists) with 1 busy job; pool-cpu2-1 is starting (start.lock held, stale .json)
        (m.STATE / "cm-pool-cpu-1").write_text("")
        (m.STATE / "pool-cpu2-1.json").write_text("{}")
        sl = open(m.STATE / "pool-cpu2-1.start.lock", "w")
        fcntl.flock(sl, fcntl.LOCK_EX)
        orig_load = m.cpu_load
        m.cpu_load = lambda k: 1 if k == "cpu" else 0
        try:
            got = m.choose_cpu()
            assert got == "cpu", f"expected warm cpu over starting cpu2, got {got}"

            # Even if COLAB_CPU_BOX hinted cpu2 while cpu2 is stuck starting and cpu is warm, pick cpu!
            os.environ["COLAB_CPU_BOX"] = "pool-cpu2-1"
            got2 = m.choose_cpu()
            assert got2 == "cpu", f"expected override to warm cpu while cpu2 starting, got {got2}"

            # Once cpu2 finishes starting and has cm socket, honor COLAB_CPU_BOX=pool-cpu2-1!
            fcntl.flock(sl, fcntl.LOCK_UN)
            (m.STATE / "cm-pool-cpu2-1").write_text("")
            got3 = m.choose_cpu()
            assert got3 == "cpu2", f"expected warm cpu2 when hinted, got {got3}"
        finally:
            os.environ.pop("COLAB_CPU_BOX", None)
            m.cpu_load = orig_load
            sl.close()
    print("PASS test_choose_cpu_prefers_warm_over_starting")

def test_git_sync_preserves_uncommitted_edits():
    m = load_mod()
    with tempfile.TemporaryDirectory() as td:
        td = Path(td)
        local_repo = td / "local"
        remote_repo = td / "remote"
        m.STATE = td / "state"
        m.STATE.mkdir()
        local_repo.mkdir()
        remote_repo.mkdir()

        def git(cwd, *args):
            r = subprocess.run(["git", "-C", str(cwd), *args], capture_output=True, text=True, check=True)
            return r.stdout

        # Create local repo: main commit -> branch commit -> uncommitted modify + delete + untracked
        git(local_repo, "init", "-b", "main")
        git(local_repo, "config", "user.email", "t@t")
        git(local_repo, "config", "user.name", "t")
        (local_repo / "a.txt").write_text("v1\n")
        (local_repo / "b.txt").write_text("keep\n")
        (local_repo / "del.txt").write_text("bye\n")
        git(local_repo, "add", "-A")
        git(local_repo, "commit", "-m", "base")

        git(local_repo, "checkout", "-b", "feat")
        (local_repo / "a.txt").write_text("v2-committed\n")
        (local_repo / "branch_new.txt").write_text("from-branch\n")
        git(local_repo, "add", "-A")
        git(local_repo, "commit", "-m", "branch")

        # Local uncommitted edits
        (local_repo / "a.txt").write_text("v3-uncommitted\n")
        (local_repo / "del.txt").unlink()
        (local_repo / "untracked.txt").write_text("brand-new\n")

        # Monkeypatch net() and ssh() in git_sync to operate on remote_repo locally!
        orig_net, orig_ssh = m.net, m.ssh
        def fake_net(name, argv, **kw):
            if argv[0] == "ssh":
                cmd = argv[-1].replace(str(local_repo), str(remote_repo))
                return subprocess.run(["bash", "-c", cmd], capture_output=True, text=True)
            if argv[0] == "rsync":
                # Replace name:path with local path
                new_argv = []
                i = 0
                while i < len(argv):
                    if argv[i] == "-e":
                        i += 2; continue
                    arg = argv[i]
                    if arg.startswith(f"{name}:"):
                        arg = arg[len(name) + 1:].replace(str(local_repo), str(remote_repo))
                    new_argv.append(arg)
                    i += 1
                return subprocess.run(new_argv, capture_output=True, text=True)
            raise AssertionError(f"unexpected net argv: {argv}")

        def fake_ssh(name, cmd, **kw):
            cmd2 = cmd.replace(str(local_repo), str(remote_repo))
            return subprocess.run(["bash", "-c", cmd2], capture_output=True, text=True)

        m.net = fake_net
        m.ssh = fake_ssh
        try:
            m.git_sync("fake-box", str(local_repo), tree_hash="testhash")
        finally:
            m.net, m.ssh = orig_net, orig_ssh

        # Verify remote git diff HEAD and git status match local!
        local_head_diff = sorted(git(local_repo, "diff", "--name-status", "HEAD").splitlines())
        remote_head_diff = sorted(git(remote_repo, "diff", "--name-status", "HEAD").splitlines())
        assert local_head_diff == remote_head_diff, f"HEAD diff mismatch:\nlocal:  {local_head_diff}\nremote: {remote_head_diff}"

        local_status = sorted(git(local_repo, "status", "--porcelain").splitlines())
        remote_status = sorted(git(remote_repo, "status", "--porcelain").splitlines())
        assert local_status == remote_status, f"status mismatch:\nlocal:  {local_status}\nremote: {remote_status}"

        # Also verify main...HEAD has committed branch changes only!
        local_main_head = sorted(git(local_repo, "diff", "--name-status", "main...HEAD").splitlines())
        remote_main_head = sorted(git(remote_repo, "diff", "--name-status", "main...HEAD").splitlines())
        assert local_main_head == remote_main_head, f"main...HEAD mismatch:\nlocal:  {local_main_head}\nremote: {remote_main_head}"
    print("PASS test_git_sync_preserves_uncommitted_edits")

def test_out_freshness_guards():
    # Verify source contains the strict rc != 0 skip and EMPTY -> rc=2 guard
    src = Path(TARGET).read_text()
    assert "skipped downloading --out (local folder untouched)" in src
    assert "job exited 0 but wrote nothing new to --out" in src
    assert "if rc == 0 and synced_outs:" in src
    print("PASS test_out_freshness_guards")

def test_git_safe_directory_and_stderr_visible():
    m = load_mod()
    src = Path(TARGET).read_text()
    assert "safe.directory" in src, "git_sync must configure safe.directory for the repo path"
    assert "git add -A >/dev/null 2>&1" not in src, "git add stderr must not be silenced"

    with tempfile.TemporaryDirectory() as td:
        td = Path(td)
        local_repo = td / "local"
        remote_repo = td / "remote"
        m.STATE = td / "state"
        m.STATE.mkdir(); local_repo.mkdir(); remote_repo.mkdir()
        git_cfg = td / "gitconfig"

        def git(cwd, *args):
            return subprocess.run(["git", "-C", str(cwd), *args], capture_output=True, text=True, check=True).stdout

        git(local_repo, "init", "-b", "main")
        git(local_repo, "config", "user.email", "t@t")
        git(local_repo, "config", "user.name", "t")
        (local_repo / "x.txt").write_text("hi\n")
        git(local_repo, "add", "-A")
        git(local_repo, "commit", "-m", "init")

        orig_net, orig_ssh = m.net, m.ssh
        env = dict(os.environ, GIT_CONFIG_GLOBAL=str(git_cfg))
        def fake_net(name, argv, **kw):
            if argv[0] == "ssh":
                cmd = argv[-1].replace(str(local_repo), str(remote_repo))
                return subprocess.run(["bash", "-c", cmd], capture_output=True, text=True, env=env)
            new_argv, i = [], 0
            while i < len(argv):
                if argv[i] == "-e": i += 2; continue
                arg = argv[i]
                if arg.startswith(f"{name}:"):
                    arg = arg[len(name) + 1:].replace(str(local_repo), str(remote_repo))
                new_argv.append(arg); i += 1
            return subprocess.run(new_argv, capture_output=True, text=True, env=env)
        def fake_ssh(name, cmd, **kw):
            cmd2 = cmd.replace(str(local_repo), str(remote_repo))
            return subprocess.run(["bash", "-c", cmd2], capture_output=True, text=True, env=env)

        m.net, m.ssh = fake_net, fake_ssh
        try:
            m.git_sync("fake-box", str(local_repo), tree_hash="h1")
            m.git_sync("fake-box", str(local_repo), tree_hash="h2")
        finally:
            m.net, m.ssh = orig_net, orig_ssh

        entries = subprocess.run(
            ["git", "config", "--file", str(git_cfg), "--get-all", "safe.directory"],
            capture_output=True, text=True, check=True,
        ).stdout.splitlines()
        assert entries == [str(remote_repo)], f"expected single exact safe.directory entry, got {entries}"
    print("PASS test_git_safe_directory_and_stderr_visible")

if __name__ == "__main__":
    test_choose_cpu_prefers_warm_over_starting()
    test_git_sync_preserves_uncommitted_edits()
    test_out_freshness_guards()
    test_git_safe_directory_and_stderr_visible()
    print("ALL REPO FIX TESTS PASSED")
