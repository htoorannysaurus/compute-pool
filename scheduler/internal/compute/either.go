package compute

import (
	"fmt"
	"slices"
)

// Jobs sent with --either can run on a GPU or on processors. The GPU goes first; a processor machine takes one only when
// it should be done well inside the job's time limit there.

const (
	defaultLimitMin = 60  // the limit to plan with when the job names none
	limitShare      = 0.8 // plan to use at most this much of it
)

// pickEitherLocked tries the GPU, then the processor machines that are fast enough. onCPU: the job runs without a GPU.
func (d *Daemon) pickEitherLocked(entry *leaseEntry) (node, why string, onCPU bool) {
	if node, why = d.pickNodeLocked(entry); node != "" {
		return node, why, false
	}
	speeds := d.store.Speeds(entry.key)
	cpu := *entry
	cpu.job.ReqVRAMGB = 0
	cpu.nodeHint = "colab-cpu"
	cpu.needs = slices.DeleteFunc(slices.Clone(entry.needs), func(n string) bool { return n == "gpu" })
	cpu.exclude = slices.Clone(entry.exclude)
	for _, id := range append(slices.Clone(homeNodes), "pool-cpu-1", "pool-cpu2-1") {
		if slow := d.tooSlowLocked(entry, id, speeds[id]); slow != "" {
			cpu.exclude = append(cpu.exclude, id)
			why += "; " + slow
		}
	}
	if n, _ := d.pickNodeLocked(&cpu); n != "" {
		return n, "placed on " + n + " (no GPU spot free)", true
	}
	return "", why, false
}

// tooSlowLocked says why a machine should not take the job, or "". With no speed known yet, one job of this kind at a
// time may try the machine; the others wait for what it shows.
func (d *Daemon) tooSlowLocked(entry *leaseEntry, id string, itemS float64) string {
	if itemS <= 0 {
		for _, e := range d.active {
			if e.key == entry.key && e.job.NodeID == id {
				return "trying its speed on " + id + " first"
			}
		}
		return ""
	}
	limit := entry.timeoutMin
	if limit <= 0 {
		limit = defaultLimitMin
	}
	need := itemS * float64(max(entry.items, 1)) / 60
	if need > float64(limit)*limitShare {
		return fmt.Sprintf("%s would need about %.0f of its %d min", id, need, limit)
	}
	return ""
}

// learnSpeed keeps what a finished or cut-off run showed about this machine.
func (d *Daemon) learnSpeed(entry *leaseEntry, exitCode int) {
	if entry.items <= 0 || entry.job.StartedAt == nil || (exitCode != 0 && exitCode != TimedOut) {
		return
	}
	_ = d.store.RecordSpeed(entry.key, entry.job.NodeID, (nowSec()-*entry.job.StartedAt)/float64(entry.items), exitCode == TimedOut)
}

// TimedOut is the exit code of a job stopped by its own time limit.
const TimedOut = 124
