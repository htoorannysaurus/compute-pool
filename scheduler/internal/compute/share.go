package compute

import (
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// How the machines are shared: what stays free on the home server, how many heavy jobs fit on a Colab CPU, whose turn it is.

const (
	serverShared   = 8   // of the home server's 12 cores; the rest stays free for its services
	serverSpareRAM = 4.5 // GB that must be free before a job that could run elsewhere comes to the server
	heavyBooks     = 6   // a Colab CPU has 4 real cores (8 threads): two heavy jobs there take 3 to 4 times as long, so one plus a small one
)

// IsHeavy: a Python or Blender job with real thread use. Tests and builds wait on files a lot and share a machine well.
func IsHeavy(args []string, cpus int) bool {
	if len(args) == 0 || cpus < 3 {
		return false
	}
	name := filepath.Base(args[0])
	return name == "blender" || strings.HasPrefix(name, "python") && !slices.Contains(args, "pytest")
}

// bookedCPUs is what a job takes off a machine's count, which can be more than the threads it is told to use.
func (d *Daemon) bookedCPUs(sp NodeSpec, entry *leaseEntry) int {
	c := d.effectiveCPUs(sp, entry)
	if sp.Kind == "colab-cpu" && entry.heavy {
		return max(c, heavyBooks)
	}
	if sp.ID == "mac" && !entry.homeOK && !entry.macShared {
		return sp.CPUsTotal // a build has the Mac to itself; only shared and browser jobs run two at a time
	}
	return c
}

// serverFullLocked says why the home server should not take the job now, or "". overflow: another machine is preferred for it.
func (d *Daemon) serverFullLocked(n *NodeLive, cpus int, overflow bool) string {
	if n.SlotsUsed > 0 && n.CPUsUsed+cpus > serverShared {
		return "server keeps its last cores free"
	}
	if !overflow {
		return ""
	}
	if n.RAMGBFree > 0 && n.RAMGBFree < serverSpareRAM {
		return "server is short of memory for extra jobs"
	}
	for _, e := range d.active {
		if e.job.NodeID == "server" && e.overflow {
			return "server already helps with one job"
		}
	}
	return ""
}

// sortByTurnLocked puts the queue in order: background last; then the project that holds the fewest cores now;
// inside a project by priority, then first come first served.
func (d *Daemon) sortByTurnLocked() {
	held := map[string]int{}
	for _, e := range d.active {
		held[e.job.Project] += e.booked
	}
	later := func(e *leaseEntry) int {
		if NormalizePriority(e.job.Priority) == PrioBackground {
			return 1
		}
		return 0
	}
	sort.SliceStable(d.queue, func(i, j int) bool {
		a, b := d.queue[i], d.queue[j]
		if x, y := later(a), later(b); x != y {
			return x < y
		}
		if x, y := held[a.job.Project], held[b.job.Project]; x != y {
			return x < y
		}
		if x, y := PriorityRank(a.job.Priority), PriorityRank(b.job.Priority); x != y {
			return x < y
		}
		return a.job.QueuedAt < b.job.QueuedAt
	})
}

// restHome keeps the PC or Mac from getting the next shared job for a moment, after one could not start or was killed: its
// place there opens a few seconds later than the lease here.
func (d *Daemon) restHome(node string, dur time.Duration) {
	if !slices.Contains(homeNodes, node) {
		return
	}
	d.mu.Lock()
	d.homeRest[node] = nowSec() + dur.Seconds()
	d.mu.Unlock()
	time.AfterFunc(dur+100*time.Millisecond, func() {
		select {
		case <-d.stop:
			return
		default:
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		d.scheduleLocked()
	})
}
