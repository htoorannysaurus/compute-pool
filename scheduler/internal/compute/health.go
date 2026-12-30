package compute

import (
	"compute-pool/internal/poolconf"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// StartHealthLoop launches the unified 20s health loop tracking every machine:
// - Home server (/proc/loadavg, /proc/meminfo) every 20s
// - Colab warm state, 503 cooldown files, and live nvidia-smi VRAM (via existing cm-* sockets only) every 20s
// - Windows PC & MacBook Pro (local tailscale check first, SSH probe at most every 60s)
func (d *Daemon) StartHealthLoop() {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		var lastHomeProbe time.Time
		d.probeLocalServer()
		d.probeColabNodes()
		d.probeHomeMachines()
		lastHomeProbe = time.Now()

		tick := time.NewTicker(20 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-d.stop:
				return
			case <-tick.C:
				d.probeLocalServer()
				d.probeColabNodes()
				if time.Since(lastHomeProbe) >= 55*time.Second {
					d.probeHomeMachines()
					lastHomeProbe = time.Now()
				}
			}
		}
	}()
}

func (d *Daemon) probeLocalServer() {
	var load1 float64
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) >= 1 {
			load1, _ = strconv.ParseFloat(fields[0], 64)
		}
	}
	var availGB float64
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "MemAvailable:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					kb, _ := strconv.ParseFloat(fields[1], 64)
					availGB = kb / 1048576.0
				}
				break
			}
		}
	}
	online := true
	d.UpdateNodeTelemetry("server", func(n *NodeLive) {
		n.Online = &online
		n.Warm = true
		n.Load1 = &load1
		n.RAMGBFree = round1(availGB)
		// Hysteresis: drain below 2.5 GB available RAM, recover at 3.0 GB.
		if availGB > 0 && availGB < 2.5 {
			n.State = NodeDraining
			n.Reason = "low_ram"
		} else if n.State == NodeDraining && n.Reason == "low_ram" && availGB >= 3.0 {
			n.State = NodeReady
			n.Reason = ""
		} else if n.Reason == "" || n.Reason == "low_ram" {
			n.State = NodeReady
			n.Reason = ""
		}
	})
}

// HomeProbeResult mirrors the JSON emitted by home_read.py for the PC or MacBook.
type HomeProbeResult struct {
	Online    bool      `json:"online"`
	MemUsed   float64   `json:"mem_used"`
	MemTotal  float64   `json:"mem_total"`
	Gaming    bool      `json:"gaming"`
	Load      []float64 `json:"load"`
	OnBattery bool      `json:"on_battery"`
	CPUPct    int       `json:"cpu_pct"`
	VMCPUs    int       `json:"vm_cpus"`
	VMName    string    `json:"vm_name"`
}

// ApplyHomeProbe updates a home machine's live telemetry and adjusts PC CPUsTotal for any live VM.
// Offline, asleep, no VM (vm_cpus=0), and a running game always restore CPUsTotal to the full spec.
func (d *Daemon) ApplyHomeProbe(host string, res HomeProbeResult) {
	specCPUs := d.specs[host].CPUsTotal
	d.UpdateNodeTelemetry(host, func(n *NodeLive) {
		on := res.Online
		n.Online = &on
		n.Warm = on
		n.Gaming = res.Gaming
		n.OnBattery = res.OnBattery
		n.CPUPct = res.CPUPct
		if len(res.Load) > 0 {
			l := res.Load[0]
			n.Load1 = &l
		}
		if res.MemTotal > 0 {
			n.RAMGBFree = round1(max(0, res.MemTotal-res.MemUsed))
		}
		if !on {
			n.VMCPUs = 0
			n.VMName = ""
			n.CPUsTotal = specCPUs
			n.State = NodeDown
			if host == "mac" {
				n.Reason = "asleep"
			} else {
				n.Reason = "offline"
			}
		} else if host == "pc" && res.Gaming {
			n.VMCPUs = 0
			n.VMName = ""
			n.CPUsTotal = specCPUs
			n.State = NodeDraining
			n.Reason = "gaming"
		} else {
			vm := max(0, min(res.VMCPUs, specCPUs))
			n.VMCPUs = vm
			if vm > 0 {
				n.VMName = res.VMName
			} else {
				n.VMName = ""
			}
			n.CPUsTotal = max(0, specCPUs-vm)
			n.State = NodeReady
			n.Reason = ""
		}
	})
}

