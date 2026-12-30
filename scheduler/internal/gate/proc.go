package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func keyOf(p Proc) string { return fmt.Sprintf("%d-%d", p.PID, p.Start) }

// ReadProc reads one process, ok=false when it is gone or not ours.
func ReadProc(pid int) (p Proc, ok bool) {
	var buf [4096]byte
	return readProcBuf(pid, buf[:])
}

func readProcBuf(pid int, buf []byte) (p Proc, ok bool) {
	dir := "/proc/" + strconv.Itoa(pid)
	b, good := readSmall(dir+"/stat", buf)
	if !good {
		return p, false
	}
	// The name is in brackets and may hold spaces and brackets itself.
	open, end := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return p, false
	}
	f := strings.Fields(string(b[end+1:]))
	if len(f) < 22 {
		return p, false
	}
	num := func(i int) uint64 { n, _ := strconv.ParseUint(f[i], 10, 64); return n }
	childTicks := num(13) + num(14)
	p = Proc{PID: pid, PPID: int(num(1)), Comm: string(b[open+1 : end]),
		Ticks: num(11) + num(12) + childTicks, ChildTicks: childTicks, Start: num(19)}
	if b, good := readSmall(dir+"/cgroup", buf); good {
		p.Cgroup = strings.TrimSpace(strings.TrimPrefix(string(b), "0::"))
	}
	if b, good := readSmall(dir+"/cmdline", buf); good && len(b) > 0 {
		p.Args = strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
		p.Args = splitTitle(p.Args)
	}
	if b, good := readSmall(dir+"/statm", buf); good {
		if m := strings.Fields(string(b)); len(m) > 2 {
			res, _ := strconv.Atoi(m[1])
			shared, _ := strconv.Atoi(m[2])
			if res > shared {
				p.MemMB = (res - shared) * os.Getpagesize() >> 20
			}
		}
	}
	return p, true
}

// splitTitle: Chrome writes its whole command line into one word, and its environment is gone.
func splitTitle(args []string) []string {
	if len(args) > 0 && strings.Contains(args[0], " --") {
		return strings.Fields(strings.Join(args, " "))
	}
	return args
}

// scopeThread finds the chat through the other processes in the same scope.
func scopeThread(cgroup string) string {
	if !inAgentSlice(cgroup) {
		return ""
	}
	b, _ := os.ReadFile("/sys/fs/cgroup" + cgroup + "/cgroup.procs")
	for _, f := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(f); err == nil {
			if id := ThreadID(pid); id != "" {
				return id
			}
		}
	}
	return ""
}

// ReadAll reads every process of this user.
func ReadAll() map[int]Proc {
	out := map[int]Proc{}
	d, err := os.Open("/proc")
	if err != nil {
		return out
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return out
	}
	uid := os.Getuid()
	var buf [4096]byte
	for _, name := range names {
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		if !ownedBy("/proc/"+name, uid) {
			continue
		}
		if p, ok := readProcBuf(pid, buf[:]); ok {
			out[pid] = p
		}
	}
	return out
}

// ThreadID is the chat a process belongs to, when your agent app sets COMPUTE_CHAT_ID. Only this one variable is read out.
func ThreadID(pid int) string {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	for v := range bytes.SplitSeq(b, []byte{0}) {
		if id, ok := bytes.CutPrefix(v, []byte("COMPUTE_CHAT_ID=")); ok {
			return string(id)
		}
	}
	return ""
}

func folder(pid int) string {
	d, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
	if err != nil {
		return ""
	}
	return filepath.Base(d)
}

// Event is one line of the record.
type Event struct {
	At      string  `json:"at"`
	Kind    string  `json:"kind"` // heavy (just became so), ended, door, ssh, limited, error
	Key     string  `json:"key,omitempty"`
	Mode    string  `json:"mode"`
	Agent   string  `json:"agent,omitempty"`
	Thread  string  `json:"thread,omitempty"`
	Command string  `json:"command,omitempty"`
	Started string  `json:"started,omitempty"` // the top command, when it differs
	Folder  string  `json:"folder,omitempty"`
	Why     string  `json:"why,omitempty"`
	Cores   float64 `json:"cores,omitempty"`
	MemMB   int     `json:"mem_mb,omitempty"`
	CPUSec  int     `json:"cpu_sec,omitempty"`
	RunSec  int     `json:"run_sec,omitempty"`
	Allowed bool    `json:"allowed,omitempty"`
	Note    string  `json:"note,omitempty"`
}

// RecordPath is the record; a variable so tests write elsewhere.
var RecordPath = func() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local/state/compute-gate/events.jsonl")
}

// MaxRecordBytes bounds the record size. Once events.jsonl reaches this size it is rotated
// to events.jsonl.1 (overwriting any previous backup), keeping total disk use under 2x this limit.
var MaxRecordBytes int64 = 2 << 20

// RecordFiles returns existing record files in chronological order (rotated backup first, then current).
func RecordFiles() []string {
	path := RecordPath()
	var out []string
	for _, p := range []string{path + ".1", path} {
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// Record appends one line, rotating events.jsonl to events.jsonl.1 once it reaches MaxRecordBytes.
func Record(e Event) error {
	e.At, e.Mode = time.Now().Format(time.RFC3339), Mode()
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	path := RecordPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		lockFile(lf)
		defer func() {
			unlockFile(lf)
			lf.Close()
		}()
	}
	if MaxRecordBytes > 0 {
		if st, err := os.Stat(path); err == nil && st.Size() >= MaxRecordBytes {
			_ = os.Rename(path, path+".1")
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// Origin follows a process up to the agent that started it. gated: a `compute` is in between.
func Origin(pid int) (agent string, gated bool) {
	inSlice := false
	for range 200 {
		p, ok := ReadProc(pid)
		if !ok || pid <= 1 {
			break
		}
		if inGateScope(p.Cgroup) || isGate(p) {
			return agent, true
		}
		inSlice = inSlice || inAgentSlice(p.Cgroup)
		if k := agentKind(p); k != "" {
			return k, false
		}
		pid = p.PPID
	}
	if inSlice {
		return "left", false
	}
	return "", false
}

const slice = "compute-ungated.slice"

// Limit moves processes into the shared small allowance.
func Limit(unit string, pids []int, isNew bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	base := []string{"--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager"}
	attach := func() error {
		args := append(append([]string(nil), base...), "AttachProcessesToUnit", "ssau", unit, "", strconv.Itoa(len(pids)))
		for _, p := range pids {
			args = append(args, strconv.Itoa(p))
		}
		if out, err := exec.CommandContext(ctx, "busctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if !isNew {
		return attach()
	}
	if err := exec.CommandContext(ctx, "systemctl", "--user", "start", slice).Run(); err != nil {
		return fmt.Errorf("start %s: %w", slice, err)
	}
	args := append(append([]string(nil), base...), "StartTransientUnit", "ssa(sv)a(sa(sv))", unit, "fail", "3",
		"Slice", "s", slice, "CollectMode", "s", "inactive-or-failed", "PIDs", "au", strconv.Itoa(len(pids)))
	for _, p := range pids {
		args = append(args, strconv.Itoa(p))
	}
	args = append(args, "0")
	if out, err := exec.CommandContext(ctx, "busctl", args...).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "UnitExists") || strings.Contains(msg, "already exists") {
			return attach()
		}
		return fmt.Errorf("%w: %s", err, msg)
	}
	return nil
}
