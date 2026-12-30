"""python3 test_line.py: pretend GPU jobs (real processes) against colab-run's one GPU line. No Colab, no network, its own state folder."""
import json, os, signal, subprocess, sys, tempfile, time, unittest
HERE = os.path.dirname(os.path.abspath(__file__)); CR = os.environ.get("CR", f"{HERE}/colab-run")
JOB = '''#!/usr/bin/env python3
import importlib.machinery as m, importlib.util as u, json, os, signal, sys, time
sys.dont_write_bytecode = True
l = m.SourceFileLoader("cr", os.environ["CR"]); s = u.module_from_spec(u.spec_from_loader("cr", l)); l.exec_module(s)
s.__file__ = os.path.abspath(__file__)          # a re-run on the other account comes back to this pretend job
S = s.STATE; up = lambda: json.loads((S / "up.json").read_text())
s.live_sessions = lambda fresh=False: {n for n in up() if n.endswith("-1") == (s.ACCOUNT == "primary")}
s.primary_gpu_live_cached = lambda: "pool-l4-1" in up()
s.start_asker = lambda: None
s.refused_ago = lambda k: 1e9 if k == "t4-fallback" else 0
REAL = time.sleep; s.time.sleep = lambda x: REAL(min(x, float(os.environ.get("POLL", ".3"))))
def start_box(kind, chain=False):
    n = s.BOXES[kind]["name"]
    if s.job_priority() == "background" and kind not in ("cpu", "cpu2") and n not in up():
        with open(S / "bg_tried_start", "a") as f: f.write(f"{n}\\n")
        raise s.NextGpu
    while n not in up(): time.sleep(.1)
    return n
s.start_box = start_box
_, who, secs = sys.argv
cpu_box = os.environ.get("CPU_BOX")
if cpu_box:
    name = cpu_box
else:
    s.in_line("-", who)
    if os.environ.get("USE_ENSURE_BOX"):
        name = s.ensure_box("t4")
    elif s.ACCOUNT == "primary":
        while not s.gpu_up():
            s.maybe_t4_fallback() if "pool-t4" in up() else None
            time.sleep(1)
        name = "pool-l4-1"
    else: name = "pool-t4"
lane = s.take_lane(name, who)
kicked = False
if s.job_priority() == "background":
    def _on_kick(*_): raise s.Kicked
    signal.signal(signal.SIGUSR1, _on_kick)
try:
    with open(S / "ran", "a") as f: f.write(f"{who} {name} {time.time():.2f}\\n")
    REAL(float(secs))
    if os.environ.get("TWICE"):
        lane.close(); lane = s.take_lane(name, who)
        with open(S / "ran", "a") as f: f.write(f"{who}-again {name} {time.time():.2f}\\n")
    with open(S / "done", "a") as f: f.write(f"{who} {name} {time.time():.2f}\\n")
except s.Kicked:
    kicked = True
    with open(S / "kicked", "a") as f: f.write(f"{who} {name} {time.time():.2f}\\n")
finally:
    signal.signal(signal.SIGUSR1, signal.SIG_DFL)
    if not lane.closed: lane.close()
if kicked:
    os.execve(os.path.abspath(__file__), [os.path.abspath(__file__), *sys.argv[1:]], dict(os.environ))
'''


