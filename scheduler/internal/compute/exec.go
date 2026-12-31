package compute

import (
	"bytes"
	"compute-pool/internal/poolconf"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// RunOpts configures how compute executes a command once a node lease is assigned.
type RunOpts struct {
	Cwd        string
	Args       []string
	Project    string
	Priority   string
	Needs      []string
	InPaths    []string
	OutDirs    []string
	TimeoutMin int
	UseGit     bool
	Overdue    func() string // asks the scheduler whether a job on the Mac should stop now, and why
	MacLight   bool          // a light job for the Mac (see IsMacLight)
	PagePort   int           // `compute pictures`: the port of the page on this server
	MacShared  bool          // a browser job for the Mac (see IsMacBrowser)
	HomeOK     bool          // on the PC or MacBook, run it at the server's own paths
}

// RunResult holds exit code and observed resource telemetry from one execution.
type RunResult struct {
	ExitCode   int
	PeakRAMMB  int
	PeakVRAMMB int
	EstUnits   float64
	Saw503     bool
}

// reColabProvision503 matches only colab-run's own stderr lines reporting that it failed to
// get or start a Colab runtime. Job output lines (e.g. a test logging "503 unavailable")
// must never mark a node down.
var reColabProvision503 = regexp.MustCompile(`(?i)^\[colab-run\] (?:Colab refused\b|secondary T4 fallback refused\b|Colab has no .* free\b|could not start the runtime\b|Colab did not answer the session list\b|no turn on Colab\b)`)

// DetectColab503 reports whether stderr from colab-run shows a runtime provisioning failure
// (not a job's own output after the job started running on the machine).
func DetectColab503(stderr string, exitCode int) bool {
	if exitCode == 0 {
		return false
	}
	saw := false
	for _, raw := range strings.Split(stderr, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[colab-run] running on ") || strings.HasPrefix(line, "[colab-run] done rc=") {
			saw = false
			continue
		}
		if reColabProvision503.MatchString(line) {
			saw = true
		}
	}
	return saw
}

// RunOnNode executes the user's command on the assigned node using push-over-SSH
// (for remote nodes) or a memory-limited systemd scope (for the home server).
func RunOnNode(ctx context.Context, assign Response, opts RunOpts, onTelemetry func(ramMB, vramMB int)) RunResult {
	start := time.Now()
	var res RunResult
	switch assign.Node {
	case "server":
		res = runLocalServer(ctx, assign, opts)
	case "pool-cpu-1", "pool-cpu2-1":
		res = runColabCPU(ctx, assign, opts)
	case "pool-l4-1":
		res = runColabGPU(ctx, assign, opts, onTelemetry)
	case "pc", "mac":
		if opts.PagePort > 0 {
			res = runPictures(ctx, assign, opts)
		} else if opts.HomeOK {
			res = runHomeSame(ctx, assign.Node, assign.CPUs, opts)
		} else if assign.Node == "mac" {
			res = runMacHost(ctx, assign, opts)
		} else {
			res = runOffloadHost(ctx, "pc", assign, opts)
		}
	default:
		res = runLocalServer(ctx, assign, opts)
	}

	elapsedH := time.Since(start).Hours()
	specs, _ := LoadNodeSpecs()
	for _, sp := range specs {
		if sp.ID == assign.Node && sp.UnitsPerHour > 0 {
			res.EstUnits = float64(int(elapsedH*sp.UnitsPerHour*10000+0.5)) / 10000.0
			break
		}
	}
	return res
}

func mergeEnv(extra map[string]string) []string {
	env := os.Environ()
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._-/:=@,+", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func joinShellCmd(env map[string]string, args []string) string {
	var parts []string
	for _, k := range []string{"OFFLOAD_THREADS", "OMP_NUM_THREADS", "UV_THREADPOOL_SIZE", "VITEST_MAX_WORKERS"} {
		if v, ok := env[k]; ok && v != "" {
			parts = append(parts, k+"="+shellQuote(v))
		}
	}
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if st, ok := ee.Sys().(syscall.WaitStatus); ok {
			if st.Signaled() {
				return 128 + int(st.Signal())
			}
			return st.ExitStatus()
		}
		return ee.ExitCode()
	}
	return 1
}

