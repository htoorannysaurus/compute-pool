package compute

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Agents say what a job needs; computed picks the machine. This file decides when a processor job may also run on your
// PC or MacBook, and tells agents how much room there is.

// homeNodes are your own computers, in the order they are tried.
var homeNodes = []string{"mac", "pc"}

// HomeNotTaken is cpu-offload's exit code for "this machine could not take the job".
const HomeNotTaken = 97

func isColabCPU(id string) bool {
	return id == "colab-cpu" || id == "pool-cpu-1" || id == "pool-cpu2-1"
}

// homePrefix is where files must be: cpu-offload only translates paths under the home folder.
var homePrefix = func() string { h, _ := os.UserHomeDir(); return h + "/" }()

// HomeEligible reports whether a job can run on the PC or MacBook as it stands: a Python script with everything it reads
// listed in --in. The copy there holds nothing else, so an unlisted file that exists here rules the job out.
func HomeEligible(cwd string, args, inPaths, outDirs []string) (bool, string) {
	if len(inPaths) == 0 {
		return false, "no --in"
	}
	if len(args) < 2 {
		return false, "not a Python script"
	}
	switch args[0] {
	case "python", "python3", "python3.13":
	default:
		return false, "not a Python script"
	}
	full := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		return filepath.Clean(p)
	}
	var listed []string
	for _, p := range append(slices.Clone(inPaths), outDirs...) {
		listed = append(listed, full(p))
	}
	for _, p := range append(slices.Clone(listed), full(".")+"/") {
		if !strings.HasPrefix(p, homePrefix) {
			return false, p + " is outside the home folder"
		}
	}
	under := func(p, d string) bool { return p == d || strings.HasPrefix(p, strings.TrimSuffix(d, "/")+"/") }
	// covered: listed, or a parent folder of something listed (scripts keep a ROOT and build paths from it).
	covered := func(p string) bool {
		return slices.ContainsFunc(listed, func(d string) bool { return under(p, d) || under(d, p) })
	}
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }

	script := ""
	for _, a := range args[1:] {
		if script == "" && !strings.HasPrefix(a, "-") {
			script = full(a)
			if st, err := os.Stat(script); err != nil || st.IsDir() || !slices.ContainsFunc(listed, func(d string) bool { return under(script, d) }) {
				return false, "the script is not in --in"
			}
			continue
		}
		if script == "" {
			return false, "not a plain script" // python3 -c, -m, -
		}
		if _, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(a, "-") {
			a = v
		}
		if a == "" || strings.HasPrefix(a, "-") {
			continue
		}
		if p := full(a); strings.HasPrefix(a, "/") && !strings.HasPrefix(a, homePrefix) {
			return false, "uses " + a
		} else if exists(p) && !covered(p) {
			return false, a + " is not in --in"
		}
	}
	if script == "" {
		return false, "not a Python script"
	}

	// The scripts themselves: listed .py files, and the ones beside the script when its folder is listed.
	scripts := []string{script}
	for _, p := range listed {
		if strings.HasSuffix(p, ".py") {
			scripts = append(scripts, p)
		} else if beside, err := filepath.Glob(filepath.Join(p, "*.py")); err == nil {
			scripts = append(scripts, beside...)
		}
	}
	slices.Sort(scripts)
	for _, s := range slices.Compact(scripts) {
		raw, err := os.ReadFile(s)
		if err != nil {
			continue
		}
		for _, p := range regexp.MustCompile(regexp.QuoteMeta(homePrefix)+`[\w.+@%/-]+`).FindAllString(string(raw), -1) {
			p = filepath.Clean(strings.TrimRight(p, "."))
			if exists(p) && !covered(p) {
				return false, filepath.Base(s) + " reads " + p + ", which is not in --in"
			}
		}
	}
	return true, ""
}

// cpuOrder lists the machines for a processor job. Your own computers go first when the job can run there: they cost
// no units and are often faster than a Colab CPU. Among the Colab ones, the machine named with
// --on goes first when it has room.
func (d *Daemon) cpuOrder(entry *leaseEntry) []string {
	colab := d.balancedColabCPUs()
	if h := entry.nodeHint; isColabCPU(h) && h != "colab-cpu" && colab[0] != h {
		n, sp := d.nodes[h], d.specs[h]
		first := d.nodes[colab[0]]
		if n != nil && first != nil && n.State == NodeReady && (n.Warm || !first.Warm) && (n.SlotsUsed == 0 || n.CPUsUsed+d.bookedCPUs(sp, entry) <= n.CPUsTotal) {
			colab = []string{h, colab[0]}
		}
	}
	if !entry.homeOK {
		return colab
	}
	return append(slices.Clone(homeNodes), colab...)
}

// homeBusy says why your own computer should not get a shared job now, or "".
func homeBusy(n *NodeLive) string {
	switch {
	case n.OnBattery:
		return "on battery"
	case n.RAMGBFree > 0 && n.RAMGBFree < 8:
		return fmt.Sprintf("only %.0f GB memory free", n.RAMGBFree)
	case n.Load1 != nil && *n.Load1 > 6+float64(n.CPUsUsed), n.CPUPct > 50:
		return "busy"
	}
	return ""
}

// Room is what one machine can still take.
type Room struct {
	Node  string `json:"node"`
	Label string `json:"label"`
	Jobs  int    `json:"jobs"` // more jobs of the usual size (4 threads)
	Why   string `json:"why,omitempty"`
}

// RoomOf works out the spare room per machine from a status reply.
func RoomOf(nodes []NodeLive) []Room {
	var out []Room
	for i := range nodes {
		n := &nodes[i]
		r := Room{Node: n.ID, Label: n.Label}
		free := n.CPUsTotal - n.CPUsUsed
		if n.Kind == "server" {
			free = min(free, serverShared-n.CPUsUsed)
		}
		r.Jobs = max(0, min(n.SlotsTotal-n.SlotsUsed, free/4))
		if n.Kind == "pc" || n.Kind == "mac" {
			r.Jobs = max(0, n.SlotsTotal-n.SlotsUsed)
			if n.SlotsUsed > 0 {
				r.Jobs = min(r.Jobs, free/4)
			}
			if r.Why = homeBusy(n); r.Why != "" && r.Jobs > 0 {
				r.Jobs = 0
			}
		}
		if n.State != NodeReady {
			r.Jobs, r.Why = 0, n.Reason
			if r.Why == "" {
				r.Why = n.State
			}
		} else if r.Jobs == 0 && r.Why == "" {
			r.Why = "full"
		}
		out = append(out, r)
	}
	return out
}

// RoomLine is the one line agents see when a job is placed or waits.
func RoomLine(nodes []NodeLive, waiting int) string {
	var parts []string
	for _, r := range RoomOf(nodes) {
		s := fmt.Sprintf("%s %d", r.Label, r.Jobs)
		if r.Jobs == 0 {
			s = r.Label + " " + r.Why
		}
		parts = append(parts, s)
	}
	return fmt.Sprintf("room for more jobs: %s; %d waiting", strings.Join(parts, ", "), waiting)
}

// IsLocalPython: the command is a Python script that lies on this server.
func IsLocalPython(cwd string, args []string) bool {
	if len(args) < 2 || !strings.HasPrefix(filepath.Base(args[0]), "python") {
		return false
	}
	p := args[1]
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
