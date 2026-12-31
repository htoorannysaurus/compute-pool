package compute

import (
	"compute-pool/internal/poolconf"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startTestDaemon(t *testing.T) (*Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "computed.sqlite")
	sockPath := filepath.Join(dir, "computed.sock")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	d, err := NewDaemon(store, sockPath)
	if err != nil {
		store.Close()
		t.Fatalf("NewDaemon: %v", err)
	}
	if err := d.Start(); err != nil {
		store.Close()
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		d.Stop()
		store.Close()
	})
	return d, sockPath
}

func TestDeadClientSocketEOFReleasesLease(t *testing.T) {
	_, sock := startTestDaemon(t)

	// Acquire the single Mac lease (max_slots=1).
	l1, err := AcquireLease(sock, Request{
		Project: "my-app", Caller: "xcode-build", Priority: PrioNormal,
		CPUs: 8, Needs: []string{"macos"}, Privacy: "local-only",
	}, nil)
	if err != nil {
		t.Fatalf("AcquireLease 1: %v", err)
	}
	if l1.Assign.Node != "mac" {
		t.Fatalf("expected mac, got %s", l1.Assign.Node)
	}
	if err := l1.MarkRunning(); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}

	// Second Mac job should queue while l1 holds the single Mac lease.
	assigned2 := make(chan *Lease, 1)
	go func() {
		l2, err := AcquireLease(sock, Request{
			Project: "audio", Caller: "whisper", Priority: PrioNormal,
			CPUs: 4, NodeHint: "mac", Privacy: "local-only",
		}, nil)
		if err == nil {
			assigned2 <- l2
		}
	}()

	time.Sleep(80 * time.Millisecond)
	snap, err := Do(sock, Request{Op: "status"}, 2*time.Second)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(snap.Running) != 1 || len(snap.Queued) != 1 {
		t.Fatalf("expected 1 running + 1 queued, got %d running, %d queued", len(snap.Running), len(snap.Queued))
	}

	// Simulate client crash by closing socket WITHOUT sending finish!
	l1.Close()

	select {
	case l2 := <-assigned2:
		if l2.Assign.Node != "mac" {
			t.Fatalf("expected l2 on mac, got %s", l2.Assign.Node)
		}
		_, _ = l2.Finish(0, 120, 0, 0)
	case <-time.After(2 * time.Second):
		t.Fatalf("second Mac job did not wake after dead client socket EOF")
	}

	hist, err := Do(sock, Request{Op: "history", Limit: 10}, 2*time.Second)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	foundLost := false
	for _, j := range hist.Recent {
		if j.ID == l1.Assign.JobID && j.Status == JobLost {
			foundLost = true
		}
	}
	if !foundLost {
		t.Fatalf("expected job #%d to be marked lost in SQLite, got %+v", l1.Assign.JobID, hist.Recent)
	}
}

func TestPriorityOrderAndColabThreadCap(t *testing.T) {
	_, sock := startTestDaemon(t)

	// Fill Mac (1 slot) so two waiters line up: normal first, high second.
	holder, err := AcquireLease(sock, Request{
		Project: "p1", Caller: "hold", NodeHint: "mac", CPUs: 4, Privacy: "local-only",
	}, nil)
	if err != nil {
		t.Fatalf("holder: %v", err)
	}

	orderCh := make(chan string, 2)
	go func() {
		l, err := AcquireLease(sock, Request{
			Project: "p1", Caller: "normal-job", NodeHint: "mac", Priority: PrioNormal, Privacy: "local-only",
		}, nil)
		if err == nil {
			orderCh <- "normal"
			_, _ = l.Finish(0, 0, 0, 0)
		}
	}()
	time.Sleep(40 * time.Millisecond)
	go func() {
		l, err := AcquireLease(sock, Request{
			Project: "p1", Caller: "high-job", NodeHint: "mac", Priority: PrioHigh, Privacy: "local-only",
		}, nil)
		if err == nil {
			orderCh <- "high"
			_, _ = l.Finish(0, 0, 0, 0)
		}
	}()
	time.Sleep(40 * time.Millisecond)
	_, _ = holder.Finish(0, 0, 0, 0)

	first := <-orderCh
	second := <-orderCh
	if first != "high" || second != "normal" {
		t.Fatalf("expected high before normal, got %s then %s", first, second)
	}

	// Colab CPU lane must cap threads at 4 even if caller asks for 8.
	cl, err := AcquireLease(sock, Request{
		Project: "web-app", Caller: "check", NodeHint: "colab-cpu", CPUs: 8, Privacy: "cloud-ok",
	}, nil)
	if err != nil {
		t.Fatalf("colab-cpu: %v", err)
	}
	if cl.Assign.CPUs != 4 || cl.Assign.Env["OMP_NUM_THREADS"] != "4" || cl.Assign.Env["VITEST_MAX_WORKERS"] != "4" {
		t.Fatalf("expected thread cap 4, got cpus=%d env=%+v", cl.Assign.CPUs, cl.Assign.Env)
	}
	_, _ = cl.Finish(0, 0, 0, 0)
}

