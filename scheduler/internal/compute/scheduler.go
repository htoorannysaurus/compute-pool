package compute

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const Version = "0.1.0"

// Daemon is the single local scheduler owning all machine leases and job records.
type Daemon struct {
	store    *Store
	sockPath string
	mu       sync.Mutex

	specs    map[string]NodeSpec
	order    []string
	nodes    map[string]*NodeLive
	manual   map[string]bool // node manually drained/down via CLI
	cooldown map[string]float64
	homeRest map[string]float64 // PC or Mac: no new job until then

	queue  []*leaseEntry
	active map[int64]*leaseEntry

	ln   net.Listener
	stop chan struct{}
	wg   sync.WaitGroup
}

type leaseEntry struct {
	job         JobRecord
	key         string
	needs       []string
	privacy     string
	allowSpill  bool
	nodeHint    string
	exclude     []string
	preferCloud bool
	homeOK      bool
	macShared   bool // may run beside another job on the Mac
	macLight    bool // and is a light one, of which one runs at a time
	exact       bool
	homeSkips   map[string]bool
	either      bool
	items       int
	timeoutMin  int
	heavy       bool
	overflow    bool // on the home server although another machine was preferred
	booked      int  // cores taken off the machine's count

	assignedCh chan Response
	closed     bool
}

// NewDaemon is a scheduler over the example pool.
func NewDaemon(store *Store, sockPath string) (*Daemon, error) {
	return NewDaemonWith(store, sockPath, DefaultNodeSpecs())
}

// NewDaemonWith is a scheduler over these machines.
func NewDaemonWith(store *Store, sockPath string, specs []NodeSpec) (*Daemon, error) {
	if err := store.SeedNodes(specs); err != nil {
		return nil, err
	}
	if err := store.ReapOrphanedActiveJobs(); err != nil {
		return nil, err
	}
	d := &Daemon{
		store:    store,
		sockPath: sockPath,
		specs:    make(map[string]NodeSpec, len(specs)),
		nodes:    make(map[string]*NodeLive, len(specs)),
		manual:   make(map[string]bool),
		cooldown: make(map[string]float64),
		homeRest: make(map[string]float64),
		active:   make(map[int64]*leaseEntry),
		stop:     make(chan struct{}),
	}
	now := nowSec()
	for _, sp := range specs {
		d.order = append(d.order, sp.ID)
		d.specs[sp.ID] = sp
		state := NodeReady
		reason := ""
		// Remote machines start ready or get immediately refreshed by the health loop.
		d.nodes[sp.ID] = &NodeLive{
			ID:           sp.ID,
			Label:        sp.Label,
			Kind:         sp.Kind,
			State:        state,
			Reason:       reason,
			Features:     slices.Clone(sp.Features),
			CPUsTotal:    sp.CPUsTotal,
			RAMGBTotal:   sp.RAMGBTotal,
			VRAMGBTotal:  sp.VRAMGBTotal,
			VRAMGBBudget: sp.VRAMBudgetGB,
			SlotsTotal:   sp.MaxSlots,
			UpdatedAt:    now,
		}
	}
	return d, nil
}

