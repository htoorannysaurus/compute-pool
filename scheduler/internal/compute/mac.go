package compute

import (
	"compute-pool/internal/poolconf"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Jobs only the Mac can do. An Xcode build has the Mac to itself, whichever way it was started. A browser job (a page drawn by the
// Mac's graphics chip) uses about one core, so two of them may run at once, or one beside a shared processor job. A light job says so with --cpus 1 or 2. A sound
// recording is a light job: it plays in real time. A recorder takes every sound the Mac makes, so light jobs never
// run together. Browser jobs are silent (Playwright mutes a browser without a window).

const macBrowserCPUs = 4

var (
	macBrowserWords = regexp.MustCompile(`PAGE_URL=|/browser-tests\b|(?i:playwright)`)
	macBuildWords   = regexp.MustCompile(`(?i)xcode|xcrun|simctl|simulator|swift|gradle|fastlane|\bexpo\b|\bpod\b|\bbuild\b|--headed`)
)

// sshRemote finds where the remote command starts in `ssh [options] <MacBook> COMMAND`. 0 when it is something else.
func sshRemote(args []string) int {
	if len(args) < 3 || filepath.Base(args[0]) != "ssh" {
		return 0
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if len(a) == 2 && strings.ContainsRune("BbcDEeFIiJLlmOopQRSWw", rune(a[1])) {
				i++
			} else if len(a) < 2 || !strings.ContainsRune("BbcDEeFIiJLlmOopQRSWwqCv46", rune(a[1])) {
				return 0 // -n, -f, -N, -t: the job would not be tied to our end of the connection
			}
			continue
		}
		if a[strings.LastIndex(a, "@")+1:] == poolconf.MacHost() && i+1 < len(args) {
			return i + 1
		}
		return 0
	}
	return 0
}

// IsMacBrowser: a browser job over ssh, and nothing in it that looks like a build. When in doubt it is no browser job, and
// then it has the Mac to itself.
func IsMacBrowser(args []string) bool {
	i := sshRemote(args)
	if i == 0 {
		return false
	}
	remote := strings.Join(args[i:], " ")
	return macBrowserWords.MatchString(remote) && !macBuildWords.MatchString(remote)
}

// IsMacLight: a job that asked for one or two cores itself, and nothing in it that looks like a build.
func IsMacLight(args []string, askedCPUs int) bool {
	return askedCPUs > 0 && askedCPUs <= 2 && !IsMacBrowser(args) && !macBuildWords.MatchString(strings.Join(args, " "))
}

// tiedToSSH wraps a remote command so that it stops when our ssh does. Without this, whatever ran on the Mac would go on.
func tiedToSSH(remote string) string {
	return "bash -c " + shellQuote(`set -m
zsh -c `+shellQuote(remote)+` </dev/null &
jp=$!
exec 2>/dev/null # bash's own notes about its jobs
( cat >/dev/null; kill -TERM -$jp 2>/dev/null; sleep 5; kill -KILL -$jp 2>/dev/null ) &
wp=$!
wait $jp; rc=$?
kill -TERM -$wp 2>/dev/null
exit $rc`)
}

// macLock takes the Mac's turn: shared for browser jobs, alone for a build. A build started without the scheduler can take the
// same file (flock ~/.cache/heavy-checks-mac.lock) and wait its turn too. Nil when the file can't be used.
func macLock(ctx context.Context, how int) *os.File {
	home, _ := os.UserHomeDir()
	f, err := os.OpenFile(filepath.Join(home, ".cache", "heavy-checks-mac.lock"), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	for told := false; ; told = true {
		if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
			return f
		}
		if !told {
			fmt.Fprintln(os.Stderr, "compute: waiting for another job on the Mac to end")
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

// macLive writes the job's line where the dashboard looks for jobs on the Mac. The returned func removes it.
func macLive(name, project string) func() {
	home, _ := os.UserHomeDir()
	stat, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return func() {}
	}
	fields := strings.Fields(string(stat[strings.LastIndex(string(stat), ")")+1:]))
	if len(fields) < 20 {
		return func() {}
	}
	place := regexp.MustCompile(`[^A-Za-z0-9._-]`).ReplaceAllString(project, "")
	if place == "" {
		place = "-"
	}
	now := time.Now().Unix()
	dir := filepath.Join(home, ".local", "state", "heavy", "live")
	_ = os.MkdirAll(dir, 0o755)
	path := filepath.Join(dir, fmt.Sprintf("%d-%d", os.Getpid(), now))
	_ = os.WriteFile(path, fmt.Appendf(nil, "%d\tmac\t%s\t%s\t%d\t%d\t%d\t%s\n", os.Getpid(), name, place, now, now, 7*24*3600, fields[19]), 0o644)
	return func() { _ = os.Remove(path) }
}

// runMacBuild runs a job that has the Mac to itself. The command reaches the Mac itself, usually over ssh.
func runMacBuild(ctx context.Context, assign Response, opts RunOpts) RunResult {
	lock := macLock(ctx, syscall.LOCK_EX)
	if ctx.Err() != nil {
		return RunResult{ExitCode: 130}
	}
	if lock != nil {
		defer lock.Close()
	}
	defer macLive("build", opts.Project)()
	return execWith503Capture(ctx, opts.Args[0], opts.Args[1:], opts.Cwd, assign.Env)
}

func runMacShared(ctx context.Context, assign Response, opts RunOpts) RunResult {
	lock := macLock(ctx, syscall.LOCK_SH)
	if ctx.Err() != nil {
		return RunResult{ExitCode: 130}
	}
	if lock != nil {
		defer lock.Close()
	}
	if opts.MacLight {
		defer macLive("light job", opts.Project)()
		cmd := exec.CommandContext(ctx, opts.Args[0], opts.Args[1:]...)
		cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.Cwd, mergeEnv(assign.Env), os.Stdin, os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // stopped with everything it started here
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
		cmd.WaitDelay = 5 * time.Second
		return RunResult{ExitCode: exitCodeOf(cmd.Run())}
	}
	defer macLive("browser tests", opts.Project)()
	i := sshRemote(opts.Args)
	args := append(slices.Clone(opts.Args[1:i]), tiedToSSH(strings.Join(opts.Args[i:], " ")))
	cmd := exec.CommandContext(ctx, opts.Args[0], args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = opts.Cwd, mergeEnv(assign.Env), os.Stdout, os.Stderr
	in, err := cmd.StdinPipe() // open as long as this process lives
	if err != nil {
		return RunResult{ExitCode: 1}
	}
	if err = cmd.Start(); err == nil {
		err = cmd.Wait()
	}
	in.Close()
	return RunResult{ExitCode: exitCodeOf(err)}
}

// runPictures runs a browser job on the PC or the Mac, whichever the scheduler chose, with its files in a folder of its own.
// HomeNotTaken: the machine went away, or a game started on the PC.
func runPictures(ctx context.Context, assign Response, opts RunOpts) RunResult {
	if assign.Node == "mac" {
		lock := macLock(ctx, syscall.LOCK_SH)
		if ctx.Err() != nil {
			return RunResult{ExitCode: 130}
		}
		if lock != nil {
			defer lock.Close()
		}
		defer macLive("browser tests", opts.Project)()
	}
	args := []string{"run", "--on", assign.Node, "--no-move", "--page", strconv.Itoa(opts.PagePort)}
	if opts.TimeoutMin > 0 {
		args = append(args, "--timeout", strconv.Itoa(opts.TimeoutMin))
		opts.TimeoutMin += 5 // cpu-offload stops it and brings back what is there; this is for when it can't
	}
	for _, p := range opts.InPaths {
		args = append(args, "--in", p)
	}
	args = append(args, "--out", opts.OutDirs[0], "--", joinShellCmd(assign.Env, opts.Args))
	return withMacLimit(ctx, opts, 15*time.Second, func(ctx context.Context) RunResult {
		return execOffload(ctx, args, opts.Cwd, assign.Env)
	})
}

// withMacLimit runs a job only the Mac can do, and stops it at --timeout, or when the scheduler says it is past its limit
// while another job waits for the Mac.
func withMacLimit(ctx context.Context, opts RunOpts, every time.Duration, run func(context.Context) RunResult) RunResult {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go func() {
		var end <-chan time.Time
		if opts.TimeoutMin > 0 {
			end = time.After(time.Duration(opts.TimeoutMin) * time.Minute)
		}
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-end:
				stop(overLimit("it reached its --timeout of " + strconv.Itoa(opts.TimeoutMin) + " min"))
			case <-tick.C:
				if opts.Overdue == nil {
					continue
				}
				if why := opts.Overdue(); why != "" {
					stop(overLimit(why))
				}
			}
		}
	}()
	res := run(ctx)
	if why, ok := context.Cause(ctx).(overLimit); ok && res.ExitCode != 0 {
		fmt.Fprintf(os.Stderr, "compute: stopped: %s\n", string(why))
		res.ExitCode = TimedOut
	}
	return res
}

type overLimit string

func (o overLimit) Error() string { return string(o) }

// macLimit is how long a job only the Mac can do may keep others waiting: three times the longest run of its kind so far,
// from one to two hours for a browser job and from two to four for the rest.
func macLimit(browser bool, longestS int) time.Duration {
	least, most := 2*time.Hour, 4*time.Hour
	if browser {
		least, most = time.Hour, 2*time.Hour
	}
	return min(max(3*time.Duration(longestS)*time.Second, least), most)
}

// overdue says why a running job should stop now, or "".
func (d *Daemon) overdue(id int64) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.active[id]
	if e == nil || e.job.NodeID != "mac" || e.homeOK || e.job.StartedAt == nil || !d.macWantedLocked() {
		return ""
	}
	longest := 0
	if lim, err := d.store.GetLearnedLimit(e.key); err == nil && lim != nil {
		longest = lim.MaxRunS
	}
	ran, most := time.Duration((nowSec()-*e.job.StartedAt)*float64(time.Second)), macLimit(e.macShared && !e.macLight, longest)
	if ran <= most {
		return ""
	}
	return fmt.Sprintf("it ran for %d min, past its limit of %d, and another job waits for the Mac. Split it into pieces of about 15 minutes", int(ran.Minutes()), int(most.Minutes()))
}

// macOnly: Xcode, Swift, or anything else that names the Mac.
func macOnly(q *leaseEntry) bool {
	return !q.homeOK && (q.nodeHint == "mac" || slices.ContainsFunc(q.needs, func(n string) bool { return n == "macos" || n == "xcode" || n == "ios" }))
}

func (d *Daemon) macLightRunsLocked() bool {
	for _, e := range d.active {
		if e.job.NodeID == "mac" && e.macLight {
			return true
		}
	}
	return false
}

// macBuildAheadLocked: a Mac-only build (Xcode, iOS) waiting for the Mac goes first, even if it asked after this browser job.
// The browser job leaves the free place alone, or a stream of them would never
// let the build in. Only a build of lower priority (background) waits its normal turn.
func (d *Daemon) macBuildAheadLocked(entry *leaseEntry) bool {
	mine := PriorityRank(entry.job.Priority)
	return slices.ContainsFunc(d.queue, func(q *leaseEntry) bool {
		if q == entry || q.closed || q.macShared || !macOnly(q) {
			return false
		}
		return PriorityRank(q.job.Priority) <= mine
	})
}
