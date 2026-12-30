package gate

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const agents = "/user.slice/app.slice/compute-agents.slice/x.slice/agent-1.scope"

func world(ps ...Proc) map[int]Proc {
	m := map[int]Proc{}
	for _, p := range ps {
		m[p.PID] = p
	}
	return m
}

func TestGroups(t *testing.T) {
	g := Groups(world(
		Proc{PID: 1, Args: []string{"systemd"}},
		Proc{PID: 10, PPID: 1, Args: []string{"/srv/j/.local/bin/agy", "acp"}, Cgroup: agents},
		Proc{PID: 11, PPID: 10, Args: []string{"bash", "-c", "x"}, Cgroup: agents},
		Proc{PID: 12, PPID: 11, Args: []string{"python3", "big.py"}, Cgroup: agents, Ticks: 50, MemMB: 7},
		// through the gate, on Colab and here
		Proc{PID: 20, PPID: 10, Args: []string{"compute", "run"}, Cgroup: agents},
		Proc{PID: 21, PPID: 20, Args: []string{"python3", "colab-run"}, Cgroup: agents},
		Proc{PID: 22, PPID: 20, Args: []string{"python3", "z.py"}, Cgroup: "/app.slice/compute-job-4-5.scope"},
		// left behind by an agent that is gone
		Proc{PID: 30, PPID: 1, Args: []string{"node", "loop.mjs"}, Cgroup: agents},
		// not an agent's
		Proc{PID: 40, PPID: 1, Args: []string{"python3", "app.py"}, Cgroup: "/app.slice/reader.service"},
		// an agent outside the slice
		Proc{PID: 50, PPID: 1, Args: []string{"/srv/j/.local/share/claude/versions/2.1.3"}, Cgroup: "/system.slice/agent-daemon.service"},
		Proc{PID: 51, PPID: 50, Args: []string{"ffmpeg"}, Cgroup: "/system.slice/agent-daemon.service"},
	))
	if len(g) != 3 {
		t.Fatalf("got %d groups: %v", len(g), g)
	}
	if a := g["11-0"]; a == nil || a.Agent != "agy" || a.Ticks != 50 || a.Main("cpu").PID != 12 {
		t.Errorf("agy group: %+v", a)
	}
	if g["30-0"] == nil || g["30-0"].Agent != "left" {
		t.Error("left-behind work not found")
	}
	if g["51-0"] == nil || g["51-0"].Agent != "claude" {
		t.Error("work outside the slice not found")
	}
}

func TestTrack(t *testing.T) {
	l := DefaultLimits
	run := func(perLook uint64, mem, looks int) *Track {
		tr := &Track{}
		for i := range looks {
			tr.Add(float64(i*2), uint64(i)*perLook, mem, l)
		}
		return tr
	}
	if run(400, 10, 8).Heavy {
		t.Error("a 14 second burst counted as heavy")
	}
	if tr := run(400, 10, 11); !tr.Heavy || tr.Why != "cpu" {
		t.Error("two cores for 20 seconds not heavy")
	}
	if run(180, 10, 60).Heavy {
		t.Error("0.9 of a core counted as heavy")
	}
	if tr := run(0, 2000, 1); !tr.Heavy || tr.Why != "memory" {
		t.Error("2 GB not heavy")
	}
}

func TestLabelKeepsValuesOut(t *testing.T) {
	for want, args := range map[string][]string{
		"python3 bulk.py": {"/usr/bin/python3", "-u", "/x/bulk.py", "--token", "s3cret"},
		"node (inline)":   {"node", "-e", "secret()"},
		"bash (inline)":   {"bash", "-c", "curl -H s3cret"},
		"ffmpeg":          {"ffmpeg", "-i", "private.mp4"},
	} {
		if got := Label(args); got != want {
			t.Errorf("Label(%q) = %q, want %q", args, got, want)
		}
	}
}

func TestOffloadSSHTarget(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"ssh", "workstation", "hostname"}, "workstation"},
		{[]string{"/usr/bin/ssh", "-o", "BatchMode=yes", "-i", "/tmp/k", "me@workstation", "wsl", "echo", "secret"}, "workstation"},
		{[]string{"ssh", "-t", "-o", "ConnectTimeout=5", "laptop", "xcodebuild"}, "laptop"},
		{[]string{"ssh", "-F", "/tmp/cfg", "pool-cpu-1", "ls"}, ""},
		{[]string{"ssh", "github.com"}, ""},
		{[]string{"scp", "a", "workstation:/tmp/b"}, ""},
	}
	for _, tc := range cases {
		if got := OffloadSSHTarget(tc.args); got != tc.want {
			t.Errorf("OffloadSSHTarget(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestRecordRotationBoundsSize(t *testing.T) {
	dir := t.TempDir()
	origPath := RecordPath
	origMax := MaxRecordBytes
	RecordPath = func() string { return filepath.Join(dir, "events.jsonl") }
	MaxRecordBytes = 300
	t.Cleanup(func() {
		RecordPath = origPath
		MaxRecordBytes = origMax
	})

	for i := range 20 {
		if err := Record(Event{Kind: "door", Agent: "agy", Command: "colab-run repo", RunSec: i}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}
	files := RecordFiles()
	if len(files) != 2 {
		t.Fatalf("expected rotated backup + current (2 files), got %v", files)
	}
	var totalBytes int64
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatalf("stat %s: %v", f, err)
		}
		totalBytes += st.Size()
	}
	if totalBytes > 1200 {
		t.Fatalf("expected bounded total size, got %d bytes", totalBytes)
	}
}

func TestLookRecordsSSHOver20sWithoutLimiting(t *testing.T) {
	dir := t.TempDir()
	origPath := RecordPath
	RecordPath = func() string { return filepath.Join(dir, "events.jsonl") }
	t.Cleanup(func() { RecordPath = origPath })

	known := map[string]*watched{}
	g := map[string]*Group{
		"11-0": {
			Key:   "11-0",
			Agent: "agy",
			Top:   Proc{PID: 11, Args: []string{"ssh", "me@workstation", "sleep", "30"}},
			Members: []Proc{
				{PID: 11, Args: []string{"ssh", "me@workstation", "sleep", "30"}, Ticks: 1, MemMB: 5},
			},
		},
	}
	t0 := time.Now()
	look(known, g, ModeRecord, t0)
	look(known, g, ModeRecord, t0.Add(15*time.Second))
	if _, err := os.Stat(RecordPath()); !os.IsNotExist(err) {
		t.Fatalf("ssh under 20s should not have been recorded yet")
	}
	look(known, g, ModeRecord, t0.Add(22*time.Second))
	look(known, map[string]*Group{}, ModeRecord, t0.Add(30*time.Second))

	f, err := os.Open(RecordPath())
	if err != nil {
		t.Fatalf("open record: %v", err)
	}
	defer f.Close()
	var events []Event
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		events = append(events, e)
	}
	if len(events) != 2 || events[0].Kind != "ssh" || events[0].Command != "ssh workstation" || events[1].RunSec != 30 {
		t.Fatalf("unexpected ssh events: %+v", events)
	}
}