// Start binds the Unix socket and starts accepting clients.
// Call StartHealthLoop separately when running the live daemon (tests can inject node state directly).
func (d *Daemon) Start() error {
	if err := os.MkdirAll(filepath.Dir(d.sockPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(d.sockPath)
	ln, err := net.Listen("unix", d.sockPath)
	if err != nil {
		return err
	}
	_ = os.Chmod(d.sockPath, 0o600)
	d.ln = ln
	d.wg.Add(1)
	go d.acceptLoop()
	return nil
}

func (d *Daemon) Stop() {
	select {
	case <-d.stop:
		return
	default:
		close(d.stop)
	}
	if d.ln != nil {
		_ = d.ln.Close()
	}
	d.wg.Wait()
	_ = os.Remove(d.sockPath)
}

func (d *Daemon) acceptLoop() {
	defer d.wg.Done()
	for {
		conn, err := d.ln.Accept()
		if err != nil {
			select {
			case <-d.stop:
				return
			default:
				continue
			}
		}
		d.wg.Add(1)
		go func(c net.Conn) {
			defer d.wg.Done()
			d.handleConn(c)
		}(conn)
	}
}

func writeResp(conn net.Conn, r Response) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = conn.Write(b)
	return err
}

func (d *Daemon) handleConn(conn net.Conn) {
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	if !sc.Scan() {
		return
	}
	var req Request
	if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
		_ = writeResp(conn, Response{Error: "invalid json: " + err.Error()})
		return
	}

	switch req.Op {
	case "ping":
		_ = writeResp(conn, Response{OK: true, Version: Version, PID: os.Getpid()})
	case "status":
		_ = writeResp(conn, d.StatusSnapshot(req.Limit))
	case "nodes":
		snap := d.StatusSnapshot(0)
		_ = writeResp(conn, Response{OK: true, Nodes: snap.Nodes})
	case "history":
		lim := req.Limit
		if lim <= 0 {
			lim = 30
		}
		rows, err := d.store.RecentJobs(lim)
		if err != nil {
			_ = writeResp(conn, Response{Error: err.Error()})
			return
		}
		_ = writeResp(conn, Response{OK: true, Recent: rows})
	case "limits":
		lims, err := d.store.ListLearnedLimits()
		if err != nil {
			_ = writeResp(conn, Response{Error: err.Error()})
			return
		}
		_ = writeResp(conn, Response{OK: true, Limits: lims})
	case "node_set":
		if err := d.SetNodeState(CanonicalNode(req.Node), req.State, req.Reason, true); err != nil {
			_ = writeResp(conn, Response{Error: err.Error()})
			return
		}
		_ = writeResp(conn, Response{OK: true})
	case "probe":
		target := CanonicalNode(strings.TrimSpace(req.Node))
		switch target {
		case "pc", "mac":
			d.probeHomeMachine(target)
		case "":
			d.probeHomeMachines()
		default:
			_ = writeResp(conn, Response{Error: "probe supports pc or mac, got: " + target})
			return
		}
		snap := d.StatusSnapshot(0)
		_ = writeResp(conn, Response{OK: true, Nodes: snap.Nodes})
	case "overdue":
		_ = writeResp(conn, Response{OK: true, Reason: d.overdue(req.JobID)})
	case "report_503":
		d.Record503(CanonicalNode(req.Node), 30*time.Minute)
		_ = writeResp(conn, Response{OK: true})
	case "skip_home":
		// The job failed on a home machine and then worked on Colab.
		if err := d.store.SkipHome(req.Key, req.Node, nowSec()+24*3600); err != nil {
			_ = writeResp(conn, Response{Error: err.Error()})
			return
		}
		_ = writeResp(conn, Response{OK: true})
	case "submit":
		d.handleSubmit(conn, sc, req)
	default:
		_ = writeResp(conn, Response{Error: "unknown op: " + req.Op})
	}
}

