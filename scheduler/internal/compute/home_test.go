package compute

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func homeReady(d *Daemon) {
	for _, id := range []string{"pc", "mac"} {
		d.UpdateNodeTelemetry(id, func(n *NodeLive) { l := 1.0; n.RAMGBFree = 20; n.Load1 = &l })
	}
	for _, id := range []string{"pool-cpu-1", "pool-cpu2-1"} {
		d.UpdateNodeTelemetry(id, func(n *NodeLive) { n.Warm = true })
	}
}

func place(t *testing.T, sock string, r Request) string {
	t.Helper()
	r.DryRun = true
	resp, err := Do(sock, r, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return resp.Node
}

func hold(t *testing.T, sock string, r Request) *Lease {
	t.Helper()
	l, err := AcquireLease(sock, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

// The way agents ask today: four jobs that all name the same Colab machine.
func TestNamedColabCPUIsOnlyAPreference(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	r := Request{Op: "submit", Project: "ml-project", Caller: "x", CPUs: 6, NodeHint: "pool-cpu2-1", Privacy: "cloud-ok", HomeOK: true}
	var got []string
	for range 5 {
		got = append(got, hold(t, sock, r).Assign.Node)
		if exact := r; len(got) == 1 { // the PC would be next
			exact.Exact = true
			if n := place(t, sock, exact); n != "pool-cpu2-1" {
				t.Errorf("--exact went to %q", n)
			}
		}
	}
	if s := strings.Join(got, " "); s != "mac mac pc pool-cpu2-1 pool-cpu2-1" && s != "mac mac pc pool-cpu2-1 pool-cpu-1" {
		t.Fatalf("spread = %s", s)
	}
}

func TestHomeMachinesOnlyWhenFree(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	r := Request{Op: "submit", Project: "ml-project", Caller: "x", CPUs: 4, NodeHint: "colab-cpu", Privacy: "cloud-ok", HomeOK: true}
	if n := place(t, sock, r); n != "mac" {
		t.Fatalf("want mac, got %q", n)
	}
	d.UpdateNodeTelemetry("mac", func(n *NodeLive) { n.OnBattery = true })
	if n := place(t, sock, r); n != "pc" {
		t.Fatalf("Mac on battery: want pc, got %q", n)
	}
	d.UpdateNodeTelemetry("pc", func(n *NodeLive) { n.State, n.Reason = NodeDraining, "gaming" })
	if n := place(t, sock, r); !strings.HasPrefix(n, "pool-cpu") {
		t.Fatalf("Game on and Mac on battery: want Colab, got %q", n)
	}
	// Someone who asks for the Mac itself still gets it.
	if n := place(t, sock, Request{Op: "submit", CPUs: 4, NodeHint: "mac", Privacy: "local-only"}); n != "mac" {
		t.Fatalf("--on mac on battery went to %q", n)
	}
	d.UpdateNodeTelemetry("mac", func(n *NodeLive) { n.OnBattery = false })
	if _, err := Do(sock, Request{Op: "skip_home", Key: "ml-project:x", Node: "mac"}, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if n := place(t, sock, r); !strings.HasPrefix(n, "pool-cpu") {
		t.Fatalf("kind that failed on the Mac: want Colab, got %q", n)
	}
	r.HomeOK, r.Caller = false, "y"
	if n := place(t, sock, r); !strings.HasPrefix(n, "pool-cpu") {
		t.Fatalf("a job that cannot run at home went to %q", n)
	}
	// A GPU job that names a processor machine by mistake must not wait for ever.
	if n := place(t, sock, Request{Op: "submit", CPUs: 2, VRAMGB: 4, NodeHint: "pool-cpu-1", Privacy: "cloud-ok"}); n != "pool-l4-1" {
		t.Fatalf("GPU job went to %q", n)
	}
}

func TestHomeEligible(t *testing.T) {
	dir := t.TempDir()
	old := homePrefix
	homePrefix = dir + "/"
	t.Cleanup(func() { homePrefix = old })
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	job, data, out := write("job.py", "import json\n"), write("data.json", "{}"), filepath.Join(dir, "out")
	for _, c := range []struct {
		name string
		args []string
		in   []string
		want bool
	}{
		{"plain", []string{"python3", job, "--data", data, "--n", "4"}, []string{job, data}, true},
		{"relative", []string{"python3", "job.py", "--data=data.json"}, []string{"job.py", "data.json"}, true},
		{"unlisted data", []string{"python3", job, "--data", data}, []string{job}, false},
		{"unlisted relative", []string{"python3", job, "data.json"}, []string{job}, false},
		{"unlisted script", []string{"python3", job}, []string{data}, false},
		{"nothing listed", []string{"python3", job}, nil, false},
		{"one-liner", []string{"python3", "-c", "print(1)"}, []string{job}, false},
		{"shell", []string{"bash", "-c", "python3 " + job}, []string{job}, false},
		{"system path", []string{"python3", job, "/tmp/x"}, []string{job}, false},
		{"input elsewhere", []string{"python3", job}, []string{job, "/etc/hosts"}, false},
	} {
		if got, why := HomeEligible(dir, c.args, c.in, []string{out}); got != c.want {
			t.Errorf("%s: %v (%s)", c.name, got, why)
		}
	}
}

func TestRoomLine(t *testing.T) {
	l := 9.0
	got := RoomLine([]NodeLive{
		{Label: "Colab CPU", Kind: "colab-cpu", State: NodeReady, CPUsTotal: 8, CPUsUsed: 4, SlotsTotal: 6, SlotsUsed: 1},
		{Label: "Colab L4 GPU", Kind: "colab-gpu", State: NodeReady, CPUsTotal: 12, CPUsUsed: 12, SlotsTotal: 5, SlotsUsed: 4},
		{Label: "MacBook Pro", Kind: "mac", State: NodeReady, CPUsTotal: 10, SlotsTotal: 1, Load1: &l},
		{Label: "Windows PC", Kind: "pc", State: NodeDraining, Reason: "gaming", CPUsTotal: 10, SlotsTotal: 1},
	}, 2)
	want := "room for more jobs: Colab CPU 1, Colab L4 GPU full, MacBook Pro busy, Windows PC gaming; 2 waiting"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// With Colab and the server full, a job that can't bring its files waits. It would only fail on the PC or Mac.
func TestJobWithoutFilesNeverOverflowsHome(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	for _, id := range []string{"pool-cpu-1", "pool-cpu2-1", "server"} {
		d.UpdateNodeTelemetry(id, func(n *NodeLive) { n.State, n.Reason = NodeDraining, "full" })
	}
	r := Request{Op: "submit", Project: "ml-project", Caller: "x", CPUs: 4, Privacy: "cloud-ok", AllowSpill: true}
	if n := place(t, sock, r); n != "" {
		t.Fatalf("went to %q, should wait", n)
	}
	r.HomeOK = true
	if n := place(t, sock, r); n != "mac" {
		t.Fatalf("a job with its files went to %q, want mac", n)
	}
}

// A file listed in --in is uploaded, so it is checked like the command, whatever --privacy says.
func TestPrivateInputsStayHome(t *testing.T) {
	home, _ := os.UserHomeDir()
	priv := func(cwd string, in ...string) string {
		p, _ := ResolvePrivacy(cwd, FullPaths(cwd, in), "cloud-ok", RepoConfig{})
		return p
	}
	for _, in := range []string{home + "/private/notes.md", "../private/notes.md", home + "/x/.env", home, filepath.Dir(home)} {
		if priv(home+"/scratch", in) != "local-only" {
			t.Errorf("%s may go to Colab", in)
		}
	}
	if priv(home+"/scratch", home+"/scratch/compare/a.py") != "cloud-ok" {
		t.Error("an ordinary file was held back")
	}
}

func TestEitherGoesWhereItFinishesInTime(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	d.UpdateNodeTelemetry("pool-l4-1", func(n *NodeLive) { n.Warm = true })
	r := Request{Op: "submit", Project: "ml-project", Caller: "x", Key: "ml-project:x", CPUs: 4, VRAMGB: 10, Needs: []string{"gpu"}, Privacy: "cloud-ok",
		AllowSpill: true, Either: true, Items: 10, TimeoutMin: 60}
	if n := place(t, sock, r); n != "pool-l4-1" {
		t.Fatalf("the GPU goes first, got %q", n)
	}
	d.UpdateNodeTelemetry("pool-l4-1", func(n *NodeLive) { n.State, n.Reason = NodeDraining, "full" })
	// No speed known: one at a time tries each processor machine, without booking GPU memory.
	a, b := hold(t, sock, r), hold(t, sock, r)
	if a.Assign.Node != "pool-cpu-1" || b.Assign.Node != "pool-cpu2-1" || a.Assign.VRAMGB != 0 {
		t.Fatalf("trials went to %q (%v GB) and %q", a.Assign.Node, a.Assign.VRAMGB, b.Assign.Node)
	}
	if n := place(t, sock, r); n != "" {
		t.Fatalf("a third went to %q before any speed was known", n)
	}
	// 90 s an item: 10 take 15 min and fit, 60 take 90 min and don't.
	for _, n := range []string{"pool-cpu-1", "pool-cpu2-1"} {
		if err := d.store.RecordSpeed("ml-project:x", n, 90, false); err != nil {
			t.Fatal(err)
		}
	}
	if n := place(t, sock, r); n == "" {
		t.Error("a small piece should fit on a processor machine")
	}
	r.Items = 60
	if n := place(t, sock, r); n != "" {
		t.Errorf("a big piece went to %q, where it can't finish", n)
	}
	r.HomeOK = true
	_ = d.store.RecordSpeed("ml-project:x", "mac", 25, false)
	if n := place(t, sock, r); n != "mac" {
		t.Errorf("the faster Mac should take it, got %q", n)
	}
}

func TestSpeedIsLearnedAndCutOffsCount(t *testing.T) {
	d, _ := startTestDaemon(t)
	at := nowSec() - 600
	e := &leaseEntry{key: "k", items: 10, job: JobRecord{NodeID: "pool-cpu-1", StartedAt: &at}}
	d.learnSpeed(e, 1)
	if len(d.store.Speeds("k")) != 0 {
		t.Error("a failed run says nothing about speed")
	}
	d.learnSpeed(e, 0)
	if v := d.store.Speeds("k")["pool-cpu-1"]; v < 59 || v > 62 {
		t.Errorf("60 s an item expected, got %v", v)
	}
	d.learnSpeed(e, TimedOut)
	if v := d.store.Speeds("k")["pool-cpu-1"]; v < 89 || v > 92 {
		t.Errorf("a cut-off run should count as slower, got %v", v)
	}
}

func TestTwoSharedJobsOnTheMac(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	r := Request{Op: "submit", Project: "ml-project", Caller: "x", CPUs: 8, Privacy: "cloud-ok", HomeOK: true}
	a := hold(t, sock, r)
	d.UpdateNodeTelemetry("mac", func(n *NodeLive) { l := 5.5; n.Load1 = &l }) // our own first job's load does not make it busy
	b := hold(t, sock, r)
	if a.Assign.Node != "mac" || b.Assign.Node != "mac" || a.Assign.CPUs != 4 || b.Assign.CPUs != 4 {
		t.Fatalf("got %s (%d) and %s (%d), want two of 4 threads on the Mac", a.Assign.Node, a.Assign.CPUs, b.Assign.Node, b.Assign.CPUs)
	}
	// A build waits for the Mac: it doesn't squeeze in, and shared jobs stop taking the free place.
	build := Request{Op: "submit", Project: "app", Caller: "xcode", CPUs: 8, Needs: []string{"macos"}, Privacy: "local-only"}
	done := make(chan string, 1)
	go func() {
		l, err := AcquireLease(sock, build, nil)
		if err != nil {
			done <- err.Error()
			return
		}
		defer l.Close()
		done <- l.Assign.Node
	}()
	time.Sleep(150 * time.Millisecond)
	a.Close()
	time.Sleep(150 * time.Millisecond)
	if n := place(t, sock, r); n == "mac" {
		t.Error("a shared job took the Mac ahead of the waiting build")
	}
	b.Close()
	select {
	case n := <-done:
		if n != "mac" {
			t.Errorf("the build went to %q", n)
		}
	case <-time.After(3 * time.Second):
		t.Error("the build never got the Mac")
	}
}

func TestServerKeepsRoomForItsServices(t *testing.T) {
	d, sock := startTestDaemon(t)
	for _, id := range []string{"pool-cpu-1", "pool-cpu2-1"} {
		d.UpdateNodeTelemetry(id, func(n *NodeLive) { n.State, n.Reason = NodeDraining, "full" })
	}
	extra := Request{Op: "submit", Project: "ml-project", Caller: "x", CPUs: 4, Privacy: "cloud-ok", PreferCloud: true}
	if n := hold(t, sock, extra).Assign.Node; n != "server" {
		t.Fatalf("the first extra job went to %q", n)
	}
	if n := place(t, sock, extra); n != "" {
		t.Errorf("a second extra job went to %q, should wait for Colab", n)
	}
	own := Request{Op: "submit", Project: "app", Caller: "build", CPUs: 4, NodeHint: "server", Privacy: "local-only"}
	if n := hold(t, sock, own).Assign.Node; n != "server" {
		t.Fatalf("a job that needs the server got %q", n)
	}
	if n := place(t, sock, own); n != "" {
		t.Error("the last 4 cores should stay free")
	}
}

func TestOneHeavyJobPerColabCPU(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	r := Request{Op: "submit", Project: "ml-project", Caller: "x", CPUs: 4, NodeHint: "colab-cpu", Privacy: "cloud-ok", Heavy: true}
	a, b := hold(t, sock, r), hold(t, sock, r)
	if a.Assign.Node == b.Assign.Node || a.Assign.CPUs != 4 {
		t.Fatalf("both heavy jobs on %s, %d threads", a.Assign.Node, a.Assign.CPUs)
	}
	if n := place(t, sock, r); n != "" {
		t.Errorf("a third heavy job went to %q", n)
	}
	r.Heavy, r.CPUs = false, 2
	if n := place(t, sock, r); n == "" {
		t.Error("a small job should still fit beside a heavy one")
	}
	if !IsHeavy([]string{"/usr/bin/python3", "a.py"}, 4) || IsHeavy([]string{"python3", "a.py"}, 1) || IsHeavy([]string{"python3", "-m", "pytest"}, 4) || IsHeavy([]string{"pnpm", "test"}, 4) {
		t.Error("IsHeavy")
	}
}

func TestProjectsTakeTurns(t *testing.T) {
	d, sock := startTestDaemon(t)
	got := make(chan string, 8)
	ask := func(project, prio string) {
		go func() {
			l, err := AcquireLease(sock, Request{Op: "submit", Project: project, Caller: "x", CPUs: 4, NodeHint: "server", Privacy: "local-only", Priority: prio}, nil)
			if err != nil {
				return
			}
			got <- project
			time.Sleep(60 * time.Millisecond)
			l.Close()
		}()
		time.Sleep(20 * time.Millisecond)
	}
	d.UpdateNodeTelemetry("server", func(n *NodeLive) { n.State, n.Reason = NodeDraining, "x" })
	for range 4 {
		ask("ml-project", PrioHigh)
	}
	ask("app", PrioNormal)
	d.UpdateNodeTelemetry("server", func(n *NodeLive) { n.State, n.Reason = NodeReady, "" })
	first, second := <-got, <-got
	if first != "app" && second != "app" {
		t.Errorf("the small project waited behind %s and %s", first, second)
	}
}

func TestMacRestsAfterAFailedStart(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	r := Request{Op: "submit", Project: "ml-project", Caller: "x", CPUs: 4, Privacy: "cloud-ok", HomeOK: true}
	if n := place(t, sock, r); n != "mac" {
		t.Fatalf("got %q", n)
	}
	d.restHome("mac", 300*time.Millisecond)
	if n := place(t, sock, r); n == "mac" {
		t.Error("the Mac got a job while its place was still closing")
	}
	time.Sleep(450 * time.Millisecond)
	if n := place(t, sock, r); n != "mac" {
		t.Errorf("after the rest it should be the Mac again, got %q", n)
	}
}

func TestPCVMThreadsAndRunningJobSafety(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)

	// 1. No VM running -> PC offers all 10 threads.
	d.ApplyHomeProbe("pc", HomeProbeResult{Online: true, MemTotal: 32, MemUsed: 8})
	pcJob := Request{Op: "submit", Project: "app", Caller: "ffmpeg", CPUs: 10, NodeHint: "pc", Exact: true, Privacy: "local-only"}
	running := hold(t, sock, pcJob)
	if running.Assign.Node != "pc" || running.Assign.CPUs != 10 || running.Assign.Env["OFFLOAD_THREADS"] != "10" {
		t.Fatalf("with VM off: got node=%s cpus=%d env=%v, want pc 10", running.Assign.Node, running.Assign.CPUs, running.Assign.Env)
	}

	// 2. VM starts while a 10-thread PC job is already running:
	//    - running job is NOT stopped or shrunk
	//    - live CPUsTotal drops to 6 (VMCPUs=4)
	//    - no new PC job is handed out until the active job finishes
	d.ApplyHomeProbe("pc", HomeProbeResult{Online: true, MemTotal: 32, MemUsed: 12, VMCPUs: 4, VMName: "build-vm"})
	snap := d.StatusSnapshot(0)
	var pcNode NodeLive
	for _, n := range snap.Nodes {
		if n.ID == "pc" {
			pcNode = n
		}
	}
	if pcNode.CPUsTotal != 6 || pcNode.VMCPUs != 4 || pcNode.VMName != "build-vm" || pcNode.CPUsUsed != 10 {
		t.Fatalf("VM started during 10c job: got total=%d used=%d vm=%d (%q)", pcNode.CPUsTotal, pcNode.CPUsUsed, pcNode.VMCPUs, pcNode.VMName)
	}
	if len(snap.Running) != 1 || snap.Running[0].ReqCPUs != 10 {
		t.Fatalf("active 10c job was altered: %+v", snap.Running)
	}
	if n := place(t, sock, pcJob); n != "" {
		t.Fatalf("new job should wait while active 10c job runs beside VM, got %q", n)
	}

	// 3. Running 10c job finishes -> next PC job gets clamped to 6 threads (OFFLOAD_THREADS=6).
	running.Close()
	time.Sleep(50 * time.Millisecond)
	withVM := hold(t, sock, pcJob)
	if withVM.Assign.Node != "pc" || withVM.Assign.CPUs != 6 || withVM.Assign.Env["OFFLOAD_THREADS"] != "6" {
		t.Fatalf("with VM on: got node=%s cpus=%d env=%v, want pc 6", withVM.Assign.Node, withVM.Assign.CPUs, withVM.Assign.Env)
	}
	withVM.Close()
	time.Sleep(50 * time.Millisecond)

	// 4. Offline/asleep, a game, and Windows (vm_cpus=0) must never leave PC stuck on 6.
	d.ApplyHomeProbe("pc", HomeProbeResult{Online: false})
	if n := d.nodes["pc"]; n.CPUsTotal != 10 || n.VMCPUs != 0 || n.State != NodeDown {
		t.Fatalf("offline PC left stuck: total=%d vm=%d state=%s", n.CPUsTotal, n.VMCPUs, n.State)
	}
	d.ApplyHomeProbe("pc", HomeProbeResult{Online: true, MemTotal: 32, MemUsed: 12, VMCPUs: 4, VMName: "build-vm"})
	d.ApplyHomeProbe("pc", HomeProbeResult{Online: true, MemTotal: 32, MemUsed: 14, Gaming: true, VMCPUs: 4})
	if n := d.nodes["pc"]; n.CPUsTotal != 10 || n.VMCPUs != 0 || n.State != NodeDraining || n.Reason != "gaming" {
		t.Fatalf("gaming PC left stuck: total=%d vm=%d state=%s reason=%s", n.CPUsTotal, n.VMCPUs, n.State, n.Reason)
	}
	d.ApplyHomeProbe("pc", HomeProbeResult{Online: true, MemTotal: 32, MemUsed: 10, VMCPUs: 0})
	if n := d.nodes["pc"]; n.CPUsTotal != 10 || n.VMCPUs != 0 || n.State != NodeReady {
		t.Fatalf("VM off / Windows PC did not return to 10: total=%d vm=%d state=%s", n.CPUsTotal, n.VMCPUs, n.State)
	}
	afterOff := hold(t, sock, pcJob)
	if afterOff.Assign.CPUs != 10 || afterOff.Assign.Env["OFFLOAD_THREADS"] != "10" {
		t.Fatalf("after VM off: got %d threads, want 10", afterOff.Assign.CPUs)
	}
	afterOff.Close()

	// 5. Socket Op "probe" rejects unknown nodes cleanly.
	if resp, err := Do(sock, Request{Op: "probe", Node: "bogus"}, 2*time.Second); err == nil && resp.OK {
		t.Errorf("expected probe bogus to fail, got %+v", resp)
	}
}