func (d *Daemon) probeHomeMachine(host string) {
	if d.nodes[host] == nil {
		return // not in nodes.json
	}
	home, _ := os.UserHomeDir()
	probeScript := poolconf.Get("HOME_PROBE", filepath.Join(home, "compute-pool", "dashboard", "home_read.py"))
	if _, err := os.Stat(probeScript); err != nil {
		d.ApplyHomeProbe(host, HomeProbeResult{}) // nobody can look, so nothing is sent there
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	cmd := exec.CommandContext(ctx, "python3", probeScript, host)
	out, err := cmd.Output()
	cancel()
	if err != nil {
		return
	}
	var res HomeProbeResult
	if json.Unmarshal(out, &res) != nil {
		return
	}
	d.ApplyHomeProbe(host, res)
}

func (d *Daemon) probeHomeMachines() {
	for _, host := range []string{"pc", "mac"} {
		d.probeHomeMachine(host)
	}
}

func (d *Daemon) probeColabNodes() {
	home, _ := os.UserHomeDir()
	cacheDir := filepath.Join(home, ".cache", "colab-remote")
	sshCfg := filepath.Join(poolconf.ColabDir(), "ssh_config")
	now := float64(time.Now().Unix())

	liveSet := readLiveBoxes(cacheDir) // nil when the list is missing or old

	colabIDs := []string{"pool-cpu-1", "pool-cpu2-1", "pool-l4-1"}
	for _, id := range colabIDs {
		box := id // the runtime behind this entry
		if id == "pool-l4-1" {
			box = liveGPUBox(cacheDir, liveSet)
		}
		cmSock := filepath.Join(cacheDir, "cm-"+box)
		_, sockExists := os.Stat(cmSock)
		starting := isFileLocked(filepath.Join(cacheDir, box+".start.lock"))
		warm := sockExists == nil && !starting
		if !warm && !starting {
			warm = liveSet[box]
		}
		if !warm && !starting {
			warm = boxStateWarm(filepath.Join(cacheDir, box+".json"), id, now)
		}

		// Non-intrusive live telemetry ONLY if an existing ControlMaster socket is open!
		var load1 *float64
		var ramFree float64
		var vramFree *float64
		if sockExists == nil {
			l, rf, vf := probeColabViaControlSocket(sshCfg, box, id == "pool-l4-1")
			load1, ramFree, vramFree = l, rf, vf
		}

		d.UpdateNodeTelemetry(id, func(n *NodeLive) {
			n.Warm = warm
			on := warm
			n.Online = &on
			if load1 != nil {
				n.Load1 = load1
			}
			if ramFree > 0 {
				n.RAMGBFree = round1(ramFree)
			}
			if vramFree != nil {
				v := round1(*vramFree)
				n.VRAMGBFree = &v
			} else if !warm {
				n.VRAMGBFree = nil
			}
			// A refused L4 does not close the entry: colab-run tries the other GPUs itself. A job that still came back
			// with a 503 does (Record503), and UpdateNodeTelemetry keeps that cooldown.
			if n.Reason == "503" {
				n.State = NodeReady
				n.Reason = ""
				n.CooldownTil = 0
			} else if n.Reason == "" || n.Reason == "idle" {
				n.State = NodeReady
				n.Reason = ""
			}
		})
	}
}

// readLiveBoxes returns the runtimes colab-run last saw up on the primary account, or nil if that list is over 3 minutes old.
func readLiveBoxes(cacheDir string) map[string]bool {
	path := filepath.Join(cacheDir, "live-primary.json")
	st, err := os.Stat(path)
	if err != nil || time.Since(st.ModTime()) > 3*time.Minute {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f struct {
		Live []string `json:"live"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	set := make(map[string]bool, len(f.Live))
	for _, id := range f.Live {
		set[id] = true
	}
	return set
}

// liveGPUBox names the GPU runtime that is up (colab-run's chain order), or the L4 when none is.
func liveGPUBox(cacheDir string, live map[string]bool) string {
	for _, box := range []string{"pool-l4-1", "pool-h100-1", "pool-g4-1", "pool-a100-1"} {
		if live[box] {
			return box
		}
		if live == nil {
			if _, err := os.Stat(filepath.Join(cacheDir, "cm-"+box)); err == nil {
				return box
			}
		}
	}
	return "pool-l4-1"
}

func boxStateWarm(path, id string, now float64) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var st struct {
		LastUsed float64 `json:"last_used"`
		Started  float64 `json:"started"`
	}
	if json.Unmarshal(raw, &st) != nil || st.LastUsed <= 0 {
		return false
	}
	keep := 14400.0
	if id == "pool-cpu2-1" {
		keep = 3600.0
	}
	return (now-st.LastUsed) <= keep && (now-st.Started) <= 82800
}

func probeColabViaControlSocket(sshCfg, box string, wantGPU bool) (load1 *float64, ramFreeGB float64, vramFreeGB *float64) {
	remoteCmd := "cat /proc/loadavg; awk '/^MemAvailable:/ {print $2}' /proc/meminfo"
	if wantGPU {
		remoteCmd += "; nvidia-smi --query-gpu=memory.free --format=csv,noheader,nounits 2>/dev/null | head -n1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh",
		"-F", sshCfg,
		"-o", "ControlMaster=no",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=3",
		box, remoteCmd,
	)
	out, err := cmd.Output()
	if err != nil {
		return nil, 0, nil
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) >= 1 {
		fields := strings.Fields(lines[0])
		if len(fields) >= 1 {
			if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
				load1 = &v
			}
		}
	}
	if len(lines) >= 2 {
		if kb, err := strconv.ParseFloat(strings.TrimSpace(lines[1]), 64); err == nil {
			ramFreeGB = kb / 1048576.0
		}
	}
	if wantGPU && len(lines) >= 3 {
		if mb, err := strconv.ParseFloat(strings.TrimSpace(lines[2]), 64); err == nil {
			gb := mb / 1024.0
			vramFreeGB = &gb
		}
	}
	return load1, ramFreeGB, vramFreeGB
}

func isFileLocked(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10.0
}
