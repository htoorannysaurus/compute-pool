"""Runs one job's script, with only that job's folder in reach. Copied into each job; plain Python 3, no imports from here.

Home server and PC in Linux: bubblewrap. MacBook: sandbox-exec. Neither gets the network, so a script can't reach your
files or the services in your network. Colab is Google's machine and has the internet, so the script runs there as it is.
A machine that can't lock the script in returns 97, and the scheduler sends the job elsewhere.
"""

import json
import os
import platform
import resource
import shutil
import sys

HERE = os.path.dirname(os.path.realpath(__file__))
OUT = os.path.join(os.path.dirname(HERE), "out")
NOT_TAKEN = 97


def main():
    spec = json.load(open(os.path.join(HERE, "spec.json")))
    files = os.path.join(HERE, "files")
    os.makedirs(OUT, exist_ok=True)
    threads = os.environ.get("OFFLOAD_THREADS") or os.environ.get("OMP_NUM_THREADS") or str(os.cpu_count() or 1)
    keep = {"IN": files, "OUT": OUT, "OFFLOAD_THREADS": threads, "OMP_NUM_THREADS": threads, "PYTHONUNBUFFERED": "1", "LANG": "C.UTF-8", "MPLBACKEND": "Agg"}
    script = os.path.join(HERE, spec["script"])
    python = sys.executable

    if os.path.isdir("/content") and os.geteuid() == 0:  # Colab
        os.chdir(OUT)
        env = dict(os.environ, **keep)
        cmd = [python, script] if spec["language"] == "python" else ["bash", script]
        os.execvpe(cmd[0], cmd, env)
    if spec.get("internet"):
        sys.exit("This job asked for the internet, which only Colab gives it.")

    lib = os.path.expanduser("~/offload-env")
    if not os.path.isdir(lib) and "/offload-root" in HERE:
        lib = os.path.join(HERE.split("/offload-root")[0], "offload-env")
    env_python = os.path.join(lib, "py/bin/python3")
    if os.path.exists(env_python):
        python = env_python
    reads = [lib, os.path.dirname(os.path.dirname(os.path.realpath(python)))]
    hop = python  # each link on the way to the real Python has to be reachable too
    while os.path.islink(hop):
        hop = os.path.join(os.path.dirname(hop), os.readlink(hop))
        reads.append(os.path.dirname(os.path.dirname(hop)))
    cmd = [python, script] if spec["language"] == "python" else ["bash", script]
    resource.setrlimit(resource.RLIMIT_FSIZE, (5 << 30, 5 << 30))
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))

    if platform.system() == "Darwin":
        # The scheduler sets TMPDIR nowhere special, so give the script a folder of its own.
        import tempfile
        tmp = os.path.realpath(tempfile.mkdtemp(prefix="compute-job-"))
        q = json.dumps
        profile = "(version 1)(allow default)(deny network*)(deny mach-lookup)(deny appleevent-send)" \
            '(deny file-read-data (subpath "/Users") (subpath "/Volumes") (subpath "/private/var/folders"))' \
            f"(allow file-read-data {' '.join(f'(subpath {q(os.path.realpath(p))})' for p in [HERE, OUT, tmp, *reads])})" \
            f'(deny file-write*)(allow file-write* (subpath {q(OUT)}) (subpath {q(tmp)}) (literal "/dev/null") (literal "/dev/dtracehelper"))'
        env = dict(keep, HOME=tmp, TMPDIR=tmp, PATH=f"{os.path.dirname(python)}:/opt/homebrew/bin:/usr/bin:/bin")
        os.chdir(OUT)
        os.execve("/usr/bin/sandbox-exec", ["sandbox-exec", "-p", profile, *cmd], env)

    bwrap = shutil.which("bwrap")
    if not bwrap:
        print("This machine can't lock the script in; trying another.", file=sys.stderr)
        sys.exit(NOT_TAKEN)
    argv = [bwrap, "--unshare-all", "--die-with-parent", "--new-session", "--clearenv", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"]
    for d in ("/usr", "/bin", "/lib", "/lib64", "/sbin"):
        if os.path.islink(d):
            argv += ["--symlink", os.readlink(d), d]
        elif os.path.isdir(d):
            argv += ["--ro-bind", d, d]
    for f in ("/etc/ld.so.cache", "/etc/alternatives", "/etc/fonts", "/etc/localtime"):
        argv += ["--ro-bind-try", f, f]
    for d in reads:
        if os.path.isdir(d) and not d.startswith("/usr"):
            argv += ["--ro-bind", d, d]
    argv += ["--ro-bind", HERE, HERE, "--bind", OUT, OUT, "--chdir", OUT]
    env = dict(keep, HOME="/tmp", PATH=f"{os.path.dirname(python)}:/usr/local/bin:/usr/bin:/bin")
    for k, v in env.items():
        argv += ["--setenv", k, v]
    os.execv(bwrap, [*argv, "--", *cmd])


if __name__ == "__main__":
    main()