func TestVRAMBustLearnsFloorAndLiveFreeGate(t *testing.T) {
	d, sock := startTestDaemon(t)

	// Run 1: asks for 1 GB VRAM, actually peaks at 12 GB (12288 MB).
	l1, err := AcquireLease(sock, Request{
		Project: "ml-project", Caller: "embed-gpu", Key: "ml-project:embed-gpu",
		VRAMGB: 1, Needs: []string{"gpu"}, Privacy: "cloud-ok",
	}, nil)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if l1.Assign.Node != "pool-l4-1" {
		t.Fatalf("expected pool-l4-1, got %s", l1.Assign.Node)
	}
	done, err := l1.Finish(0, 0, 12288, 0.2)
	if err != nil {
		t.Fatalf("finish 1: %v", err)
	}
	if !strings.Contains(done.VRAMWarning, "VRAM bust") {
		t.Fatalf("expected VRAM bust warning, got %q", done.VRAMWarning)
	}

	// Run 2: asks for 1 GB again -> computed automatically bumps to learned floor (13.5 GB with 10% headroom).
	l2, err := AcquireLease(sock, Request{
		Project: "ml-project", Caller: "embed-gpu", Key: "ml-project:embed-gpu",
		VRAMGB: 1, Needs: []string{"gpu"}, Privacy: "cloud-ok",
	}, nil)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if l2.Queued.LearnedFloorGB < 13.0 || l2.Assign.VRAMGB < 13.0 {
		t.Fatalf("expected learned floor >= 13 GB, got queued=%+v assign=%+v", l2.Queued, l2.Assign)
	}

	// Live nvidia-smi free VRAM gate: report only 4 GB free on L4 -> a 6 GB job that may spill goes to the PC.
	free4 := 4.0
	d.UpdateNodeTelemetry("pool-l4-1", func(n *NodeLive) { n.VRAMGBFree = &free4 })
	l3, err := AcquireLease(sock, Request{
		Project: "ml-project", Caller: "render", Key: "ml-project:render",
		VRAMGB: 6, Needs: []string{"gpu"}, Privacy: "cloud-ok", AllowSpill: true,
	}, nil)
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if l3.Assign.Node != "pc" {
		t.Fatalf("expected live VRAM gate to route to pc, got %s", l3.Assign.Node)
	}
	_, _ = l2.Finish(0, 0, 0, 0)
	_, _ = l3.Finish(0, 0, 0, 0)
}

