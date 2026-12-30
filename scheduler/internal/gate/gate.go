// Package gate watches for heavy work that agents start without going through `compute`.
//
// It has three modes, kept in ~/.config/compute-gate/mode: "record" (the default) only writes
// down what it sees, "enforce" also moves that work into one small shared allowance, and "off"
// does nothing. Any other content means "record".
package gate

import (
	"compute-pool/internal/poolconf"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	ModeRecord  = "record"
	ModeEnforce = "enforce"
	ModeOff     = "off"
)

// Proc is what the watcher needs to know about one process.
type Proc struct {
	PID, PPID  int
	Start      uint64 // clock ticks after boot; tells a reused pid apart
	Ticks      uint64 // CPU used by it and by the children it has reaped
	ChildTicks uint64 // CPU ticks from reaped children (cutime+cstime)
	MemMB      int    // its own memory, without shared pages
	Comm       string
	Args       []string
	Cgroup     string
}

// Group is one command an agent started, with everything below it.
type Group struct {
	Key        string // pid and start time of the top process
	Agent      string // agy, claude, codex, or "left" when the agent itself is gone
	Top        Proc
	Members    []Proc
	Ticks      uint64
	ChildTicks uint64
	HasGated   bool // true while a gated descendant (compute/heavy) is running under Top
	MemMB      int
}

var reClaudeExe = regexp.MustCompile(`/claude/versions/[0-9][^/]*$|(?:^|/)claude$`)

// agentKind names the agent program a process is, or "" for anything else.
func agentKind(p Proc) string {
	exe := p.Comm
	if len(p.Args) > 0 {
		exe = p.Args[0]
	}
	switch {
	case filepath.Base(exe) == "agy":
		return "agy"
	case reClaudeExe.MatchString(exe):
		return "claude"
	case filepath.Base(exe) == "codex":
		return "codex"
	}
	return ""
}

// agentSlice is a systemd slice your agents run in, if they have one of their own. Work an agent left behind stays in it, so
// it can still be told apart from your own programs.
var agentSlice = poolconf.Get("COMPUTE_GATE_AGENT_SLICE", "compute-agents.slice")

func inAgentSlice(cg string) bool { return strings.Contains(cg, "/"+agentSlice+"/") }

func inGateScope(cg string) bool { return strings.Contains(cg, "/compute-job-") }

// isGate: a `compute` client. All that it starts has a lease.
func isGate(p Proc) bool {
	return len(p.Args) > 0 && filepath.Base(p.Args[0]) == "compute"
}

// ownLimit: units named heavy-* have a memory limit and a line of their own. The way in is recorded by
// the door check, so the watcher does not count them a second time.
func ownLimit(cg string) bool { return strings.Contains(cg, "/heavy-") }

// Groups sorts processes into the commands agents started outside the gate.
func Groups(procs map[int]Proc) map[string]*Group {
	out := map[string]*Group{}
	gatedTops := map[string]bool{}
	markGatedTop := func(p Proc) {
		// Walk above a gated process (compute / compute-job-* / heavy-*) to find the
		// ungated top command under the agent, so when the gated child exits and its
		// ticks roll into the shell's cutime+cstime, the watcher ignores that jump.
		cur := p
		var top Proc
		foundTop := false
		for range 200 {
			parent, ok := procs[cur.PPID]
			if !ok {
				break
			}
			if agentKind(parent) != "" {
				break
			}
			if inAgentSlice(cur.Cgroup) && !inAgentSlice(parent.Cgroup) {
				break
			}
			if !isGate(parent) && !inGateScope(parent.Cgroup) && !ownLimit(parent.Cgroup) {
				top = parent
				foundTop = true
			}
			cur = parent
		}
		if foundTop {
			gatedTops[keyOf(top)] = true
		}
	}
	for _, p := range procs {
		if agentKind(p) != "" {
			continue
		}
		if inGateScope(p.Cgroup) || ownLimit(p.Cgroup) || isGate(p) {
			markGatedTop(p)
			continue
		}
		top, kind, gated := p, "", false
		cur := p
		for range 200 {
			parent, ok := procs[cur.PPID]
			if !ok {
				break
			}
			if isGate(parent) || inGateScope(parent.Cgroup) || ownLimit(parent.Cgroup) {
				gated = true
				break
			}
			if k := agentKind(parent); k != "" {
				kind = k
				break
			}
			// An orphan's parent is systemd, outside the slice. Stop at the slice's edge. Chrome moves
			// itself out of the slice, so what counts is where the walk is, not where it began.
			if inAgentSlice(cur.Cgroup) && !inAgentSlice(parent.Cgroup) {
				break
			}
			cur, top = parent, parent
		}
		if gated {
			markGatedTop(p)
			continue
		}
		if kind == "" {
			if !inAgentSlice(p.Cgroup) && !inAgentSlice(top.Cgroup) {
				continue // not an agent's: a service, a cron job, your own terminal
			}
			kind = "left"
		}
		key := keyOf(top)
		g := out[key]
		if g == nil {
			g = &Group{Key: key, Agent: kind, Top: top}
			out[key] = g
		}
		g.Members = append(g.Members, p)
		g.Ticks += p.Ticks
		g.ChildTicks += p.ChildTicks
		g.MemMB += p.MemMB
	}
	for key := range gatedTops {
		if g := out[key]; g != nil {
			g.HasGated = true
		}
	}
	return out
}

