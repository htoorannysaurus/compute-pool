package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"compute-pool/internal/compute"
)

func usage() {
	fmt.Fprintf(os.Stderr, `compute - unified compute scheduler front door

Usage:
  compute run [flags] -- <command...>
  compute big|pool|server|mac|colab|gpu [flags] [--] <command...>
  compute pictures --page PORT --in SCRIPT --out DIR -- node in/SCRIPT
                               Pictures or checks of a page on this server, on the PC or Mac (real graphics chip).
                               compute run --needs pc --page ... with the same flags: only the PC, waiting while a game runs
  compute room [--json]        How many more jobs fit now, per machine
  compute status [--json]
  compute jobs [--limit N] [--json]
  compute limits [--json]
  compute drain <node> [reason]
  compute undrain <node>

Run flags:
  --cpus N                   CPU threads requested (default: auto)
  --vram <GB>                GPU VRAM needed, e.g. 12G or 12 (implies GPU)
  --gpu                      Require a GPU node (default 1G VRAM)
  --prio high|normal|bg      Queue priority (default: normal)
  --needs cap1,cap2          Required capabilities (macos, cuda, local, docker, pc, ...)
  --project NAME             Project budget name (default: .compute.json or repo)
  --kind NAME                Job kind key for learned VRAM/runtime floors
  --label "WORDS"            What this job does, in plain words. The dashboard shows it
  --privacy cloud-ok|local-only
  --on NODE                  Rarely needed: the scheduler picks. A Colab CPU name is only a preference
  --exact                    With --on: that machine and no other (machine tests only)
  --in PATH                  Input path to upload (repeatable)
  --out DIR                  Output dir to fetch back (repeatable)
  --timeout MIN              Remote/local timeout in minutes
  --force-local              Keep a Python/batch job on server without the 20m cap/redirect
  --either                   With --vram: also runs without a GPU, slower. The GPU goes first; another machine
                             takes it only when it should finish inside --timeout there
  --items N                  How many things this job works through, so its speed per machine can be learned
  --no-spill                 Do not spill Colab 503 outages to PC/Mac
  --dry-run                  Show placement decision without running
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(64)
	}
	sockPath, _ := compute.DefaultPaths()
	sub := os.Args[1]
	rest := os.Args[2:]

	switch sub {
	case "-h", "--help", "help":
		usage()
	case "status":
		os.Exit(cmdStatus(sockPath, rest))
	case "room", "capacity":
		os.Exit(cmdRoom(sockPath, rest))
	case "jobs", "history":
		os.Exit(cmdJobs(sockPath, rest))
	case "limits":
		os.Exit(cmdLimits(sockPath, rest))
	case "drain":
		os.Exit(cmdDrain(sockPath, rest, true))
	case "undrain", "ready":
		os.Exit(cmdDrain(sockPath, rest, false))
	case "run":
		os.Exit(cmdRun(sockPath, "", rest))
	case "big", "pool", "server", "mac", "colab", "gpu", "pictures":
		os.Exit(cmdRun(sockPath, sub, rest))
	default:
		fmt.Fprintf(os.Stderr, "compute: unknown subcommand %q\n", sub)
		usage()
		os.Exit(64)
	}
}

func parseVRAM(s string) (float64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	s = strings.TrimSuffix(s, "GB")
	s = strings.TrimSuffix(s, "G")
	return strconv.ParseFloat(s, 64)
}

func cmdRun(sockPath, preset string, args []string) int {
	var (
		cpus       int
		vramGB     float64
		wantGPU    bool
		prio       = "normal"
		needs      []string
		project    string
		kind       string
		label      string
		privacyFlg string
		nodeHint   string
		inPaths    []string
		outDirs    []string
		timeoutMin int
		noSpill    bool
		exact      bool
		either     bool
		items      int
		dryRun     bool
		pagePort   int
		useGit     bool
		forceLocal bool
		cmdArgs    []string
	)

	// Apply preset defaults for shorthand invocations (compute big|pool|server|mac|colab|gpu).
	preferCloud := false
	switch preset {
	case "big":
		cpus = 4
		preferCloud = true
	case "pool":
		cpus = 4
	case "server":
		cpus = 4
		nodeHint = "server"
		privacyFlg = "local-only"
	case "mac":
		cpus = 8
		needs = append(needs, "macos")
	case "pictures":
		cpus = 4
		needs = append(needs, "pictures")
		noSpill = true
	case "colab":
		cpus = 4
		nodeHint = "colab-cpu"
		preferCloud = true
	case "gpu":
		cpus = 4
		wantGPU = true
	}

	askedCPUs := 0
	// Parse flags up to `--` or first non-flag argument.
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			cmdArgs = args[i+1:]
			break
		}
		if !strings.HasPrefix(a, "-") {
			cmdArgs = args[i:]
			break
		}
		next := func(name string) string {
			if i+1 >= len(args) {
				fmt.Fprintf(os.Stderr, "compute: %s requires a value\n", name)
				os.Exit(64)
			}
			i++
			return args[i]
		}
		switch {
		case a == "-h" || a == "--help":
			usage()
			return 0
		case a == "--cpus":
			v, err := strconv.Atoi(next(a))
			if err != nil || v < 1 {
				fmt.Fprintf(os.Stderr, "compute: invalid --cpus\n")
				os.Exit(64)
			}
			cpus, askedCPUs = v, v
		case a == "--vram" || a == "--gpu-mem":
			v, err := parseVRAM(next(a))
			if err != nil || v <= 0 {
				fmt.Fprintf(os.Stderr, "compute: invalid --vram\n")
				os.Exit(64)
			}
			vramGB = v
			wantGPU = true
		case a == "--gpu":
			wantGPU = true
		case a == "--prio" || a == "--priority":
			prio = compute.NormalizePriority(next(a))
		case a == "--needs":
			for _, part := range strings.Split(next(a), ",") {
				part = strings.TrimSpace(strings.ToLower(part))
				if part != "" {
					needs = append(needs, part)
				}
			}
		case a == "--project":
			project = next(a)
		case a == "--kind":
			kind = next(a)
		case a == "--label":
			label = next(a)
		case a == "--privacy":
			privacyFlg = next(a)
		case a == "--on":
			nodeHint = compute.CanonicalNode(next(a))
		case a == "--in":
			inPaths = append(inPaths, next(a))
		case a == "--out":
			outDirs = append(outDirs, next(a))
		case a == "--timeout":
			v, err := strconv.Atoi(next(a))
			if err != nil || v < 1 {
				fmt.Fprintf(os.Stderr, "compute: invalid --timeout\n")
				os.Exit(64)
			}
			timeoutMin = v
		case a == "--page" && (preset == "pictures" || slices.Contains(needs, "pc")):
			v, err := strconv.Atoi(next(a))
			if err != nil || v < 1 || v > 65535 {
				fmt.Fprintf(os.Stderr, "compute: invalid --page\n")
				os.Exit(64)
			}
			pagePort = v
		case a == "--git":
			useGit = true
		case a == "--force-local":
			forceLocal = true
		case a == "--exact":
			exact = true
		case a == "--either":
			either = true
		case a == "--items":
			v, err := strconv.Atoi(next(a))
			if err != nil || v < 1 {
				fmt.Fprintf(os.Stderr, "compute: invalid --items\n")
				os.Exit(64)
			}
			items = v
		case a == "--no-spill":
			noSpill = true
		case a == "--dry-run":
			dryRun = true
		default:
			// Unknown flag belongs to the target command (for presets like `compute pool -foo`).
			cmdArgs = args[i:]
			i = len(args)
		}
		i++
	}

	if len(cmdArgs) == 0 {
		fmt.Fprintf(os.Stderr, "compute: missing command\n")
		return 64
	}

	if (preset == "pictures" || pagePort > 0) && (pagePort == 0 || len(inPaths) == 0 || len(outDirs) != 1 || nodeHint != "" || wantGPU) {
		fmt.Fprintln(os.Stderr, "compute pictures needs --page PORT, --in with every file the script reads, and one --out DIR. Leave out --on and --vram")
		return 64
	}

	cwd, _ := os.Getwd()
	cfg := compute.LoadRepoConfig(cwd)
	project = compute.DetectProject(cwd, project, cfg)
	note := newNote(project, kind, label, cwd, cmdArgs)
	if kind == "" {
		kind = compute.DetectKind(cmdArgs)
	}
	if cpus <= 0 {
		cpus = 4
	}
	if either {
		wantGPU = true
		if nodeHint != "" || slices.Contains(needs, "cuda") {
			fmt.Fprintln(os.Stderr, "compute: --either lets the scheduler choose, so leave out --on and --needs cuda")
			return 64
		}
	}
	if wantGPU && vramGB <= 0 {
		if cfg.DefaultVRAMGB > 0 {
			vramGB = cfg.DefaultVRAMGB
		} else {
			vramGB = 1.0
		}
	}
	if wantGPU && !slices.Contains(needs, "gpu") {
		needs = append(needs, "gpu")
	}

	// Guardrail on `compute server`: stop long Python/Blender/ffmpeg/Whisper batch jobs from
	// camping on the home server when Colab CPU or PC should run them instead.
	if preset == "server" && !forceLocal {
		if act, why := compute.ServerBatchGuard(cwd, cmdArgs, cfg, compute.InGitRepo(cwd)); act == "redirect-colab" {
			fmt.Fprintf(os.Stderr, "compute: redirecting %s off home server to Colab CPU (pass --force-local to keep it here)\n", why)
			nodeHint = "colab-cpu"
			privacyFlg = "cloud-ok"
			preferCloud = true
		} else if act == "cap-local" {
			if timeoutMin == 0 {
				timeoutMin = 20
			}
			fmt.Fprintf(os.Stderr, "compute: WARNING: %s capped at %d min on home server — use `compute run --on colab-cpu --in ... --out ...` or `compute run --needs pc` for long batch work (pass --force-local to override)\n", why, timeoutMin)
		}
	}

	privacy, privReason := compute.ResolvePrivacy(cwd, slices.Concat(cmdArgs, compute.FullPaths(cwd, inPaths)), privacyFlg, cfg)
	if localTC, tcWhy := compute.LocalOnlyToolchain(cmdArgs); localTC && nodeHint == "" {
		privacy = "local-only"
		privReason = tcWhy
	}
	// Honor privacy boundary even if --on colab-* was passed!
	if privacy == "local-only" && (strings.HasPrefix(nodeHint, "colab") || strings.HasPrefix(nodeHint, "pool-")) {
		fmt.Fprintf(os.Stderr, "compute: refused cloud placement (%s); running locally on server\n", privReason)
		nodeHint = "server"
	} else if privacy == "local-only" && privReason == "not a git repo" && nodeHint == "" && pagePort == 0 {
		// Without this line the job just sits on the server, or waits for a GPU it can never have.
		fmt.Fprintf(os.Stderr, "compute: staying off Colab: %s is not a git repo. If nothing in --in is private, start it from the project's repo or add --privacy cloud-ok\n", cwd)
		if wantGPU && !slices.Contains(needs, "pc") && !slices.Contains(needs, "mac") {
			fmt.Fprintln(os.Stderr, "compute: the home server has no GPU for this job, so it was not queued")
			return 2
		}
	}

	// Whole-project heavy checks prefer cloud CPU even when cold.
	if kind == "check" || kind == "knip" || kind == "app-checks" {
		preferCloud = true
	}

	macLight := slices.Contains(needs, "macos") && compute.IsMacLight(cmdArgs, askedCPUs)
	macShared := slices.Contains(needs, "macos") && compute.IsMacBrowser(cmdArgs) || pagePort > 0
	homeOK := false
	if !exact && (!wantGPU || either) && (onlyHomeNeeds(needs) || either && len(needs) == 1) && preset != "server" && (nodeHint == "" || nodeHint == "colab-cpu" || strings.HasPrefix(nodeHint, "pool-cpu")) {
		var why string
		if homeOK, why = compute.HomeEligible(cwd, cmdArgs, inPaths, outDirs); !homeOK && len(inPaths) > 0 {
			fmt.Fprintf(os.Stderr, "compute: not for the MacBook or PC: %s\n", why)
		}
	}

	// `compute mac` only holds the Mac's turn for commands that reach it themselves (xcodebuild over ssh). A script from
	// here would run on this server while the Mac stands idle.
	if !homeOK && slices.Contains(needs, "macos") && compute.IsLocalPython(cwd, cmdArgs) {
		_, why := compute.HomeEligible(cwd, cmdArgs, inPaths, outDirs)
		fmt.Fprintf(os.Stderr, "compute: this script can't go to the Mac: %s. List every file it reads with --in, and leave out --needs so any free machine can take it\n", why)
		return 2
	}

	req := compute.Request{
		Op:          "submit",
		HomeOK:      homeOK,
		MacShared:   macShared,
		MacLight:    macLight,
		Exact:       exact,
		PID:         os.Getpid(),
		Either:      either,
		Items:       items,
		TimeoutMin:  timeoutMin,
		Heavy:       compute.IsHeavy(cmdArgs, cpus),
		Project:     project,
		Caller:      kind,
		Key:         project + ":" + kind,
		Priority:    prio,
		CPUs:        cpus,
		VRAMGB:      vramGB,
		Needs:       needs,
		Privacy:     privacy,
		AllowSpill:  !noSpill,
		NodeHint:    nodeHint,
		PreferCloud: preferCloud,
		DryRun:      dryRun,
	}

	if dryRun {
		resp, err := compute.Do(sockPath, req, 3*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "compute: daemon unavailable (%v)\n", err)
			return 1
		}
		if resp.Node == "" {
			fmt.Printf("would queue: %s (project=%s privacy=%s vram=%.1fG)\n", resp.Reason, project, privacy, resp.EffectiveVRAMGB)
		} else {
			fmt.Printf("placed: %s (%d threads, %.1fG VRAM, project=%s, privacy=%s)\n", resp.Node, resp.CPUs, resp.EffectiveVRAMGB, project, privacy)
			if resp.LearnedFloorGB > 0 {
				fmt.Printf("learned VRAM floor applied: %.1f GB\n", resp.LearnedFloorGB)
			}
		}
		return 0
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Retry loop for Colab 503 spillover: if a Colab node returns 503 during provisioning,
	// report it to computed and re-submit excluding that node so computed spills to PC -> Mac!
	var exclude, failedAt []string
	for attempt := 0; attempt < 5; attempt++ {
		req.Exclude = exclude
		waiting := time.AfterFunc(3*time.Second, func() { printRoom(sockPath, "waiting for a machine; ") })
		lease, err := compute.AcquireLeaseContext(ctx, sockPath, req, func(q compute.Response) {
			_ = note.Save(compute.NotesPath(), q.JobID)
			if q.LearnedFloorGB > 0 && q.LearnedFloorGB > vramGB {
				fmt.Fprintf(os.Stderr, "compute: using learned VRAM floor %.1f GB for %s\n", q.LearnedFloorGB, req.Key)
			}
		})
		waiting.Stop()
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "compute: cancelled while waiting")
			return 130
		}
		if err != nil {
			// Clean fallback if computed daemon is down: never silently hang!
			fmt.Fprintf(os.Stderr, "compute: daemon unavailable (%v); falling back directly\n", err)
			return fallbackDirect(wantGPU, vramGB, prio, project, cmdArgs, cwd)
		}

		assign := lease.Assign
		if assign.VRAMGB > 0 {
			fmt.Fprintf(os.Stderr, "compute: #%d placed on %s (%d threads, %.1f GB VRAM)\n", assign.JobID, assign.Node, assign.CPUs, assign.VRAMGB)
		} else {
			fmt.Fprintf(os.Stderr, "compute: #%d placed on %s (%d threads)\n", assign.JobID, assign.Node, assign.CPUs)
		}

		printRoom(sockPath, "")

		_ = lease.MarkRunning()
		onHome := homeOK && (assign.Node == "pc" || assign.Node == "mac")
		res := compute.RunOnNode(ctx, assign, compute.RunOpts{
			HomeOK:    homeOK,
			PagePort:  pagePort,
			MacShared: macShared,
			MacLight:  macLight,
			Overdue: func() string {
				r, _ := compute.Do(sockPath, compute.Request{Op: "overdue", JobID: assign.JobID}, 3*time.Second)
				return r.Reason
			},
			Cwd:        cwd,
			Args:       cmdArgs,
			Project:    project,
			Priority:   prio,
			Needs:      needs,
			InPaths:    inPaths,
			OutDirs:    outDirs,
			TimeoutMin: timeoutMin,
			UseGit:     useGit,
		}, func(ramMB, vramMB int) {
			lease.Telemetry(ramMB, vramMB)
		})

		doneResp, _ := lease.Finish(res.ExitCode, res.PeakRAMMB, res.PeakVRAMMB, res.EstUnits)
		if doneResp.VRAMWarning != "" {
			fmt.Fprintf(os.Stderr, "compute: WARNING: %s\n", doneResp.VRAMWarning)
		}

		if pagePort > 0 && res.ExitCode == compute.HomeNotTaken && ctx.Err() == nil {
			if slices.Contains(needs, "pc") { // only the PC will do: wait for it
				fmt.Fprintln(os.Stderr, "compute: the PC could not finish it; waiting for it to be free again")
				select {
				case <-ctx.Done():
				case <-time.After(30 * time.Second):
				}
				attempt = 0
				continue
			}
			if len(exclude) > 0 {
				fmt.Fprintln(os.Stderr, "compute: neither the PC nor the Mac could take it. Try again later")
				return res.ExitCode
			}
			exclude = append(exclude, assign.Node)
			fmt.Fprintf(os.Stderr, "compute: %s could not finish it; starting it again on the other machine\n", assign.Node)
			continue
		}

		// A home machine that could not take the job, or where it failed, leaves nothing behind here, so run it elsewhere.
		if onHome && res.ExitCode != 0 && res.ExitCode != compute.TimedOut && ctx.Err() == nil {
			exclude = append(exclude, assign.Node)
			if onlyHomeNeeds(needs) {
				req.Needs = nil // it asked for this machine, which can't do it now
			}
			if res.ExitCode == compute.HomeNotTaken {
				fmt.Fprintf(os.Stderr, "compute: %s could not take it; sending it to another machine\n", assign.Node)
			} else {
				failedAt = append(failedAt, assign.Node)
				exclude = append(exclude, "pc", "mac") // one failure at home is enough
				fmt.Fprintf(os.Stderr, "compute: it failed on %s (rc=%d); running it again on Colab\n", assign.Node, res.ExitCode)
			}
			continue
		}
		if res.ExitCode == 0 {
			for _, n := range failedAt { // worked elsewhere, so the machine was the problem
				_, _ = compute.Do(sockPath, compute.Request{Op: "skip_home", Key: req.Key, Node: n}, 2*time.Second)
			}
		}

		if res.Saw503 && strings.HasPrefix(assign.Node, "pool-") {
			_, _ = compute.Do(sockPath, compute.Request{Op: "report_503", Node: assign.Node}, 2*time.Second)
			if either && assign.Node == "pool-l4-1" && attempt < 4 { // it is on a break now, so a processor machine is next, or the GPU again later
				fmt.Fprintf(os.Stderr, "compute: %s returned 503; asking again for any machine\n", assign.Node)
				continue
			}
			exclude = append(exclude, assign.Node)
			gpuOnly := (vramGB > 0 || slices.Contains(needs, "gpu") || slices.Contains(needs, "cuda")) && (noSpill || slices.Contains(needs, "cuda"))
			if !canRetry503(retryHint(nodeHint, exact), assign.Node, exclude, gpuOnly) || attempt == 4 {
				if nodeHint == assign.Node {
					fmt.Fprintf(os.Stderr, "compute: %s returned 503 (pinned with --on %s; not spilling)\n", assign.Node, nodeHint)
				}
				return res.ExitCode
			}
			fmt.Fprintf(os.Stderr, "compute: %s returned 503; spilling to next available machine...\n", assign.Node)
			continue
		}
		return res.ExitCode
	}
	return 1
}

// onlyHomeNeeds: nothing special asked for, or just the Mac or the PC by name.
func onlyHomeNeeds(needs []string) bool {
	return !slices.ContainsFunc(needs, func(n string) bool { return n != "macos" && n != "mac" && n != "pc" })
}

// retryHint: a Colab CPU name is a preference, so a 503 there may still go to the other one.
func retryHint(hint string, exact bool) string {
	if !exact && strings.HasPrefix(hint, "pool-cpu") {
		return "colab-cpu"
	}
	return hint
}

// canRetry503 reports whether excluding assignedNode still leaves at least one candidate
// allowed by nodeHint. Without this check, pinning `--on pool-cpu-1` and excluding it would
// queue forever in computed. gpuOnly: the job needs a GPU and may not spill to the PC or Mac.
func canRetry503(nodeHint, assignedNode string, excluded []string, gpuOnly bool) bool {
	if nodeHint == assignedNode {
		return false
	}
	switch nodeHint {
	case "colab-cpu":
		return !slices.Contains(excluded, "pool-cpu-1") || !slices.Contains(excluded, "pool-cpu2-1")
	case "":
		// A job that may only run on the Colab GPU has nowhere else to go once that is excluded.
		return !gpuOnly || !slices.Contains(excluded, "pool-l4-1")
	default:
		return !slices.Contains(excluded, nodeHint)
	}
}

// newNote is what the dashboard needs to say what this job does.
func newNote(project, kind, label, cwd string, args []string) compute.JobNote {
	home, _ := os.UserHomeDir()
	return compute.NewJobNote(home, project, kind, label, cwd, args)
}

func fallbackDirect(wantGPU bool, vramGB float64, prio, project string, cmdArgs []string, cwd string) int {
	home, _ := os.UserHomeDir()
	var bin string
	var args []string
	switch {
	case wantGPU:
		bin = filepath.Join(home, ".local", "bin", "colab-run")
		args = []string{"--gpu", "--gpu-mem", fmt.Sprintf("%.1f", max(1.0, vramGB)), "--priority", prio, "--project", project, "--cwd", cwd, "--", strings.Join(cmdArgs, " ")}
	default: // no line and no limits without the scheduler, but the job still runs
		bin, args = cmdArgs[0], cmdArgs[1:]
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = cwd
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		return 1
	}
	return 0
}

// printRoom shows agents how much room is left, so they can size a batch without choosing machines.
func printRoom(sockPath, before string) {
	if resp, err := compute.Do(sockPath, compute.Request{Op: "status", Limit: 1}, 2*time.Second); err == nil {
		fmt.Fprintf(os.Stderr, "compute: %s%s\n", before, compute.RoomLine(resp.Nodes, len(resp.Queued)))
	}
}

func cmdRoom(sockPath string, args []string) int {
	resp, err := compute.Do(sockPath, compute.Request{Op: "status", Limit: 1}, 3*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "compute: %v\n", err)
		return 1
	}
	if slices.Contains(args, "--json") {
		b, _ := json.MarshalIndent(map[string]any{"room": compute.RoomOf(resp.Nodes), "waiting": len(resp.Queued)}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Println(compute.RoomLine(resp.Nodes, len(resp.Queued)))
	return 0
}

func cmdStatus(sockPath string, args []string) int {
	asJSON := slices.Contains(args, "--json")
	resp, err := compute.Do(sockPath, compute.Request{Op: "status", Limit: 10}, 3*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "compute: cannot reach computed at %s: %v\n", sockPath, err)
		return 1
	}
	if asJSON {
		b, _ := json.MarshalIndent(resp, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("computed v%s (pid %d)\n\n", resp.Version, resp.PID)
	fmt.Printf("%-12s %-9s %-10s %-11s %-14s %s\n", "NODE", "STATE", "SLOTS", "CPUS", "VRAM", "NOTE")
	for _, n := range resp.Nodes {
		vramStr := "-"
		if n.VRAMGBTotal > 0 {
			if n.VRAMGBFree != nil {
				vramStr = fmt.Sprintf("%.1f/%.0fG (%.1fG free)", n.VRAMGBUsed, n.VRAMGBBudget, *n.VRAMGBFree)
			} else {
				vramStr = fmt.Sprintf("%.1f/%.0fG", n.VRAMGBUsed, n.VRAMGBBudget)
			}
		}
		note := n.Reason
		if note == "" && n.Warm && strings.HasPrefix(n.ID, "pool-") {
			note = "warm"
		}
		if note == "" && n.RAMGBFree > 0 {
			note = fmt.Sprintf("%.1fG RAM free", n.RAMGBFree)
		}
		if n.VMCPUs > 0 {
			vmLabel := n.VMName
			if vmLabel == "" {
				vmLabel = "VM"
			}
			vmNote := fmt.Sprintf("%dc %s", n.VMCPUs, vmLabel)
			if note != "" {
				note += ", " + vmNote
			} else {
				note = vmNote
			}
		}
		fmt.Printf("%-12s %-9s %d/%-8d %d/%-9d %-14s %s\n",
			n.ID, strings.ToUpper(n.State), n.SlotsUsed, n.SlotsTotal, n.CPUsUsed, n.CPUsTotal, vramStr, note)
	}
	if len(resp.Running) > 0 {
		fmt.Printf("\nRunning (%d):\n", len(resp.Running))
		for _, j := range resp.Running {
			fmt.Printf("  #%-4d %-11s %-12s %-14s %dc %.1fG [%s]\n", j.ID, j.NodeID, j.Project, j.Caller, j.ReqCPUs, j.ReqVRAMGB, j.Priority)
		}
	}
	if len(resp.Queued) > 0 {
		fmt.Printf("\nQueued (%d):\n", len(resp.Queued))
		for _, j := range resp.Queued {
			fmt.Printf("  #%-4d %-12s %-14s %dc %.1fG [%s]\n", j.ID, j.Project, j.Caller, j.ReqCPUs, j.ReqVRAMGB, j.Priority)
		}
	}
	if len(resp.Limits) > 0 {
		fmt.Printf("\nLearned limits (%d):\n", len(resp.Limits))
		for _, l := range resp.Limits {
			fmt.Printf("  %-24s vram_floor=%.1fG max_run=%ds\n", l.Key, l.VRAMFloorGB, l.MaxRunS)
		}
	}
	return 0
}

func cmdJobs(sockPath string, args []string) int {
	asJSON := false
	limit := 20
	for i := 0; i < len(args); i++ {
		if args[i] == "--json" {
			asJSON = true
		} else if args[i] == "--limit" && i+1 < len(args) {
			i++
			if v, err := strconv.Atoi(args[i]); err == nil && v > 0 {
				limit = v
			}
		}
	}
	resp, err := compute.Do(sockPath, compute.Request{Op: "history", Limit: limit}, 3*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "compute: %v\n", err)
		return 1
	}
	if asJSON {
		b, _ := json.MarshalIndent(resp.Recent, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	if len(resp.Recent) == 0 {
		fmt.Println("No finished jobs yet.")
		return 0
	}
	fmt.Printf("%-5s %-11s %-12s %-14s %-7s %-6s %-8s %s\n", "ID", "NODE", "PROJECT", "CALLER", "STATUS", "DUR", "PEAK", "UNITS")
	for _, j := range resp.Recent {
		dur := "-"
		if j.StartedAt != nil && j.EndedAt != nil {
			dur = fmt.Sprintf("%ds", int(*j.EndedAt-*j.StartedAt))
		}
		peak := "-"
		if j.PeakVRAMMB != nil && *j.PeakVRAMMB > 0 {
			peak = fmt.Sprintf("%.1fG V", float64(*j.PeakVRAMMB)/1024.0)
		} else if j.PeakRAMMB != nil && *j.PeakRAMMB > 0 {
			peak = fmt.Sprintf("%.1fG R", float64(*j.PeakRAMMB)/1024.0)
		}
		units := "-"
		if j.EstUnits != nil && *j.EstUnits > 0 {
			units = fmt.Sprintf("%.3fu", *j.EstUnits)
		}
		fmt.Printf("#%-4d %-11s %-12s %-14s %-7s %-6s %-8s %s\n",
			j.ID, j.NodeID, j.Project, j.Caller, j.Status, dur, peak, units)
	}
	return 0
}

func cmdLimits(sockPath string, args []string) int {
	asJSON := slices.Contains(args, "--json")
	resp, err := compute.Do(sockPath, compute.Request{Op: "limits"}, 3*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "compute: %v\n", err)
		return 1
	}
	if asJSON {
		b, _ := json.MarshalIndent(resp.Limits, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	if len(resp.Limits) == 0 {
		fmt.Println("No learned limits yet.")
		return 0
	}
	for _, l := range resp.Limits {
		fmt.Printf("%-26s vram_floor=%.1f GB  max_run=%ds\n", l.Key, l.VRAMFloorGB, l.MaxRunS)
	}
	return 0
}

func cmdDrain(sockPath string, args []string, drain bool) int {
	if len(args) < 1 {
		fmt.Fprintf(os.Stderr, "compute: node id required\n")
		return 64
	}
	node := args[0]
	state := compute.NodeReady
	reason := ""
	if drain {
		state = compute.NodeDraining
		if len(args) > 1 {
			reason = strings.Join(args[1:], " ")
		} else {
			reason = "manual drain"
		}
	}
	if _, err := compute.Do(sockPath, compute.Request{Op: "node_set", Node: node, State: state, Reason: reason}, 3*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "compute: %v\n", err)
		return 1
	}
	fmt.Printf("%s -> %s\n", node, state)
	return 0
}
