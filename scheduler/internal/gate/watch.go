package gate

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	every       = 2 * time.Second
	sshMinWatch = 20 * time.Second
)

type watched struct {
	Track
	event          Event
	began          time.Time
	unit           string // set once it is limited
	fails          int
	lastChildTicks uint64
	gatedOffset    uint64
	childSeen      bool
	wasGated       bool
	main           Proc // what made it heavy, over its whole life
	sshSince       time.Time
	sshEvent       Event
	sshRecorded    bool
}

// Watch looks at the agents' processes until ctx ends.
func Watch(ctx context.Context) {
	known := map[string]*watched{}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		mode := Mode()
		if mode == ModeOff {
			clear(known)
		} else {
			look(known, Groups(ReadAll()), mode, time.Now())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func threadAndFolder(primary, fallback int) (string, string) {
	th := ThreadID(primary)
	if th == "" && fallback != primary {
		th = ThreadID(fallback)
	}
	fl := folder(primary)
	if fl == "" && fallback != primary {
		fl = folder(fallback)
	}
	return th, fl
}

func look(known map[string]*watched, groups map[string]*Group, mode string, now time.Time) {
	for key, g := range groups {
		w := known[key]
		if w == nil {
			w = &watched{began: now}
			known[key] = w
		}
		if !w.childSeen {
			w.lastChildTicks, w.childSeen = g.ChildTicks, true
		} else {
			if (g.HasGated || w.wasGated) && g.ChildTicks > w.lastChildTicks {
				w.gatedOffset += g.ChildTicks - w.lastChildTicks
			}
			w.lastChildTicks = g.ChildTicks
		}
		w.wasGated = g.HasGated
		netTicks := uint64(0)
		if g.Ticks > w.gatedOffset {
			netTicks = g.Ticks - w.gatedOffset
		}
		if w.Add(float64(now.UnixMilli())/1000, netTicks, g.MemMB, DefaultLimits) {
			b := g.Main(w.Why)
			th, fl := threadAndFolder(b.PID, g.Top.PID)
			if th == "" {
				if th = scopeThread(b.Cgroup); th == "" {
					th = scopeThread(g.Top.Cgroup)
				}
			}
			w.main = b
			w.event = Event{Key: key, Agent: g.Agent, Thread: th, Command: Label(b.Args), Folder: fl, Why: w.Why}
			if s := Label(g.Top.Args); s != w.event.Command {
				w.event.Started = s
			}
			w.event.Allowed = Allowed(w.event.Command)
			w.write("heavy", now, "")
		} else if w.Heavy {
			// The part that weighs most can come later, or end before the rest.
			if b := g.Main(w.Why); b.weight(w.Why) > w.main.weight(w.Why) {
				w.main = b
				w.event.Command = Label(b.Args)
				w.event.Allowed = Allowed(w.event.Command)
			}
		}
		// Also record direct ssh to the PC or MacBook that stays open over 20 s (record-only, never cgroup-limited).
		var sshProc *Proc
		var sshTarget string
		for i := range g.Members {
			if target := OffloadSSHTarget(g.Members[i].Args); target != "" {
				sshProc = &g.Members[i]
				sshTarget = target
				break
			}
		}
		if sshProc != nil {
			if w.sshSince.IsZero() {
				w.sshSince = now
			}
			if !w.sshRecorded && now.Sub(w.sshSince) >= sshMinWatch {
				th, fl := threadAndFolder(sshProc.PID, g.Top.PID)
				w.sshEvent = Event{Key: key, Agent: g.Agent, Thread: th, Command: "ssh " + sshTarget, Folder: fl, Why: "ssh"}
				if s := Label(g.Top.Args); s != w.sshEvent.Command && s != "ssh" {
					w.sshEvent.Started = s
				}
				w.sshRecorded = true
				w.writeSSH(now)
			}
		} else if !w.sshRecorded {
			w.sshSince = time.Time{}
		}
		if w.Heavy && mode == ModeEnforce && !w.event.Allowed && w.fails < 3 {
			w.limit(g, now)
		}
	}
	for key, w := range known {
		if groups[key] == nil {
			if w.Heavy {
				w.write("ended", now, "")
			}
			if w.sshRecorded {
				w.writeSSH(now)
			}
			delete(known, key)
		}
	}
}

func (w *watched) writeSSH(now time.Time) {
	e := w.sshEvent
	e.Kind = "ssh"
	e.RunSec = int(now.Sub(w.sshSince).Seconds())
	if err := Record(e); err != nil {
		fmt.Println("cannot write the record:", err)
	}
}

func (w *watched) write(kind string, now time.Time, note string) {
	e := w.event
	e.Kind, e.Note = kind, note
	e.Cores, e.MemMB = float64(int(w.Fastest*10))/10, w.Peak
	e.CPUSec, e.RunSec = int(w.Seconds), int(now.Sub(w.began).Seconds())
	if err := Record(e); err != nil {
		fmt.Println("cannot write the record:", err)
	}
}

func (w *watched) limit(g *Group, now time.Time) {
	var pids []int
	for _, p := range g.Members {
		if !strings.Contains(p.Cgroup, "/"+slice+"/") {
			pids = append(pids, p.PID)
		}
	}
	if len(pids) == 0 {
		return
	}
	isNew := w.unit == ""
	unit := "compute-ungated-" + g.Key + ".scope"
	if err := Limit(unit, pids, isNew); err != nil {
		// Often a process that ended in between. The next look tries again.
		if w.fails++; w.fails == 3 {
			w.write("error", now, err.Error())
		}
		return
	}
	w.unit, w.fails = unit, 0
	if isNew {
		told := false
		for _, p := range []Proc{g.Main(w.Why), g.Top} {
			if told = Tell(p.PID, Message); told {
				break
			}
		}
		w.write("limited", now, fmt.Sprintf("told=%t", told))
	}
}

// Message is what the agent sees in its command's output.
const Message = "compute-gate: this command is heavy and skipped the compute gate, so it now runs very slowly (1 CPU core and 1.5 GB, shared). Stop it and start it again as: compute run -- <command>. Help: compute --help"