// Main is the member that made the command heavy: the most memory for "memory", else the most CPU
// of its own. A shell also carries the CPU time of all it ran before, which is not its own.
func (g *Group) Main(why string) Proc {
	best := g.Members[0]
	for _, p := range g.Members[1:] {
		if p.weight(why) > best.weight(why) {
			best = p
		}
	}
	return best
}

func (p Proc) weight(why string) uint64 {
	if why == "memory" {
		return uint64(p.MemMB)
	}
	return p.Ticks - min(p.Ticks, p.ChildTicks)
}

var reWord = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+:-]{0,59}$`)

// interpreters run a script: the script's name says more than theirs.
var interpreters = map[string]bool{"node": true, "python": true, "python3": true, "bash": true, "sh": true, "bun": true, "npx": true, "npm": true, "pnpm": true, "uv": true, "go": true, "docker": true}

// Label names a command without its flags or values: a full command line can hold a password
// or private text, and this is written to disk.
func Label(args []string) string {
	if len(args) == 0 {
		return "?"
	}
	name := filepath.Base(args[0])
	if !interpreters[name] {
		if !reWord.MatchString(name) {
			return "?"
		}
		return name
	}
	for _, a := range args[1:] {
		if a == "-c" || a == "-e" || a == "-lc" || a == "--eval" || a == "-" {
			return name + " (inline)"
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if b := filepath.Base(a); reWord.MatchString(b) {
			return name + " " + b
		}
		break
	}
	return name
}

// OffloadSSHTarget returns the PC's or MacBook's name when args is an ssh command connecting directly to it, or "" otherwise.
func OffloadSSHTarget(args []string) string {
	if len(args) < 2 || filepath.Base(args[0]) != "ssh" {
		return ""
	}
	skipNext := false
	for _, a := range args[1:] {
		if skipNext {
			skipNext = false
			continue
		}
		if a == "--" {
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			// Single-letter ssh options that consume the next argument (when passed separately).
			if len(a) == 2 && strings.ContainsRune("BbcDEeFIiJLlmOopQRSWw", rune(a[1])) {
				skipNext = true
			}
			continue
		}
		host := a
		if _, after, ok := strings.Cut(host, "@"); ok {
			host = after
		}
		for _, h := range append(poolconf.PCHosts(), poolconf.MacHost()) {
			if strings.EqualFold(host, h) {
				return h
			}
		}
		return ""
	}
	return ""
}

// Limits say when a command is heavy.
type Limits struct {
	Cores  float64
	Window int // samples in a row that the average covers
	MemMB  int
}

// DefaultLimits: more than one full core for 20 seconds, or more than 1.5 GB.
var DefaultLimits = Limits{Cores: 1.0, Window: 10, MemMB: 1536}

// Track remembers one command between looks.
type Track struct {
	samples    []sample
	Heavy      bool
	Why        string
	Peak       int     // MB
	Fastest    float64 // cores, over the window
	Seconds    float64 // CPU seconds since first seen
	lastTicks  uint64
	totalTicks uint64
	seen       bool
}

type sample struct {
	at    float64
	ticks uint64
}

const ticksPerSecond = 100

// Add takes a new look and says whether the command just became heavy.
func (t *Track) Add(at float64, ticks uint64, memMB int, l Limits) (became bool) {
	if !t.seen {
		t.lastTicks, t.seen = ticks, true
	} else if ticks >= t.lastTicks {
		t.totalTicks += ticks - t.lastTicks
		t.lastTicks = ticks
	} else {
		// A child that was never reaped takes its count with it, so the sum can drop.
		t.samples = nil
		t.lastTicks = ticks
	}
	t.samples = append(t.samples, sample{at, ticks})
	if len(t.samples) > l.Window+1 {
		t.samples = t.samples[1:]
	}
	t.Peak = max(t.Peak, memMB)
	t.Seconds = float64(t.totalTicks) / ticksPerSecond
	why := ""
	if len(t.samples) == l.Window+1 {
		a, b := t.samples[0], t.samples[l.Window]
		if b.at > a.at {
			cores := float64(b.ticks-a.ticks) / ticksPerSecond / (b.at - a.at)
			t.Fastest = max(t.Fastest, cores)
			if cores > l.Cores {
				why = "cpu"
			}
		}
	}
	if memMB > l.MemMB {
		why = "memory"
	}
	if why != "" && !t.Heavy {
		t.Heavy, t.Why = true, why
		return true
	}
	return false
}

// Mode reads the switch.
func Mode() string {
	home, _ := os.UserHomeDir()
	b, _ := os.ReadFile(filepath.Join(home, ".config/compute-gate/mode"))
	switch m := strings.TrimSpace(string(b)); m {
	case ModeEnforce, ModeOff:
		return m
	}
	return ModeRecord
}

// Allowed: labels in ~/.config/compute-gate/allow, one a line, are never limited.
func Allowed(label string) bool {
	home, _ := os.UserHomeDir()
	b, _ := os.ReadFile(filepath.Join(home, ".config/compute-gate/allow"))
	for line := range strings.Lines(string(b)) {
		if l := strings.TrimSpace(line); l != "" && l == label {
			return true
		}
	}
	return false
}