// runLocalServer enforces 5G soft (MemoryHigh) / 8G hard (MemoryMax) via systemd-run user scope
// when available, plus thread cap env vars and optional wall-clock TimeoutMin.
func runLocalServer(ctx context.Context, assign Response, opts RunOpts) RunResult {
	var cancel context.CancelFunc
	if opts.TimeoutMin > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(opts.TimeoutMin)*time.Minute)
		defer cancel()
	}
	var cmd *exec.Cmd
	scopeName := fmt.Sprintf("compute-job-%d-%d.scope", assign.JobID, os.Getpid())
	useScope := false
	if _, err := exec.LookPath("systemd-run"); err == nil && os.Getenv("XDG_RUNTIME_DIR") != "" {
		// Quick check that user systemd bus is reachable.
		if exec.Command("systemctl", "--user", "is-system-running").Run() == nil ||
			exec.Command("systemctl", "--user", "show-environment").Run() == nil {
			useScope = true
		}
	}
	if useScope {
		sdArgs := []string{
			"--user", "--scope", "--quiet",
			"--unit=" + scopeName,
			"-p", "MemoryHigh=5G",
			"-p", "MemoryMax=8G",
			"--",
		}
		sdArgs = append(sdArgs, opts.Args...)
		cmd = exec.CommandContext(ctx, "systemd-run", sdArgs...)
	} else {
		cmd = exec.CommandContext(ctx, opts.Args[0], opts.Args[1:]...)
	}
	cmd.Dir = opts.Cwd
	cmd.Env = mergeEnv(assign.Env)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	var peakRAM int
	var mu sync.Mutex
	done := make(chan struct{})
	if err := cmd.Start(); err != nil {
		return RunResult{ExitCode: 1}
	}
	go func() {
		defer close(done)
		tk := time.NewTicker(1 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				if cmd.Process == nil {
					return
				}
				mb := readProcPeakRAMMB(cmd.Process.Pid, scopeName)
				mu.Lock()
				if mb > peakRAM {
					peakRAM = mb
				}
				mu.Unlock()
				if cmd.ProcessState != nil {
					return
				}
			}
		}
	}()

	err := cmd.Wait()
	timedOut := opts.TimeoutMin > 0 && ctx.Err() == context.DeadlineExceeded
	if timedOut {
		if useScope {
			_ = exec.Command("systemctl", "--user", "stop", scopeName).Run()
		}
		fmt.Fprintf(os.Stderr, "compute: stopped after %d min home-server limit — use Colab CPU (`compute run --on colab-cpu --in ... --out ...`) or the PC (`compute run --needs pc`) for long batch work\n", opts.TimeoutMin)
	}
	mu.Lock()
	pr := peakRAM
	mu.Unlock()
	if pr == 0 && cmd.ProcessState != nil {
		if ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok && ru.Maxrss > 0 {
			pr = int(ru.Maxrss / 1024) // Linux Maxrss is KB
		}
	}
	ec := exitCodeOf(err)
	if timedOut {
		ec = 124
	}
	return RunResult{ExitCode: ec, PeakRAMMB: pr}
}

func readProcPeakRAMMB(pid int, scopeName string) int {
	// Prefer cgroup memory.peak if running in a user systemd scope.
	uid := os.Getuid()
	cgPeak := fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/app.slice/%s/memory.peak", uid, uid, scopeName)
	if raw, err := os.ReadFile(cgPeak); err == nil {
		if b, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && b > 0 {
			return int(b / (1024 * 1024))
		}
	}
	// Fallback: /proc/<pid>/status VmHWM.
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "VmHWM:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						return int(kb / 1024)
					}
				}
			}
		}
	}
	return 0
}

func buildColabCPUArgs(inGit bool, opts RunOpts, shellCmd string) []string {
	var args []string
	if inGit {
		// Always use `colab-run repo` inside a git repo — even with --in / --out — so the repo
		// syncs by tree hash and repo-setup.sh installs Node/pnpm/deps/Playwright consistently.
		args = append(args, "repo")
		if opts.Priority != "" {
			args = append(args, "--priority", opts.Priority)
		}
		if opts.Project != "" {
			args = append(args, "--project", opts.Project)
		}
		for _, p := range opts.InPaths {
			args = append(args, "--in", p)
		}
		for _, o := range opts.OutDirs {
			args = append(args, "--out", o)
		}
		if opts.TimeoutMin > 0 {
			args = append(args, "--timeout", strconv.Itoa(opts.TimeoutMin))
		}
		args = append(args, "--", shellCmd)
		return args
	}
	if opts.Priority != "" {
		args = append(args, "--priority", opts.Priority)
	}
	if opts.Project != "" {
		args = append(args, "--project", opts.Project)
	}
	if opts.UseGit {
		args = append(args, "--git")
	}
	for _, p := range opts.InPaths {
		args = append(args, "--in", p)
	}
	for _, o := range opts.OutDirs {
		args = append(args, "--out", o)
	}
	if opts.TimeoutMin > 0 {
		args = append(args, "--timeout", strconv.Itoa(opts.TimeoutMin))
	}
	args = append(args, "--cwd", opts.Cwd, "--", shellCmd)
	return args
}