func TestColabGPU503SpilloverToPCAndMac(t *testing.T) {
	d, sock := startTestDaemon(t)

	// Put the Colab GPU into 503 cooldown.
	d.Record503("pool-l4-1", 30*time.Minute)

	// Eligible GPU check (non-CUDA) should spill to Windows PC first.
	r1, err := Do(sock, Request{
		Op: "submit", Project: "ml-project", Caller: "webgl-check",
		VRAMGB: 2, Needs: []string{"gpu"}, Privacy: "cloud-ok", AllowSpill: true, DryRun: true,
	}, 2*time.Second)
	if err != nil || r1.Node != "pc" {
		t.Fatalf("expected spill to pc, got node=%q err=%v", r1.Node, err)
	}

	// A game starts on the PC -> PC drains -> must spill to MacBook Pro!
	_ = d.SetNodeState("pc", NodeDraining, "gaming", false)
	r2, err := Do(sock, Request{
		Op: "submit", Project: "ml-project", Caller: "webgl-check",
		VRAMGB: 2, Needs: []string{"gpu"}, Privacy: "cloud-ok", AllowSpill: true, DryRun: true,
	}, 2*time.Second)
	if err != nil || r2.Node != "mac" {
		t.Fatalf("expected spill to mac during a game, got node=%q err=%v", r2.Node, err)
	}

	// CUDA-only job must NOT spill to AMD PC or Apple Mac!
	r3, err := Do(sock, Request{
		Op: "submit", Project: "ml-project", Caller: "cuda-train",
		VRAMGB: 4, Needs: []string{"gpu", "cuda"}, Privacy: "cloud-ok", AllowSpill: true, DryRun: true,
	}, 2*time.Second)
	if err != nil || r3.Node != "" {
		t.Fatalf("expected CUDA job to stay queued on 503, got node=%q", r3.Node)
	}
}