func TestLookIgnoresReapedGatedChildTicks(t *testing.T) {
	dir := t.TempDir()
	origPath := RecordPath
	RecordPath = func() string { return filepath.Join(dir, "events.jsonl") }
	t.Cleanup(func() { RecordPath = origPath })

	known := map[string]*watched{}
	t0 := time.Now()
	// Shell runs `compute server -- heavy_job` for 24s; compute exits and its 5000 CPU ticks
	// roll into bash's cutime+cstime (ChildTicks). Bash must NOT be flagged as heavy.
	for i := range 12 {
		procs := world(
			Proc{PID: 10, PPID: 1, Args: []string{"/srv/j/.local/bin/agy", "acp"}, Cgroup: agents},
			Proc{PID: 11, PPID: 10, Args: []string{"bash", "-c", "compute server ..."}, Cgroup: agents, Ticks: 1, ChildTicks: 0},
			Proc{PID: 20, PPID: 11, Args: []string{"compute", "server", "python3"}, Cgroup: agents, Ticks: 2},
			Proc{PID: 21, PPID: 20, Args: []string{"python3", "work.py"}, Cgroup: "/app.slice/compute-job-1-20.scope", Ticks: uint64(i * 400)},
		)
		look(known, Groups(procs), ModeRecord, t0.Add(time.Duration(i*2)*time.Second))
	}
	// compute exits; bash reaps 5000 ticks into ChildTicks and runs a quick command for 4s.
	for i := 12; i < 15; i++ {
		procs := world(
			Proc{PID: 10, PPID: 1, Args: []string{"/srv/j/.local/bin/agy", "acp"}, Cgroup: agents},
			Proc{PID: 11, PPID: 10, Args: []string{"bash", "-c", "compute server ..."}, Cgroup: agents, Ticks: 5001, ChildTicks: 5000},
		)
		look(known, Groups(procs), ModeRecord, t0.Add(time.Duration(i*2)*time.Second))
	}
	if _, err := os.Stat(RecordPath()); !os.IsNotExist(err) {
		b, _ := os.ReadFile(RecordPath())
		t.Fatalf("gated compute child reaped into bash should not record heavy event, got: %s", string(b))
	}
}

func TestMainIsNotTheShell(t *testing.T) {
	g := &Group{Members: []Proc{
		{PID: 1, Args: []string{"bash", "-c", "x"}, Ticks: 6000, ChildTicks: 5990, MemMB: 3},
		{PID: 2, Args: []string{"ffmpeg", "-i", "film.mkv"}, Ticks: 900, MemMB: 7600},
		{PID: 3, Args: []string{"node", "a.mjs"}, Ticks: 1200, MemMB: 90},
	}}
	if p := g.Main("memory"); p.PID != 2 {
		t.Errorf("memory: got %v", p.Args)
	}
	if p := g.Main("cpu"); p.PID != 3 {
		t.Errorf("cpu: got %v", p.Args)
	}
}

func TestChromeName(t *testing.T) {
	args := splitTitle([]string{"/x/chrome-headless-shell --type=renderer --user=private"})
	if got := Label(args); got != "chrome-headless-shell" {
		t.Errorf("got %q", got)
	}
	if got := splitTitle([]string{"/My Apps/tool", "a b"}); len(got) != 2 {
		t.Errorf("a normal command was split: %q", got)
	}
}

func TestChromeLeavesTheSlice(t *testing.T) {
	own := "/user.slice/app.slice/app-org.chromium.Chromium-61.scope"
	g := Groups(world(
		Proc{PID: 1, Args: []string{"systemd"}},
		Proc{PID: 60, PPID: 1, Args: []string{"node", "test.mjs"}, Cgroup: agents},
		Proc{PID: 61, PPID: 60, Args: []string{"chrome"}, Cgroup: own},
		Proc{PID: 62, PPID: 61, Args: []string{"chrome"}, Cgroup: own, Ticks: 9},
		// a browser no agent started
		Proc{PID: 70, PPID: 1, Args: []string{"chrome"}, Cgroup: own},
	))
	if len(g) != 1 || g["60-0"] == nil || len(g["60-0"].Members) != 3 {
		t.Errorf("got %v", g)
	}
}