func (d *Daemon) handleSubmit(conn net.Conn, sc *bufio.Scanner, req Request) {
	project := strings.TrimSpace(req.Project)
	if project == "" {
		project = "misc"
	}
	caller := strings.TrimSpace(req.Caller)
	if caller == "" {
		caller = "job"
	}
	prio := NormalizePriority(req.Priority)
	reqCPUs := req.CPUs
	if reqCPUs <= 0 {
		reqCPUs = 1
	}
	reqVRAM := req.VRAMGB
	key := strings.TrimSpace(req.Key)
	if key == "" {
		key = project + ":" + caller
	}

	// Check learned VRAM floor for GPU jobs.
	var learnedFloor float64
	if lim, err := d.store.GetLearnedLimit(key); err == nil && lim != nil && lim.VRAMFloorGB > 0 {
		learnedFloor = lim.VRAMFloorGB
		if reqVRAM > 0 || slices.Contains(req.Needs, "gpu") || slices.Contains(req.Needs, "cuda") {
			if learnedFloor > reqVRAM {
				reqVRAM = learnedFloor
			}
		}
	}

	entry := &leaseEntry{
		job: JobRecord{
			Project:   project,
			Caller:    caller,
			Priority:  prio,
			Status:    JobQueued,
			ReqCPUs:   reqCPUs,
			ReqVRAMGB: reqVRAM,
			QueuedAt:  nowSec(),
			PID:       req.PID,
		},
		key:         key,
		needs:       req.Needs,
		privacy:     req.Privacy,
		allowSpill:  req.AllowSpill,
		nodeHint:    CanonicalNode(req.NodeHint),
		exclude:     req.Exclude,
		preferCloud: req.PreferCloud,
		homeOK:      req.HomeOK,
		macShared:   (req.MacShared || req.MacLight) && !req.HomeOK,
		macLight:    req.MacLight && !req.HomeOK,
		exact:       req.Exact,
		either:      req.Either,
		items:       req.Items,
		timeoutMin:  req.TimeoutMin,
		heavy:       req.Heavy,
		assignedCh:  make(chan Response, 1),
	}

	if entry.either {
		entry.allowSpill = false // the PC and Mac take it as a processor job, if at all
		entry.items = max(entry.items, 1)
	}

	if entry.homeOK {
		entry.homeSkips = d.store.HomeSkips(key)
	}

	// Dry-run: compute placement without writing a DB row or holding a lease.
	if req.DryRun {
		d.mu.Lock()
		nodeID, reason, onCPU := d.pickLocked(entry)
		d.mu.Unlock()
		if onCPU {
			reqVRAM = 0
		}
		if nodeID == "" {
			_ = writeResp(conn, Response{OK: true, Event: "queued", EffectiveVRAMGB: reqVRAM, LearnedFloorGB: learnedFloor, Reason: reason})
			return
		}
		sp := d.specs[nodeID]
		effCPUs := d.effectiveCPUs(sp, entry)
		_ = writeResp(conn, Response{
			OK: true, Event: "assigned", Node: nodeID, NodeKind: sp.Kind,
			CPUs: effCPUs, VRAMGB: reqVRAM, EffectiveVRAMGB: reqVRAM, LearnedFloorGB: learnedFloor,
			Env: laneEnv(sp, effCPUs), Reason: reason,
		})
		return
	}

	jobID, queuedAt, err := d.store.CreateJob(project, caller, prio, reqCPUs, reqVRAM)
	if err != nil {
		_ = writeResp(conn, Response{Error: "create job: " + err.Error()})
		return
	}
	entry.job.ID = jobID
	entry.job.QueuedAt = queuedAt

	// Tell client immediately that the job is recorded and queued.
	if err := writeResp(conn, Response{
		OK:              true,
		Event:           "queued",
		JobID:           jobID,
		EffectiveVRAMGB: reqVRAM,
		LearnedFloorGB:  learnedFloor,
	}); err != nil {
		_ = d.store.FinishJob(jobID, JobLost, nil, nil, nil, nil)
		return
	}

	d.mu.Lock()
	d.queue = append(d.queue, entry)
	d.scheduleLocked()
	d.mu.Unlock()

	// Watch for client disconnect while waiting in the queue!
	eofCh := make(chan struct{})
	nextMsgCh := make(chan Request, 4)
	go func() {
		defer close(eofCh)
		for sc.Scan() {
			var m Request
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				nextMsgCh <- m
			}
		}
	}()

	// Wait for assignment or client disconnect.
	var assignResp Response
	select {
	case assignResp = <-entry.assignedCh:
		if err := writeResp(conn, assignResp); err != nil {
			d.releaseLease(entry, JobLost, nil, nil, nil, nil)
			return
		}
	case <-eofCh:
		d.cancelQueuedOrLost(entry)
		return
	case <-d.stop:
		d.cancelQueuedOrLost(entry)
		return
	}

	// Lease is held! Stay open until client sends finish OR socket hits EOF.
	for {
		select {
		case msg := <-nextMsgCh:
			switch msg.Op {
			case "state":
				if msg.Status == JobRunning {
					d.mu.Lock()
					entry.job.Status = JobRunning
					now := nowSec()
					entry.job.StartedAt = &now
					d.mu.Unlock()
					_ = d.store.MarkRunning(jobID)
					_ = writeResp(conn, Response{OK: true, Event: "running", JobID: jobID})
				}
			case "telemetry":
				if msg.PeakRAMMB > 0 || msg.PeakVRAMMB > 0 {
					_ = d.store.UpdateTelemetry(jobID, msg.PeakRAMMB, msg.PeakVRAMMB)
				}
			case "finish":
				status := JobDone
				if msg.ExitCode != 0 {
					status = JobFailed
				}
				ec := msg.ExitCode
				var ramPtr, vramPtr *int
				var unitPtr *float64
				if msg.PeakRAMMB > 0 {
					v := msg.PeakRAMMB
					ramPtr = &v
				}
				if msg.PeakVRAMMB > 0 {
					v := msg.PeakVRAMMB
					vramPtr = &v
				}
				if msg.EstUnits > 0 {
					u := msg.EstUnits
					unitPtr = &u
				}
				warn := d.checkVRAMBust(entry, msg.PeakVRAMMB)
				if entry.job.StartedAt != nil {
					runS := int(nowSec() - *entry.job.StartedAt)
					if runS > 0 && status == JobDone {
						_ = d.store.RecordMaxRun(entry.key, runS)
					}
				}
				d.learnSpeed(entry, ec)
				if ec == HomeNotTaken {
					d.restHome(entry.job.NodeID, 15*time.Second)
				}
				d.releaseLease(entry, status, &ec, ramPtr, vramPtr, unitPtr)
				_ = writeResp(conn, Response{OK: true, Event: "done", JobID: jobID, VRAMWarning: warn})
				return
			}
		case <-eofCh:
			// Client died without finishing -> immediate lease release and mark lost!
			d.restHome(entry.job.NodeID, 10*time.Second)
			d.releaseLease(entry, JobLost, nil, nil, nil, nil)
			return
		case <-d.stop:
			d.releaseLease(entry, JobLost, nil, nil, nil, nil)
			return
		}
	}
}