func TestRepoConfigAndPrivacyBoundary(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".compute.json"), []byte(`{"project":"ml-project","privacy":"cloud-ok","default_vram_gb":2}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "apps", "web")
	_ = os.MkdirAll(sub, 0o755)
	cfg := LoadRepoConfig(sub)
	if cfg.Project != "ml-project" || cfg.Privacy != "cloud-ok" || cfg.DefaultVRAMGB != 2 {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	// Hardcoded privacy denylist ALWAYS beats cloud-ok!
	priv, _ := ResolvePrivacy("/srv/dev/private/notes", []string{"pnpm", "test"}, "cloud-ok", cfg)
	if priv != "local-only" {
		t.Fatalf("a private folder must stay local-only, got %s", priv)
	}
	priv2, _ := ResolvePrivacy(sub, []string{"cat", ".env.local"}, "cloud-ok", cfg)
	if priv2 != "local-only" {
		t.Fatalf(".env reference must stay local-only, got %s", priv2)
	}
}

func TestColabCPURepoArgsKeepOutAndProject(t *testing.T) {
	args := buildColabCPUArgs(true, RunOpts{
		Cwd:        "/srv/dev/projects/web-app",
		Project:    "web-app",
		Priority:   "normal",
		OutDirs:    []string{"apps/web/dist"},
		TimeoutMin: 20,
	}, "pnpm build")
	if len(args) == 0 || args[0] != "repo" {
		t.Fatalf("expected colab-run repo subcommand even with --out, got %v", args)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"--project web-app", "--out apps/web/dist", "--timeout 20", "-- pnpm build"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in args: %v", want, args)
		}
	}
}

func TestColabCPUPrefersWarmOverCold(t *testing.T) {
	d, sock := startTestDaemon(t)
	d.UpdateNodeTelemetry("pool-cpu-1", func(n *NodeLive) { n.Warm = true })
	d.UpdateNodeTelemetry("pool-cpu2-1", func(n *NodeLive) { n.Warm = false })

	// First job takes 1 slot on warm pool-cpu-1.
	l1, err := AcquireLease(sock, Request{
		Project: "web-app", Caller: "build", NodeHint: "colab-cpu", CPUs: 4, Privacy: "cloud-ok",
	}, nil)
	if err != nil || l1.Assign.Node != "pool-cpu-1" {
		t.Fatalf("job 1: node=%q err=%v", l1.Assign.Node, err)
	}
	// Second job should ALSO pick warm pool-cpu-1 (1/6 busy) instead of cold-starting pool-cpu2-1!
	l2, err := AcquireLease(sock, Request{
		Project: "web-app", Caller: "test", NodeHint: "colab-cpu", CPUs: 4, Privacy: "cloud-ok",
	}, nil)
	if err != nil || l2.Assign.Node != "pool-cpu-1" {
		t.Fatalf("job 2 should reuse warm pool-cpu-1, got node=%q err=%v", l2.Assign.Node, err)
	}
	_, _ = l1.Finish(0, 0, 0, 0)
	_, _ = l2.Finish(0, 0, 0, 0)
}

func TestServerBatchGuard(t *testing.T) {
	cfg := RepoConfig{Project: "ml-project", Privacy: "cloud-ok", Root: "/srv/dev/worktrees/ml-test"}

	// Self-contained python3 script inside a cloud-safe git repo -> auto-redirect to Colab CPU.
	act, _ := ServerBatchGuard(cfg.Root, []string{"python3", "dev/convert.py"}, cfg, true)
	if act != "redirect-colab" {
		t.Fatalf("expected redirect-colab for repo python3 job, got %q", act)
	}

	// Python3 script referencing external untracked scratch files -> warn + 20m local cap (don't break on missing --in).
	act2, _ := ServerBatchGuard(cfg.Root, []string{"python3", "/srv/dev/scratch/packs/run_bulk_import.py"}, cfg, true)
	if act2 != "cap-local" {
		t.Fatalf("expected cap-local for external-path python3 batch job, got %q", act2)
	}

	// Private folder stays allowed locally without redirect or batch cap.
	act3, _ := ServerBatchGuard("/srv/dev/private/notes", []string{"python3", "check.py"}, RepoConfig{}, true)
	if act3 != "" {
		t.Fatalf("expected empty action for private folder, got %q", act3)
	}

	// Localhost check or docker/go build stays untouched on server.
	act4, _ := ServerBatchGuard(cfg.Root, []string{"docker", "build", "."}, cfg, true)
	if act4 != "" {
		t.Fatalf("expected empty action for docker build, got %q", act4)
	}
	act5, _ := ServerBatchGuard(cfg.Root, []string{"python3", "-c", "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8000')"}, cfg, true)
	if act5 != "" {
		t.Fatalf("expected empty action for localhost probe, got %q", act5)
	}
}

func TestDetectColab503(t *testing.T) {
	// Job output printing "503 unavailable" must NOT be flagged as Colab 503.
	jobErr := "[colab-run] repo /tmp/r: unchanged on pool-cpu-1, skipping upload\n" +
		"[colab-run] running on pool-cpu-1: echo '503 unavailable' >&2; exit 1\n" +
		"503 unavailable\n" +
		"[colab-run] done rc=1: job 0s, total 2s\n"
	if DetectColab503(jobErr, 1) {
		t.Fatalf("job's own 503 output should not trigger DetectColab503")
	}

	// Unprefixed stderr mentioning quota exceeded / unavailable must NOT trigger.
	if DetectColab503("Error: HTTP 503 Service Unavailable (quota exceeded)\n", 1) {
		t.Fatalf("unprefixed job stderr should not trigger DetectColab503")
	}

	// Real colab-run provisioning failure MUST trigger.
	provErr := "[colab-run] starting pool-l4-1 (L4 GPU); balance 100 units\n" +
		"[colab-run] Colab refused (no capacity (503)); retrying in 30s\n" +
		"[colab-run] could not start the runtime:\n503 Service Unavailable\n"
	if !DetectColab503(provErr, 3) {
		t.Fatalf("expected colab-run provisioning refusal to trigger DetectColab503")
	}

	// Transient 503 during startup followed by successful start and a normal job failure must NOT trigger.
	recovered := "[colab-run] Colab refused (no capacity (503)); retrying in 30s\n" +
		"[colab-run] running on pool-cpu-1: pytest\n" +
		"FAILED test_api.py\n" +
		"[colab-run] done rc=1: job 4s, total 38s\n"
	if DetectColab503(recovered, 1) {
		t.Fatalf("recovered startup followed by job failure should not trigger DetectColab503")
	}

	// Exit code 0 never triggers.
	if DetectColab503(provErr, 0) {
		t.Fatalf("exit 0 should never trigger DetectColab503")
	}
}

// The account holds one GPU, so jobs sent to another name for it share its cores with everyone else.
func TestEveryGPUNameIsTheSameGPU(t *testing.T) {
	d, sock := startTestDaemon(t)
	for i, on := range []string{"pool-t4-1", "colab-gpu", "pool-l4-1"} {
		l, err := AcquireLease(sock, Request{
			Project: "ml-project", Caller: "import", CPUs: 4, Privacy: "cloud-ok", NodeHint: on,
		}, nil)
		if err != nil {
			t.Fatalf("job %d: %v", i, err)
		}
		defer l.Finish(0, 0, 0, 0)
		if l.Assign.Node != "pool-l4-1" {
			t.Fatalf("--on %s went to %s, want pool-l4-1", on, l.Assign.Node)
		}
	}
	r, err := Do(sock, Request{Op: "submit", Project: "ml-project", CPUs: 4, Privacy: "cloud-ok", NodeHint: "pool-t4-1", DryRun: true}, 2*time.Second)
	if err != nil || r.Node != "" {
		t.Fatalf("a fourth 4-core job must wait for the 12-core GPU, got node=%q err=%v", r.Node, err)
	}
	for _, n := range d.StatusSnapshot(1).Nodes {
		if n.ID == "pool-t4-1" {
			t.Fatal("the T4 is still listed as its own machine")
		}
	}
}

func TestLiveGPUBox(t *testing.T) {
	dir := t.TempDir()
	if got := liveGPUBox(dir, readLiveBoxes(dir)); got != "pool-l4-1" {
		t.Fatalf("nothing up: got %s", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "live-primary.json"), []byte(`{"asked": 1.5, "live": ["pool-cpu-1", "pool-a100-1"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	live := readLiveBoxes(dir)
	if !live["pool-cpu-1"] || live["pool-l4-1"] {
		t.Fatalf("live list misread: %v", live)
	}
	if got := liveGPUBox(dir, live); got != "pool-a100-1" {
		t.Fatalf("A100 up: got %s", got)
	}
}

func TestPrivateFoldersStayHome(t *testing.T) {
	for cwd, want := range map[string]bool{
		"/srv/dev/private/photos":     true,
		"/srv/dev/finance":            true,
		"/srv/dev/projects/my-app":    false,
		"/srv/dev/projects/finances2": false,
	} {
		if got, _ := IsPrivatePathOrCmd(cwd, []string{"python3", "-m", "pytest"}); got != want {
			t.Errorf("%s: private = %v, want %v", cwd, got, want)
		}
	}
}

func TestProjectGroups(t *testing.T) {
	old := projectGroups
	t.Cleanup(func() { projectGroups = old })
	t.Setenv("TEST_GROUPS", "ml-project=ml-,train-;my-app=")
	projectGroups = poolconf.Groups("TEST_GROUPS")
	for cwd, want := range map[string]string{
		"/srv/dev/worktrees/ml-fix-loader": "ml-project",
		"/srv/dev/worktrees/train-large":   "ml-project",
		"/srv/dev/projects/my-app":         "my-app",
		"/srv/dev/projects/other":          "other",
	} {
		if got := DetectProject(cwd, "", RepoConfig{}); got != want {
			t.Errorf("%s: project = %q, want %q", cwd, got, want)
		}
	}
}

func TestNodesFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nodes.json")
	t.Setenv("COMPUTE_NODES_FILE", p)
	if specs, err := LoadNodeSpecs(); err != nil || len(specs) != len(DefaultNodeSpecs()) {
		t.Fatalf("without a file: %d machines, %v", len(specs), err)
	}
	for text, ok := range map[string]bool{
		`[{"id":"server","label":"Home server","kind":"server","features":["local","linux"],"cpus_total":8,"ram_gb_total":16,"max_slots":2,"default_threads":4}]`: true,
		`[]`:                 false,
		`[{"id":"toaster"}]`: false,
		`{`:                  false,
	} {
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		specs, err := LoadNodeSpecs()
		if (err == nil) != ok || ok && (len(specs) != 1 || specs[0].CPUsTotal != 8) {
			t.Errorf("%s: %v, %v", text, specs, err)
		}
	}
}

// A pool without Colab, a PC or a Mac still places jobs, and waits for what it doesn't have.
func TestServerOnlyPool(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "c.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDaemonWith(store, filepath.Join(dir, "c.sock"), DefaultNodeSpecs()[:1])
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Stop(); store.Close() })
	for hint, want := range map[string]string{"": "server", "pool-cpu2-1": "", "mac": ""} {
		r := Request{Op: "submit", Project: "p", Caller: "x", CPUs: 4, NodeHint: hint, Privacy: "cloud-ok", HomeOK: true}
		if n := place(t, filepath.Join(dir, "c.sock"), r); n != want {
			t.Errorf("--on %q: got %q, want %q", hint, n, want)
		}
	}
}