func runColabCPU(ctx context.Context, assign Response, opts RunOpts) RunResult {
	home, _ := os.UserHomeDir()
	colabRun := filepath.Join(home, ".local", "bin", "colab-run")
	shellCmd := joinShellCmd(assign.Env, opts.Args)
	args := buildColabCPUArgs(InGitRepo(opts.Cwd), opts, shellCmd)

	env := make(map[string]string, len(assign.Env)+2)
	for k, v := range assign.Env {
		env[k] = v
	}
	if assign.Node != "" {
		env["COLAB_CPU_BOX"] = assign.Node
	}
	if opts.Project != "" {
		env["COLAB_CALLER"] = opts.Project
	}

	return execWith503Capture(ctx, colabRun, args, opts.Cwd, env)
}

func runColabGPU(ctx context.Context, assign Response, opts RunOpts, onTelemetry func(ramMB, vramMB int)) RunResult {
	home, _ := os.UserHomeDir()
	colabRun := filepath.Join(home, ".local", "bin", "colab-run")

	args := []string{"--gpu"}
	vram := assign.EffectiveVRAMGB
	if vram <= 0 {
		vram = assign.VRAMGB
	}
	if vram <= 0 {
		vram = 1
	}
	args = append(args, "--gpu-mem", fmt.Sprintf("%.1f", vram))
	if opts.Priority != "" {
		args = append(args, "--priority", opts.Priority)
	}
	if opts.Project != "" {
		args = append(args, "--project", opts.Project)
	}
	if opts.UseGit || (InGitRepo(opts.Cwd) && len(opts.InPaths) == 0) {
		args = append(args, "--git")
	}
	for _, p := range opts.InPaths {
		args = append(args, "--in", p)
	}
	for _, o := range opts.OutDirs {
		args = append(args, "--out", o)
	}
	if opts.TimeoutMin > 0 {
		args = append(args, "--timeout", strconv.Itoa(opts.TimeoutMin))
	}
	args = append(args, "--cwd", opts.Cwd, "--", joinShellCmd(assign.Env, opts.Args))

	// Sample peak GPU VRAM while running (non-intrusive, reuses existing cm-* socket only).
	sshCfg := filepath.Join(poolconf.ColabDir(), "ssh_config")
	cacheDir := filepath.Join(home, ".cache", "colab-remote")
	stopPoll := make(chan struct{})
	var peakVRAM int
	var mu sync.Mutex
	var pid atomic.Int64 // of colab-run here; the job's processes on Colab carry it in their tag
	go func() {
		tk := time.NewTicker(5 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-stopPoll:
				return
			case <-tk.C:
				p := int(pid.Load())
				if p == 0 {
					continue
				}
				mb := sampleJobVRAMMB(sshCfg, liveGPUBox(cacheDir, readLiveBoxes(cacheDir)), p)
				if mb > 0 {
					mu.Lock()
					if mb > peakVRAM {
						peakVRAM = mb
					}
					mu.Unlock()
					if onTelemetry != nil {
						onTelemetry(0, mb)
					}
				}
			}
		}
	}()

	res := execWith503Capture(ctx, colabRun, args, opts.Cwd, assign.Env, func(p int) { pid.Store(int64(p)) })
	close(stopPoll)
	mu.Lock()
	res.PeakVRAMMB = peakVRAM
	mu.Unlock()
	return res
}

// jobVRAM runs on the Colab machine: GPU memory of one colab-run job, the processes below the shell tagged COLABJOB<pid>x.
// Not the whole card: with four jobs on it, each would be blamed for all of them.
const jobVRAM = `import subprocess,sys
def owner(p):
    for _ in range(40):
        try:
            if ("COLABJOB"+sys.argv[1]+"x").encode() in open("/proc/%d/cmdline"%p,"rb").read(400): return True
            p=int(open("/proc/%d/stat"%p).read().rsplit(")",1)[1].split()[1])
        except (OSError,ValueError,IndexError): return False
        if p<2: return False
t=0
for l in subprocess.run(["nvidia-smi","pmon","-s","m","-c","1"],capture_output=True,text=True).stdout.splitlines():
    f=l.split()
    if l.startswith("#") or len(f)<4 or not f[1].isdigit() or not f[3].isdigit(): continue
    if owner(int(f[1])): t+=int(f[3])
print(t)`

func sampleJobVRAMMB(sshCfg, box string, pid int) int {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh",
		"-F", sshCfg,
		"-o", "ControlMaster=no",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=2",
		box, "python3 -c "+shellQuote(jobVRAM)+" "+strconv.Itoa(pid),
	)
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return v
}

