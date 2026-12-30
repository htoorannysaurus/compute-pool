// Command compute-gate watches for agents' heavy work that did not go through `compute`.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"compute-pool/internal/gate"
)

const usage = `compute-gate report [hours]        what skipped the gate (24 hours)
compute-gate mode                  show the mode
compute-gate mode record|enforce|off
compute-gate watch                 the service
compute-gate door NAME [WORD]      used by colab-run and other launchers`

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"report"}
	}
	switch args[0] {
	case "watch":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		gate.Watch(ctx)
	case "door":
		door(args[1:])
	case "mode":
		if len(args) > 1 {
			setMode(args[1])
		}
		fmt.Println(gate.Mode())
	case "report":
		hours := 24.0
		if len(args) > 1 {
			h, err := strconv.ParseFloat(args[1], 64)
			if err != nil || h <= 0 {
				fail("hours must be a number above 0")
			}
			hours = h
		}
		report(time.Now().Add(-time.Duration(hours * float64(time.Hour))))
	default:
		fmt.Println(usage)
		if args[0] != "help" && args[0] != "--help" && args[0] != "-h" {
			os.Exit(2)
		}
	}
}

func fail(s string) { fmt.Fprintln(os.Stderr, "compute-gate:", s); os.Exit(2) }

func setMode(m string) {
	if m != gate.ModeRecord && m != gate.ModeEnforce && m != gate.ModeOff {
		fail("mode is record, enforce or off")
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".config/compute-gate")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fail(err.Error())
	}
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(m+"\n"), 0o644); err != nil {
		fail(err.Error())
	}
}

// door exits 3 when the caller must refuse, and 0 for everything else, its own errors included.
func door(args []string) {
	if len(args) == 0 || gate.Mode() == gate.ModeOff {
		return
	}
	agent, gated := gate.Origin(os.Getppid())
	if agent == "" || gated {
		return
	}
	cwd, _ := os.Getwd()
	base := gate.Label([]string{args[0]})
	name := base
	if len(args) > 1 {
		name = base + " " + gate.Label(args[1:2])
	}
	allowed := gate.Allowed(name) || gate.Allowed(base)
	_ = gate.Record(gate.Event{Kind: "door", Agent: agent, Thread: os.Getenv("COMPUTE_CHAT_ID"), Command: name, Folder: filepath.Base(cwd), Allowed: allowed})
	if gate.Mode() == gate.ModeEnforce && !allowed {
		fmt.Fprintf(os.Stderr, "%s: agents start jobs through the gate: compute run -- <command> (compute --help)\n", base)
		os.Exit(3)
	}
}

type row struct {
	gate.Event
	times int
	chats map[string]bool
}

func report(since time.Time) {
	files := gate.RecordFiles()
	if len(files) == 0 {
		fmt.Println("mode:", gate.Mode(), "- nothing recorded yet")
		return
	}
	runs := map[string]gate.Event{}  // a run's last line has its totals
	sshes := map[string]gate.Event{} // direct ssh to PC/Mac >20s
	var doors []gate.Event
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			fail(err.Error())
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var e gate.Event
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			if at, err := time.Parse(time.RFC3339, e.At); err != nil || at.Before(since) {
				continue
			}
			switch e.Kind {
			case "door":
				doors = append(doors, e)
			case "ssh":
				sshes[e.Key] = e
			default:
				runs[e.Key] = e
			}
		}
		f.Close()
	}
	heavy := make([]gate.Event, 0, len(runs))
	for _, e := range runs {
		heavy = append(heavy, e)
	}
	sshList := make([]gate.Event, 0, len(sshes))
	for _, e := range sshes {
		sshList = append(sshList, e)
	}
	fmt.Printf("mode: %s, since %s\n\n", gate.Mode(), since.Format("Jan 2 3:04 PM"))
	fmt.Printf("Heavy work outside the gate: %d\n", len(heavy))
	for _, r := range group(heavy) {
		fmt.Printf("  %3dx  %-7s %-28s %-24s up to %.1f cores, %d MB, longest %ds, %d chats\n", r.times, r.Agent, r.Command, r.Folder, r.Cores, r.MemMB, r.RunSec, len(r.chats))
	}
	fmt.Printf("\nOlder commands used directly: %d\n", len(doors))
	for _, r := range group(doors) {
		fmt.Printf("  %3dx  %-7s %-28s %-24s %d chats\n", r.times, r.Agent, r.Command, r.Folder, len(r.chats))
	}
	if len(sshList) > 0 {
		fmt.Printf("\nDirect ssh to PC/Mac (>20s): %d\n", len(sshList))
		for _, r := range group(sshList) {
			fmt.Printf("  %3dx  %-7s %-28s %-24s longest %ds, %d chats\n", r.times, r.Agent, r.Command, r.Folder, r.RunSec, len(r.chats))
		}
	}
}

func group(events []gate.Event) []*row {
	by := map[string]*row{}
	for _, e := range events {
		k := e.Agent + "\x00" + e.Command + "\x00" + e.Folder
		r := by[k]
		if r == nil {
			r = &row{Event: e, chats: map[string]bool{}}
			by[k] = r
		}
		r.times++
		r.chats[e.Thread] = true
		r.Cores, r.MemMB, r.RunSec = max(r.Cores, e.Cores), max(r.MemMB, e.MemMB), max(r.RunSec, e.RunSec)
	}
	out := make([]*row, 0, len(by))
	for _, r := range by {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *row) int { return cmp.Compare(b.times, a.times) })
	return out
}