class Line(unittest.TestCase):
    def setUp(self):
        self.t = tempfile.TemporaryDirectory(); self.home = self.t.name
        self.S = f"{self.home}/.cache/colab-remote"; os.makedirs(self.S); os.makedirs(f"{self.home}/.config/colab-remote")
        open(f"{self.home}/.config/colab-remote/account", "w").write("primary")
        self.job = f"{self.home}/job.py"; open(self.job, "w").write(JOB); os.chmod(self.job, 0o755); self.up(); self.ps = []

    def tearDown(self):
        for p in self.ps: p.poll() is None and p.kill(); p.wait()
        self.t.cleanup()

    def env(self, **k):
        e = {x: v for x, v in os.environ.items() if not x.startswith(("COLAB", "COMPUTE"))}
        return {**e, "HOME": self.home, "CR": CR, "COLAB_NO_GPU_WAIT": "0", "COLAB_LANES": "1", "COLAB_ACCOUNTS": "primary,secondary", "COMPUTE_PROJECT_GROUPS": "ml-project=ml-", **k}

    def up(self, *names, age=0):
        for n in names: json.dump({"started": time.time() - age, "last_used": time.time()}, open(f"{self.S}/{n}.json", "w"))
        json.dump(names, open(f"{self.S}/up.new", "w")); os.replace(f"{self.S}/up.new", f"{self.S}/up.json")

    def ask(self, who, secs=.2, **k):
        p = subprocess.Popen([sys.executable, self.job, who, str(secs)], env=self.env(**k), stdout=subprocess.DEVNULL, stderr=open(f"{self.home}/err", "a"))
        self.ps.append(p); self.wait(lambda: who in self.line() or who in [w for w, _ in self.ran()]); return p

    def line(self):
        try: return [l.split()[3] for l in open(f"{self.S}/gpu.line")]
        except (OSError, IndexError): return []

    def ran(self):
        try: return [l.split()[:2] for l in open(f"{self.S}/ran")]
        except OSError: return []

    def wait(self, ok, secs=25):
        end = time.time() + secs
        while not ok():
            if time.time() > end: self.fail(f"waited too long; line {self.line()} ran {self.ran()}\n" + open(f"{self.home}/err").read()[-900:])
            time.sleep(.05)

    def test_order_kept_while_no_gpu(self):
        for i, poll in enumerate(("1", ".9", ".6", ".2")): self.ask(f"j{i}", POLL=poll)      # the earliest looks least often
        self.assertEqual(self.line(), ["j0", "j1", "j2", "j3"])
        self.up("pool-l4-1"); self.wait(lambda: len(self.ran()) == 4)
        self.assertEqual([w for w, _ in self.ran()], ["j0", "j1", "j2", "j3"])
        self.assertEqual(self.line(), [])

    def test_place_kept_from_t4_to_l4(self):
        self.up("pool-t4", age=999)
        self.ask("busy", 4); self.wait(lambda: self.ran() == [["busy", "pool-t4"]])
        self.ask("a"); self.ask("b"); self.wait(lambda: len(open(f"{self.S}/pool-t4.queue").readlines()) == 2)
        self.up("pool-t4", "pool-l4-1"); self.ask("late", POLL=".1")
        self.wait(lambda: len(self.ran()) == 4)
        self.assertEqual(self.ran()[1:], [["a", "pool-l4-1"], ["b", "pool-l4-1"], ["late", "pool-l4-1"]])

    def test_dead_job_leaves(self):
        self.ask("dead", POLL="1"); self.ask("next"); self.ps[0].kill(); self.ps[0].wait()
        t = time.time(); self.up("pool-l4-1"); self.wait(lambda: self.ran() == [["next", "pool-l4-1"]]); self.assertLess(time.time() - t, 4)

    def test_stuck_job_does_not_block(self):
        p = self.ask("stuck"); p.send_signal(signal.SIGSTOP); self.ask("next")
        self.up("pool-l4-1", age=999)          # not new: nobody waits for one that is not there
        self.wait(lambda: self.ran() == [["next", "pool-l4-1"]], 5); p.send_signal(signal.SIGCONT)
        self.wait(lambda: len(self.ran()) == 2)

    def test_stuck_job_costs_one_grace_on_a_new_gpu(self):
        src = open(CR).read().replace("LINE_GRACE = 30", "LINE_GRACE = 3"); f = f"{self.home}/cr"; open(f, "w").write(src)
        global_cr = globals(); old = global_cr["CR"]; global_cr["CR"] = f
        try:
            p = self.ask("stuck"); p.send_signal(signal.SIGSTOP); self.ask("next"); t = time.time(); self.up("pool-l4-1")
            self.wait(lambda: self.ran() == [["next", "pool-l4-1"]], 8); self.assertGreater(time.time() - t, 2.5); p.send_signal(signal.SIGCONT)
        finally: global_cr["CR"] = old

    def test_old_version_jobs_in_the_queue(self):
        old = subprocess.Popen(["sleep", "30"]); self.ps.append(old)
        self.up("pool-l4-1", age=999); open(f"{self.S}/pool-l4-1.queue", "w").write(f"{old.pid} {time.time() - 60:.3f}\n")
        self.ask("new"); time.sleep(1); self.assertEqual(self.ran(), [])
        old.kill(); old.wait(); self.wait(lambda: self.ran() == [["new", "pool-l4-1"]])

    def test_second_lane_goes_first_and_is_not_listed(self):
        self.up("pool-l4-1", age=999); self.ask("x", 1, TWICE="1"); self.wait(lambda: self.ran()); self.ask("y")
        self.wait(lambda: len(self.ran()) == 3)
        self.assertEqual(sorted(w for w, _ in self.ran()), ["x", "x-again", "y"]); self.assertEqual(self.line(), [])

    def test_line_command(self):
        self.up("pool-l4-1", age=999); self.ask("runs", 5); self.wait(lambda: self.ran()); self.ask("w1"); self.ask("w2")
        o = subprocess.run([sys.executable, CR, "line"], env=self.env(), capture_output=True, text=True); self.assertEqual(o.returncode, 0, o.stderr)
        self.assertIn("1 running", o.stdout); self.assertIn("2 waiting", o.stdout); self.assertLess(o.stdout.index("w1"), o.stdout.index("w2"))

    def done(self):
        try: return [l.split()[:2] for l in open(f"{self.S}/done")]
        except OSError: return []

    def kicked(self):
        try: return [l.split()[:2] for l in open(f"{self.S}/kicked")]
        except OSError: return []

    def test_priority_order(self):
        self.up("pool-l4-1", age=999)
        p = self.ask("busy", 5.0); self.wait(lambda: self.ran() == [["busy", "pool-l4-1"]])
        self.ask("bg1", .15, COLAB_PRIORITY="background", POLL=".1")
        self.ask("norm1", .15, COLAB_PRIORITY="normal", POLL=".1")
        self.ask("high1", .15, COLAB_PRIORITY="high", POLL=".1")
        self.wait(lambda: len(open(f"{self.S}/pool-l4-1.queue").readlines()) == 3)
        o = subprocess.run([sys.executable, CR, "line"], env=self.env(), capture_output=True, text=True)
        self.assertEqual(o.returncode, 0, o.stderr)
        self.assertLess(o.stdout.index("high1"), o.stdout.index("norm1"))
        self.assertLess(o.stdout.index("norm1"), o.stdout.index("bg1"))
        self.assertIn("HIGH", o.stdout); self.assertIn("BACKGROUND", o.stdout)
        # Verify .queue stays strictly 2 columns (pid asked) for the dashboard
        for l in open(f"{self.S}/pool-l4-1.queue"):
            parts = l.split()
            self.assertEqual(len(parts), 2)
            float(parts[1])
        p.kill(); p.wait()
        self.wait(lambda: len(self.ran()) == 4)
        self.assertEqual([w for w, _ in self.ran()], ["busy", "high1", "norm1", "bg1"])

    def test_half_cap_per_project_and_grouping(self):
        # 4 lanes -> cap is 2 per project while another project waits.
        # All ml-* folders share project 'ml-project'.
        self.up("pool-l4-1", age=999)
        self.ask("ml-a", 3.0, COLAB_LANES="4", POLL=".1")
        self.ask("ml-b", 3.0, COLAB_LANES="4", POLL=".1")
        self.ask("ml-c", 3.0, COLAB_LANES="4", POLL=".1")
        self.ask("ml-d", 3.0, COLAB_LANES="4", POLL=".1")
        # When nobody else is waiting, ML gets all 4 lanes
        self.wait(lambda: len(self.ran()) == 4)
        # Now queue 2 more ML jobs, then 2 other-app jobs while all 4 lanes are busy
        self.ask("ml-e", .3, COLAB_LANES="4", POLL=".1")
        self.ask("ml-f", .3, COLAB_LANES="4", POLL=".1")
        self.ask("other-1", .5, COLAB_LANES="4", POLL=".1")
        self.ask("other-2", .5, COLAB_LANES="4", POLL=".1")
        # Kill 2 running ML jobs so 2 lanes open while ML still holds 2 (>= cap 2)
        self.ps[0].kill(); self.ps[0].wait()
        self.ps[1].kill(); self.ps[1].wait()
        # Both other-app jobs must jump ahead of ml-e/f!
        self.wait(lambda: len(self.ran()) >= 6)
        next_two = {w for w, _ in self.ran()[4:6]}
        self.assertEqual(next_two, {"other-1", "other-2"})
        self.wait(lambda: len(self.ran()) == 8)

    def test_half_cap_on_cpu(self):
        # CPU box with 4 lanes: ML holds 2 + queues 2, my-app arrives and jumps ahead
        self.up("pool-cpu-1", age=999)
        def ask_cpu(who, secs):
            p = subprocess.Popen([sys.executable, self.job, who, str(secs)],
                                 env=self.env(CPU_BOX="pool-cpu-1", COLAB_LANES="4", POLL=".1"),
                                 stdout=subprocess.DEVNULL, stderr=open(f"{self.home}/err", "a"))
            self.ps.append(p); return p
        p0 = ask_cpu("ml-x:cpu-half", 3.0); p1 = ask_cpu("ml-a:cpu-half", 3.0)
        p2 = ask_cpu("ml-b:cpu-half", 3.0); p3 = ask_cpu("ml-c:cpu-half", 3.0)
        self.wait(lambda: len(self.ran()) == 4)
        ask_cpu("ml-d:cpu-half", .3)
        time.sleep(.2)
        ask_cpu("my-app", .3)
        self.wait(lambda: len(open(f"{self.S}/pool-cpu-1.queue").readlines()) == 2)
        p0.kill(); p0.wait()
        self.wait(lambda: len(self.ran()) >= 5)
        self.assertEqual(self.ran()[4][0], "my-app")

    def test_gpu_mem_sizing_and_no_starvation(self):
        # On pool-t4 (14 GB usable, 4 lanes): 3 ML jobs (1 GB each = 3 GB) running.
        # big-model needs 12 GB -> 3 + 12 = 15 > 14, must wait.
        # Another ML job (1 GB) arrives behind it -> must NOT jump ahead and starve big-model!
        # As soon as 1 ML finishes (used = 2 GB), big-model starts (2 + 12 = 14 <= 14).
        # While big-model + 2 ML run (14 GB), lane 4 stays blocked for ml-late until room opens.
        self.up("pool-t4", age=999)
        p1 = self.ask("ml-1", 2.0, COLAB_LANES="4", POLL=".1")
        p2 = self.ask("ml-2", 4.0, COLAB_LANES="4", POLL=".1")
        p3 = self.ask("ml-3", 4.0, COLAB_LANES="4", POLL=".1")
        self.wait(lambda: len(self.ran()) == 3)
        self.ask("big-model", 1.5, COLAB_LANES="4", COLAB_GPU_MEM="12", POLL=".1")
        time.sleep(.25)
        self.ask("ml-late", .2, COLAB_LANES="4", POLL=".1")
        time.sleep(.5)
        # Neither big-model (needs 12, only 11 free) nor ml-late (blocked to prevent starvation) started yet!
        self.assertEqual(len(self.ran()), 3)
        # End ml-1 -> 2 GB used, 12 GB free -> big-model starts right away!
        p1.kill(); p1.wait()
        self.wait(lambda: len(self.ran()) >= 4)
        self.assertEqual(self.ran()[3][0], "big-model")
        # While big-model (12) + ml-2 (1) + ml-3 (1) = 14 GB run, ml-late (1) still cannot crowd in!
        time.sleep(.5)
        self.assertEqual(len(self.ran()), 4)
        # End ml-2 -> 13 GB used -> ml-late (1 GB) now fits (13 + 1 = 14)!
        p2.kill(); p2.wait()
        self.wait(lambda: len(self.ran()) == 5)
        self.assertEqual(self.ran()[4][0], "ml-late")

    def test_background_waits_for_running_gpu_without_starting_one(self):
        # No GPU up -> background job waits in gpu.line, never tries to start a GPU; runs once L4 is up.
        p = self.ask("batch-bg", .2, USE_ENSURE_BOX="1", COLAB_PRIORITY="background", COLAB_GPU_MEM="12", COLAB_T4_FALLBACK="0", POLL=".1")
        time.sleep(.6)
        self.assertEqual(self.ran(), [])
        self.assertEqual(self.line(), ["batch-bg"])
        self.assertFalse(os.path.exists(f"{self.S}/bg_tried_start"))
        self.up("pool-l4-1", age=999)
        self.wait(lambda: self.ran() == [["batch-bg", "pool-l4-1"]])

    def test_kick_off_by_default(self):
        self.up("pool-l4-1", age=999)
        self.ask("bg-job", 1.5, COLAB_PRIORITY="background", POLL=".1")
        self.wait(lambda: self.ran() == [["bg-job", "pool-l4-1"]])
        self.ask("high-job", .2, COLAB_PRIORITY="high", COLAB_KICK_WAIT="0.1", POLL=".1")
        self.wait(lambda: len(self.done()) == 2)
        self.assertEqual(self.kicked(), [])
        self.assertEqual([w for w, _ in self.done()], ["bg-job", "high-job"])

    def test_kick_on_kicks_background_not_normal(self):
        # Toggle kicking ON via CLI
        r = subprocess.run([sys.executable, CR, "kick", "on"], env=self.env(), capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("ON", r.stdout)
        self.up("pool-l4-1", age=999)
        # 1. High kicks Background, runs first, Background re-enters and finishes after!
        self.ask("bg-long", 4.0, COLAB_PRIORITY="background", POLL=".1")
        self.wait(lambda: self.ran() == [["bg-long", "pool-l4-1"]])
        self.ask("high-urgent", .2, COLAB_PRIORITY="high", COLAB_KICK_WAIT="0.2", POLL=".1")
        self.wait(lambda: ["high-urgent", "pool-l4-1"] in self.done(), 8)
        self.assertEqual([w for w, _ in self.kicked()], ["bg-long"])
        # Confirm bg-long re-entered the queue and ran again after high-urgent
        self.wait(lambda: sum(1 for w, _ in self.ran() if w == "bg-long") == 2, 8)
        # Kill bg-long so test doesn't wait 4s
        self.ps[0].kill(); self.ps[0].wait()
        # 2. High NEVER kicks a Normal job even with kicking ON!
        self.ask("norm-job", 1.2, COLAB_PRIORITY="normal", POLL=".1")
        self.wait(lambda: any(w == "norm-job" for w, _ in self.ran()))
        self.ask("high-2", .1, COLAB_PRIORITY="high", COLAB_KICK_WAIT="0.1", POLL=".1")
        self.wait(lambda: ["high-2", "pool-l4-1"] in self.done(), 8)
        self.assertNotIn("norm-job", [w for w, _ in self.kicked()])
        self.assertLess(
            next(i for i, (w, _) in enumerate(self.done()) if w == "norm-job"),
            next(i for i, (w, _) in enumerate(self.done()) if w == "high-2"),
        )


if __name__ == "__main__":
    unittest.main(warnings="ignore")