func TestColabCPU2OnlyTakesOverflow(t *testing.T) {
	d, sock := startTestDaemon(t)
	d.UpdateNodeTelemetry("pool-cpu-1", func(n *NodeLive) { n.Warm = true })
	d.UpdateNodeTelemetry("pool-cpu2-1", func(n *NodeLive) { n.Warm = true })
	var nodes []string
	for i := 0; i < 3; i++ {
		l, err := AcquireLease(sock, Request{Project: "app", Caller: "test", NodeHint: "colab-cpu", CPUs: 4, Privacy: "cloud-ok"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		nodes = append(nodes, l.Assign.Node)
	}
	if s := strings.Join(nodes, " "); s != "pool-cpu-1 pool-cpu-1 pool-cpu2-1" {
		t.Fatalf("both warm: got %s, want the first two on pool-cpu-1 and the third on pool-cpu2-1", s)
	}
}

func TestServerFallbackSkipsJobsThatRanOutOfMemoryThere(t *testing.T) {
	d, sock := startTestDaemon(t)
	d.UpdateNodeTelemetry("pool-cpu-1", func(n *NodeLive) { n.Warm = true })
	id, _, err := d.store.CreateJob("app", "check", "normal", 4, 0)
	if err != nil {
		t.Fatal(err)
	}
	peak, one := 5121, 1
	_ = d.store.AssignJob(id, "server", 4, 0)
	_ = d.store.FinishJob(id, "failed", &one, &peak, nil, nil)
	big := Request{Project: "app", Caller: "check", CPUs: 4, Privacy: "cloud-ok", PreferCloud: true}
	small := Request{Project: "app", Caller: "typecheck", CPUs: 4, Privacy: "cloud-ok", PreferCloud: true}
	var held []*Lease
	defer func() {
		for _, l := range held {
			l.Close()
		}
	}()
	// Fill both Colab CPU machines so the server is the only place left.
	for _, n := range []string{"pool-cpu-1", "pool-cpu2-1"} {
		d.UpdateNodeTelemetry(n, func(x *NodeLive) { x.State = NodeDown })
	}
	if l := got(later(t, sock, small)); l == nil || l.Assign.Node != "server" {
		t.Fatalf("a job that never ran out of memory should still fall back to the server, got %v", l)
	} else {
		held = append(held, l)
	}
	if l := got(later(t, sock, big)); l != nil {
		held = append(held, l)
		t.Fatalf("a job that ran out of memory on the server went there again: %s", l.Assign.Node)
	}
}

func TestOffloadPeakMB(t *testing.T) {
	out := "job output\n[cpu-offload] peak memory: 812 MB\n[cpu-offload] moved to the mac\n[cpu-offload] peak memory: 1405 MB\n"
	if got := offloadPeakMB(out); got != 1405 {
		t.Fatalf("got %d, want the last one, 1405", got)
	}
	if got := offloadPeakMB("a test printed [cpu-offload] peak memory: 9 MB inside a line\n"); got != 0 {
		t.Fatalf("got %d from a line that is not cpu-offload's own", got)
	}
}
