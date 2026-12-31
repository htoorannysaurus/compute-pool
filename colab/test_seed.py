import importlib.machinery, importlib.util, subprocess, sys, os, tempfile
from pathlib import Path
loader = importlib.machinery.SourceFileLoader("m", sys.argv[1]); spec = importlib.util.spec_from_loader("m", loader)
m = importlib.util.module_from_spec(spec); loader.exec_module(m)
td = Path(tempfile.mkdtemp()); m.STATE = td / "state"; m.STATE.mkdir()
L, R = td / "local", td / "remote"   # remote mirrors local paths under R
def sh(*a, cwd=None): subprocess.run(a, cwd=cwd, check=True, capture_output=True)
A = L / "repoA"; A.mkdir(parents=True); sh("git", "init", "-q", "-b", "main", cwd=A)
for i in range(30): (A / f"f{i}.txt").write_text(f"file {i}\n" * 200)
(A / "gone.txt").write_text("will be deleted in B\n")
sh("git", "add", "-A", cwd=A); sh("git", "-c", "user.email=a@b", "-c", "user.name=a", "commit", "-qm", "init", cwd=A)
B = L / "wtB"; sh("git", "worktree", "add", "-q", "-b", "feat", str(B), cwd=A)
sh("git", "rm", "-q", "gone.txt", cwd=B); (B / "f3.txt").write_text("changed in B\n"); (B / "new.txt").write_text("new in B\n")
def fix(a): return a.replace(str(L), str(R / "x" / L.relative_to("/")))
def fake_net(name, argv, **kw):
    if argv[0] == "ssh": return subprocess.run(["bash", "-c", fix(argv[-1])], capture_output=True, text=True)
    out, i = [], 0
    while i < len(argv):
        if argv[i] == "-e": i += 2; continue
        a = argv[i]; a = fix(a[len(name)+1:]) if a.startswith(name + ":") else a; out.append(a); i += 1
    return subprocess.run(out + ["--stats"], capture_output=True, text=True)
m.net = fake_net; m.ssh = lambda n, c, **kw: subprocess.run(["bash", "-c", fix(c)], capture_output=True, text=True)
logs = []; m.log = lambda s: logs.append(s)
m.git_sync("box", str(A), tree_hash="a"); m.git_sync("box", str(B), tree_hash="b")
rb = Path(fix(str(B)))
print("\n".join(logs))
want = sorted(p.relative_to(B).as_posix() for p in B.rglob("*") if p.is_file() and ".git" not in p.parts)
got = sorted(p.relative_to(rb).as_posix() for p in rb.rglob("*") if p.is_file() and ".git" not in p.parts)
assert want == got, (set(want) ^ set(got))
for f in want: assert (B / f).read_bytes() == (rb / f).read_bytes(), f
d = subprocess.run(["git", "-C", str(rb), "diff", "--name-status", "main"], capture_output=True, text=True).stdout
print("remote diff vs main:", d.split())
assert "gone.txt" in d and "f3.txt" in d
# second sync of B after another edit still works (keeps .git)
(B / "f4.txt").write_text("edit 2\n"); m.git_sync("box", str(B), tree_hash="b2"); assert (rb / "f4.txt").read_text() == "edit 2\n"
print("PASS"); subprocess.run(["rm", "-rf", str(td)])