func (d *Daemon) checkVRAMBust(entry *leaseEntry, peakVRAMMB int) string {
	if peakVRAMMB <= 0 {
		return ""
	}
	peakGB := float64(peakVRAMMB) / 1024.0
	asked := entry.job.ReqVRAMGB
	if asked <= 0 {
		return ""
	}
	// Trigger learning when actual peak exceeds declared VRAM by > 10% (or > 0.5 GB).
	if peakGB > asked*1.10 || peakGB > asked+0.5 {
		floor, err := d.store.RecordLearnedVRAM(entry.key, peakVRAMMB)
		if err == nil && floor > 0 {
			return fmt.Sprintf("GPU VRAM bust on %s: asked %.1f GB, peaked at %.1f GB; saved learned floor %.1f GB for next run", entry.key, asked, peakGB, floor)
		}
	}
	return ""
}

func (d *Daemon) cancelQueuedOrLost(entry *leaseEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry.closed {
		return
	}
	entry.closed = true
	for i, q := range d.queue {
		if q == entry {
			d.queue = append(d.queue[:i], d.queue[i+1:]...)
			break
		}
	}
	delete(d.active, entry.job.ID)
	_ = d.store.FinishJob(entry.job.ID, JobLost, nil, nil, nil, nil)
	d.recomputeUsageLocked()
	d.scheduleLocked()
}

func (d *Daemon) releaseLease(entry *leaseEntry, status string, exitCode, peakRAM, peakVRAM *int, estUnits *float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry.closed {
		return
	}
	entry.closed = true
	delete(d.active, entry.job.ID)
	_ = d.store.FinishJob(entry.job.ID, status, exitCode, peakRAM, peakVRAM, estUnits)
	d.recomputeUsageLocked()
	d.scheduleLocked()
}

// SetNodeState updates a node's health state and wakes the scheduler.
func (d *Daemon) SetNodeState(nodeID, state, reason string, manual bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[nodeID]
	if !ok {
		return fmt.Errorf("unknown node: %s", nodeID)
	}
	switch state {
	case NodeReady, NodeDraining, NodeDown:
	default:
		return fmt.Errorf("invalid state %q (want ready|draining|down)", state)
	}
	if manual {
		if state == NodeReady {
			delete(d.manual, nodeID)
			delete(d.cooldown, nodeID)
		} else {
			d.manual[nodeID] = true
		}
	} else if d.manual[nodeID] {
		// Do not override a manual drain with background probe.
		return nil
	}
	now := nowSec()
	n.State = state
	n.Reason = reason
	n.UpdatedAt = now
	_ = d.store.UpdateNodeState(nodeID, state, reason, now)
	d.scheduleLocked()
	return nil
}

// Record503 puts a Colab node into cooldown (draining/down with reason=503) and re-schedules.
func (d *Daemon) Record503(nodeID string, dur time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[nodeID]
	if !ok {
		return
	}
	now := nowSec()
	until := now + dur.Seconds()
	d.cooldown[nodeID] = until
	n.State = NodeDown
	n.Reason = "503"
	n.CooldownTil = until
	n.UpdatedAt = now
	_ = d.store.UpdateNodeState(nodeID, NodeDown, "503", now)
	d.scheduleLocked()
}