// execOffload hands a job to cpu-offload, the helper that copies files to the PC or Mac and runs it there. It is not part of this
// repo (README.md says what it must do). Without it the machine can't take the job, and the job goes elsewhere if it may.
func execOffload(ctx context.Context, args []string, cwd string, env map[string]string) RunResult {
	home, _ := os.UserHomeDir()
	bin := poolconf.Get("COMPUTE_OFFLOAD_BIN", filepath.Join(home, ".local", "bin", "cpu-offload"))
	if _, err := os.Stat(bin); err != nil {
		fmt.Fprintf(os.Stderr, "compute: no helper for the PC and Mac at %s (README.md: Adding a PC or MacBook)\n", bin)
		return RunResult{ExitCode: HomeNotTaken}
	}
	return execWith503Capture(ctx, bin, args, cwd, env)
}

func runOffloadHost(ctx context.Context, host string, assign Response, opts RunOpts) RunResult {
	args := []string{"run", "--on", host}
	for _, p := range opts.InPaths {
		args = append(args, "--in", p)
	}
	if len(opts.OutDirs) > 0 {
		args = append(args, "--out", opts.OutDirs[0])
	}
	// If running a repo check spilled from Colab, sync cwd as input automatically.
	if len(opts.InPaths) == 0 && InGitRepo(opts.Cwd) {
		args = append(args, "--in", opts.Cwd)
	}
	args = append(args, "--", joinShellCmd(assign.Env, opts.Args))
	return execOffload(ctx, args, opts.Cwd, assign.Env)
}

// runHomeSame runs a job HomeEligible accepted, with its files at the paths they have here.
func runHomeSame(ctx context.Context, host string, cpus int, opts RunOpts) RunResult {
	args := []string{"same", "--on", host, "--cwd", opts.Cwd}
	if cpus > 0 { // honors live thread budget on both Mac (shared slots) and PC (6 when a VM runs, 10 otherwise)
		args = append(args, "--threads", strconv.Itoa(cpus))
	}
	for _, p := range opts.InPaths {
		args = append(args, "--in", p)
	}
	for _, o := range opts.OutDirs {
		args = append(args, "--out", o)
	}
	if opts.TimeoutMin > 0 {
		args = append(args, "--timeout", strconv.Itoa(opts.TimeoutMin))
	}
	args = append(args, "--", joinShellCmd(nil, opts.Args))
	return execOffload(ctx, args, opts.Cwd, nil)
}

func runMacHost(ctx context.Context, assign Response, opts RunOpts) RunResult {
	// Native macOS/Xcode/Swift commands reach the Mac themselves (ssh); this side only holds the Mac's turn.
	for _, n := range opts.Needs {
		if n == "macos" || n == "xcode" || n == "ios" || n == "swift" {
			return withMacLimit(ctx, opts, 15*time.Second, func(ctx context.Context) RunResult {
				if opts.MacShared || opts.MacLight {
					return runMacShared(ctx, assign, opts)
				}
				return runMacBuild(ctx, assign, opts)
			})
		}
	}
	return runOffloadHost(ctx, "mac", assign, opts)
}

func execWith503Capture(ctx context.Context, bin string, args []string, cwd string, env map[string]string, onStart ...func(pid int)) RunResult {
	cmd := exec.CommandContext(ctx, bin, args...)
	// Ask, don't kill: colab-run and cpu-offload stop the job on the other machine first. Killed outright, it ran on there.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 40 * time.Second
	cmd.Dir = cwd
	cmd.Env = mergeEnv(env)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	var stderrBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderrBuf)

	err := cmd.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "compute: could not start %s: %v\n", bin, err)
		return RunResult{ExitCode: 127}
	}
	for _, f := range onStart {
		f(cmd.Process.Pid)
	}
	err = cmd.Wait()
	ec := exitCodeOf(err)
	saw503 := DetectColab503(stderrBuf.String(), ec)
	return RunResult{ExitCode: ec, Saw503: saw503, PeakRAMMB: offloadPeakMB(stderrBuf.String())}
}

// reOffloadPeak: the line cpu-offload's job script prints with the most memory the job used on the PC or Mac.
var reOffloadPeak = regexp.MustCompile(`(?m)^\[cpu-offload\] peak memory: (\d+) MB$`)

// offloadPeakMB is the last peak cpu-offload reported (a job moved from the PC to the Mac reports twice), 0 if none.
func offloadPeakMB(stderr string) int {
	m := reOffloadPeak.FindAllStringSubmatch(stderr, -1)
	if len(m) == 0 {
		return 0
	}
	v, _ := strconv.Atoi(m[len(m)-1][1])
	return v
}