// UpdateNodeTelemetry updates live metrics from the health loop and wakes the scheduler.
func (d *Daemon) UpdateNodeTelemetry(nodeID string, update func(*NodeLive)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.nodes[nodeID]
	if !ok {
		return
	}
	prevState := n.State
	prevReason := n.Reason
	update(n)
	now := nowSec()
	// Respect active 503 cooldown unless expired.
	if until, ok := d.cooldown[nodeID]; ok {
		if now < until {
			n.State = NodeDown
			n.Reason = "503"
			n.CooldownTil = until
		} else {
			delete(d.cooldown, nodeID)
			n.CooldownTil = 0
		}
	}
	if d.manual[nodeID] {
		n.State = prevState
		n.Reason = prevReason
	}
	n.UpdatedAt = now
	if n.State != prevState || n.Reason != prevReason {
		_ = d.store.UpdateNodeState(nodeID, n.State, n.Reason, now)
	}
	d.scheduleLocked()
}

func (d *Daemon) recomputeUsageLocked() {
	for _, n := range d.nodes {
		n.SlotsUsed = 0
		n.CPUsUsed = 0
		n.VRAMGBUsed = 0
	}
	for _, e := range d.active {
		if n, ok := d.nodes[e.job.NodeID]; ok {
			n.SlotsUsed++
			n.CPUsUsed += e.booked
			n.VRAMGBUsed += e.job.ReqVRAMGB
		}
	}
}

func (d *Daemon) scheduleLocked() {
	d.recomputeUsageLocked()
	if len(d.queue) == 0 {
		return
	}
	// One placement at a time: each one changes whose turn is next.
	for d.placeNextLocked() {
	}
}

// placeNextLocked starts the first job in turn order that fits somewhere. False when none does.
func (d *Daemon) placeNextLocked() bool {
	d.queue = slices.DeleteFunc(d.queue, func(e *leaseEntry) bool { return e.closed })
	d.sortByTurnLocked()
	for i, entry := range d.queue {
		nodeID, reason, onCPU := d.pickLocked(entry)
		if nodeID == "" {
			continue
		}
		if onCPU {
			entry.job.ReqVRAMGB = 0
		}
		d.queue = slices.Delete(d.queue, i, i+1)
		sp := d.specs[nodeID]
		effCPUs := d.effectiveCPUs(sp, entry)
		entry.job.NodeID = nodeID
		entry.job.Status = JobProvisioning
		entry.job.ReqCPUs = effCPUs
		entry.booked = d.bookedCPUs(sp, entry)
		d.active[entry.job.ID] = entry
		d.recomputeUsageLocked()
		_ = d.store.AssignJob(entry.job.ID, nodeID, effCPUs, entry.job.ReqVRAMGB)

		entry.assignedCh <- Response{
			OK:              true,
			Event:           "assigned",
			JobID:           entry.job.ID,
			Node:            nodeID,
			NodeKind:        sp.Kind,
			CPUs:            effCPUs,
			VRAMGB:          entry.job.ReqVRAMGB,
			EffectiveVRAMGB: entry.job.ReqVRAMGB,
			Env:             laneEnv(sp, effCPUs),
			Reason:          reason,
		}
		return true
	}
	return false
}

func (d *Daemon) effectiveCPUs(sp NodeSpec, entry *leaseEntry) int {
	c := entry.job.ReqCPUs
	if c <= 0 {
		c = sp.DefaultThread
	}
	if sp.Kind == "colab-cpu" && c > 4 {
		// Cap Colab CPU lane threads at 4 so 2+ jobs share 8 cores cleanly.
		c = 4
	}
	if sp.ID == "mac" && (entry.homeOK || entry.macShared) && c > macBrowserCPUs {
		c = macBrowserCPUs // two shared jobs fit on its 8 fast cores
	}
	if sp.ID == "server" && c > serverShared {
		c = serverShared
	}
	avail := sp.CPUsTotal
	if n := d.nodes[sp.ID]; n != nil && n.CPUsTotal > 0 && n.CPUsTotal < avail {
		avail = n.CPUsTotal
	}
	if c > avail {
		c = avail
	}
	if c < 1 {
		c = 1
	}
	return c
}

func laneEnv(sp NodeSpec, cpus int) map[string]string {
	s := strconv.Itoa(cpus)
	return map[string]string{
		"OFFLOAD_THREADS":    s,
		"OMP_NUM_THREADS":    s,
		"UV_THREADPOOL_SIZE": s,
		"VITEST_MAX_WORKERS": s,
		"COMPUTE_NODE":       sp.ID,
	}
}

func (d *Daemon) pickLocked(entry *leaseEntry) (node, why string, onCPU bool) {
	if entry.either {
		return d.pickEitherLocked(entry)
	}
	node, why = d.pickNodeLocked(entry)
	return node, why, false
}

func (d *Daemon) pickNodeLocked(entry *leaseEntry) (string, string) {
	candidates := d.candidateOrder(entry)
	lastWhy := "no matching node ready"
	otherProjectsWaiting := d.otherProjectsWaitingLocked(entry.job.Project)

	for i, id := range candidates {
		if slices.Contains(entry.exclude, id) {
			continue
		}
		n, ok := d.nodes[id]
		if !ok {
			continue
		}
		sp := d.specs[id]
		if n.State != NodeReady {
			lastWhy = fmt.Sprintf("%s is %s (%s)", id, n.State, n.Reason)
			continue
		}
		// A shared job only goes to your own computers when they have power, memory and time to spare.
		if entry.homeOK && slices.Contains(homeNodes, id) && entry.nodeHint != id {
			if entry.homeSkips[id] {
				continue
			}
			if id == "mac" && d.macWantedLocked() {
				lastWhy = "mac is kept for a build that waits for it"
				continue
			}
			if why := homeBusy(n); why != "" {
				lastWhy = id + " " + why
				continue
			}
		}
		if id == "mac" && entry.macShared && d.macBuildAheadLocked(entry) {
			lastWhy = "mac is kept for a build that asked first"
			continue
		}
		if id == "mac" && entry.macLight && d.macLightRunsLocked() {
			lastWhy = "mac already runs a recording or other light job"
			continue
		}
		// Privacy boundary: private/local-only jobs may NEVER go to cloud nodes.
		if entry.privacy == "local-only" && slices.Contains(sp.Features, "cloud") {
			continue
		}
		// Check required capabilities (--needs).
		if !hasAllFeatures(sp.Features, entry.needs) {
			continue
		}
		// Background Colab GPU jobs only run on an already-warm GPU.
		if entry.job.Priority == PrioBackground && sp.Kind == "colab-gpu" && !n.Warm {
			lastWhy = id + " is cold (background waits for warm GPU)"
			continue
		}
		// Slot check.
		if n.SlotsUsed >= n.SlotsTotal {
			lastWhy = id + " busy (" + strconv.Itoa(n.SlotsUsed) + "/" + strconv.Itoa(n.SlotsTotal) + " slots)"
			continue
		}
		// Per-project half-spot cap when another project is waiting in queue.
		if otherProjectsWaiting && n.SlotsTotal >= 4 {
			projUsed := d.projectSlotsOnNodeLocked(id, entry.job.Project)
			capSlots := n.SlotsTotal / 2
			if projUsed >= capSlots {
				lastWhy = fmt.Sprintf("%s project cap (%s holds %d/%d)", id, entry.job.Project, projUsed, n.SlotsTotal)
				continue
			}
		}
		if until := d.homeRest[id]; entry.homeOK && nowSec() < until {
			lastWhy = id + " is getting ready for the next job"
			continue
		}
		if id == "server" {
			// A job kind that already hit the server's 5 GB ceiling fails there again after minutes of swapping: as a
			// fallback it waits for its first choice instead.
			if i > 0 && d.store.ServerPeakMB(entry.job.Project, entry.job.Caller) >= serverTooBigMB {
				lastWhy = "it ran out of memory on the server before, so it waits for a Colab machine"
				continue
			}
			if why := d.serverFullLocked(n, d.effectiveCPUs(sp, entry), i > 0); why != "" {
				lastWhy = why
				continue
			}
		}
		// CPU core budget check (allow slight oversubscription only up to slots if req=1,
		// otherwise require free CPU headroom when node already has jobs). Uses live n.CPUsTotal
		// so a running VM reducing the PC's available threads does not stop active jobs,
		// and holds new jobs until enough live threads are free.
		if n.CPUsTotal <= 0 {
			lastWhy = fmt.Sprintf("%s has no free cores (0/%d)", id, sp.CPUsTotal)
			continue
		}
		effCPUs := d.bookedCPUs(sp, entry)
		if n.SlotsUsed > 0 && n.CPUsUsed+effCPUs > n.CPUsTotal {
			lastWhy = fmt.Sprintf("%s cores full (%d/%d)", id, n.CPUsUsed, n.CPUsTotal)
			continue
		}
		// VRAM check (both booked budget AND live nvidia-smi free VRAM!).
		if entry.job.ReqVRAMGB > 0 {
			if sp.VRAMBudgetGB <= 0 {
				continue
			}
			if n.VRAMGBUsed+entry.job.ReqVRAMGB > sp.VRAMBudgetGB+0.01 {
				lastWhy = fmt.Sprintf("%s VRAM booked (%.1f/%.1f GB)", id, n.VRAMGBUsed, sp.VRAMBudgetGB)
				continue
			}
			if n.VRAMGBFree != nil && *n.VRAMGBFree < entry.job.ReqVRAMGB {
				lastWhy = fmt.Sprintf("%s live VRAM low (%.1f GB free < %.1f GB)", id, *n.VRAMGBFree, entry.job.ReqVRAMGB)
				continue
			}
		}
		entry.overflow = id == "server" && i > 0
		return id, "placed on " + id
	}
	return "", lastWhy
}

// serverTooBigMB: a peak this close to the server's MemoryHigh=5G means the run was squeezed and likely failed.
const serverTooBigMB = 4800

func (d *Daemon) candidateOrder(entry *leaseEntry) []string {
	wantsGPU := entry.job.ReqVRAMGB > 0 || slices.Contains(entry.needs, "gpu") || slices.Contains(entry.needs, "cuda")
	// --on. A Colab CPU name only says "a processor job on Colab or like it"; which one is the scheduler's choice, unless
	// the job was sent with --exact.
	switch h := entry.nodeHint; {
	case h == "server" || h == "pc" || h == "mac" || h == "pool-l4-1", entry.exact && h != "" && h != "colab-cpu":
		return []string{h}
	case isColabCPU(h) && !wantsGPU:
		return d.cpuOrder(entry)
	}

	// macOS / Xcode / Swift -> Mac only.
	if slices.Contains(entry.needs, "macos") || slices.Contains(entry.needs, "xcode") || slices.Contains(entry.needs, "ios") {
		return []string{"mac"}
	}
	// Pictures of a page, drawn by a real graphics chip (`compute pictures`). Both machines are in the house. The PC first: the Mac
	// has work only it can do.
	if slices.Contains(entry.needs, "pictures") {
		return []string{"pc", "mac"}
	}
	// Local-only / private / docker / go / cargo -> Home server (or PC/Mac if requested).
	if entry.privacy == "local-only" || slices.Contains(entry.needs, "local") || slices.Contains(entry.needs, "docker") {
		if slices.Contains(entry.needs, "pc") {
			return []string{"pc"}
		}
		if slices.Contains(entry.needs, "mac") {
			return []string{"mac"}
		}
		return []string{"server"}
	}

	// GPU job (either --gpu or --vram > 0 or --needs cuda).
	if wantsGPU {
		order := []string{"pool-l4-1"}
		// On Colab GPU 503 / unavailability, spill eligible non-CUDA checks to PC -> Mac!
		if entry.allowSpill && !slices.Contains(entry.needs, "cuda") {
			order = append(order, "pc", "mac")
		}
		return order
	}

	// PC/Mac batch offload (ffmpeg, whisper).
	if slices.Contains(entry.needs, "pc") || slices.Contains(entry.needs, "ffmpeg") || slices.Contains(entry.needs, "whisper") {
		return []string{"pc", "mac", "server"}
	}

	// General repo checks / builds / tests:
	// Prefer Colab CPU (balanced across pool-cpu-1 and pool-cpu2-1) when cloud-ok & warm or preferred,
	// with clean fallback to server. The PC and Mac only take jobs that can bring their files (cpuOrder): the rest
	// would fail there, so they wait for a slot here instead.
	cpus := d.cpuOrder(entry)
	if entry.preferCloud || d.anyColabCPUWarmLocked() || d.serverBusyOrLowRAMLocked() {
		return append(cpus, "server")
	}
	return append([]string{"server"}, cpus...)
}

func (d *Daemon) balancedColabCPUs() []string {
	c1 := d.nodes["pool-cpu-1"]
	c2 := d.nodes["pool-cpu2-1"]
	if c2 != nil && c1 != nil {
		// Always prefer an already-warm CPU machine over a cold/starting one unless the warm one is saturated (>=2 jobs).
		c1Ready := c1.State == NodeReady
		c2Ready := c2.State == NodeReady
		if c1.Warm && c1Ready && !c2.Warm && c1.SlotsUsed < 2 {
			return []string{"pool-cpu-1", "pool-cpu2-1"}
		}
		if c2.Warm && c2Ready && !c1.Warm && c2.SlotsUsed < 2 {
			return []string{"pool-cpu2-1", "pool-cpu-1"}
		}
		// Both warm: cpu1 takes jobs until it has 2, then the less loaded one. With light traffic cpu2 then sits idle and
		// turns itself off, instead of each stray job restarting its idle clock.
		if c2.Warm && c2Ready && (!c1Ready || c1.SlotsUsed >= 2 && (c2.SlotsUsed < c1.SlotsUsed || (c2.SlotsUsed == c1.SlotsUsed && c2.CPUsUsed < c1.CPUsUsed))) {
			return []string{"pool-cpu2-1", "pool-cpu-1"}
		}
		if c1.SlotsUsed >= 2 && c2Ready && c2.SlotsUsed < c1.SlotsUsed {
			return []string{"pool-cpu2-1", "pool-cpu-1"}
		}
	}
	return []string{"pool-cpu-1", "pool-cpu2-1"}
}

func (d *Daemon) anyColabCPUWarmLocked() bool {
	for _, id := range []string{"pool-cpu-1", "pool-cpu2-1"} {
		if n := d.nodes[id]; n != nil && n.Warm && n.State == NodeReady {
			return true
		}
	}
	return false
}

func (d *Daemon) serverBusyOrLowRAMLocked() bool {
	n := d.nodes["server"]
	if n == nil {
		return true
	}
	if n.State != NodeReady || n.SlotsUsed > 0 {
		return true
	}
	if n.RAMGBFree > 0 && n.RAMGBFree < 4.5 {
		return true
	}
	if n.Load1 != nil && *n.Load1 >= 5.0 {
		return true
	}
	return false
}

func (d *Daemon) otherProjectsWaitingLocked(project string) bool {
	for _, q := range d.queue {
		if !q.closed && q.job.Project != project {
			return true
		}
	}
	return false
}

// macWantedLocked: a job only the Mac can do (Xcode, Swift, a browser on its graphics chip) waits. Shared jobs then leave it alone, or their stream
// of small ones would never let the bigger one in.
func (d *Daemon) macWantedLocked() bool {
	return slices.ContainsFunc(d.queue, func(q *leaseEntry) bool {
		return !q.closed && macOnly(q)
	})
}

func (d *Daemon) projectSlotsOnNodeLocked(nodeID, project string) int {
	n := 0
	for _, e := range d.active {
		if e.job.NodeID == nodeID && e.job.Project == project {
			n++
		}
	}
	return n
}

func hasAllFeatures(have, need []string) bool {
	for _, req := range need {
		req = strings.ToLower(strings.TrimSpace(req))
		if req == "" {
			continue
		}
		if !slices.Contains(have, req) {
			return false
		}
	}
	return true
}

// StatusSnapshot builds the complete live view returned in ONE socket call.
func (d *Daemon) StatusSnapshot(recentLimit int) Response {
	d.mu.Lock()
	d.recomputeUsageLocked()
	nodes := make([]NodeLive, 0, len(d.order))
	for _, id := range d.order {
		cp := *d.nodes[id]
		nodes = append(nodes, cp)
	}
	running := make([]JobRecord, 0, len(d.active))
	for _, e := range d.active {
		running = append(running, e.job)
	}
	sort.Slice(running, func(i, j int) bool { return running[i].QueuedAt < running[j].QueuedAt })
	queued := make([]JobRecord, 0, len(d.queue))
	for _, e := range d.queue {
		if !e.closed {
			queued = append(queued, e.job)
		}
	}
	d.mu.Unlock()

	if recentLimit <= 0 {
		recentLimit = 20
	}
	recent, _ := d.store.RecentJobs(recentLimit)
	limits, _ := d.store.ListLearnedLimits()
	return Response{
		OK:      true,
		Version: Version,
		PID:     os.Getpid(),
		Nodes:   nodes,
		Running: running,
		Queued:  queued,
		Recent:  recent,
		Limits:  limits,
	}
}
