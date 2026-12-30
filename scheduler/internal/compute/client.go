package compute

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"time"
)

// Do sends a single control/query request over the Unix socket and reads one response.
func Do(sockPath string, req Request, timeout time.Duration) (Response, error) {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	conn, err := net.DialTimeout("unix", sockPath, timeout)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	b, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return Response{}, err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return Response{}, err
		}
		return Response{}, fmt.Errorf("empty response from computed")
	}
	var resp Response
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		return Response{}, err
	}
	if resp.Error != "" {
		return resp, fmt.Errorf("%s", resp.Error)
	}
	return resp, nil
}

// Lease holds an open Unix socket to computed for the lifetime of a running job.
// Closing the connection (or process death) releases the lease immediately.
type Lease struct {
	conn   net.Conn
	sc     *bufio.Scanner
	Queued Response
	Assign Response
}

// AcquireLease submits a job, waits for assignment, and returns the live Lease.
func AcquireLease(sockPath string, req Request, onQueued func(Response)) (*Lease, error) {
	return AcquireLeaseContext(context.Background(), sockPath, req, onQueued)
}

// AcquireLeaseContext is AcquireLease that leaves the line when ctx ends.
func AcquireLeaseContext(ctx context.Context, sockPath string, req Request, onQueued func(Response)) (*Lease, error) {
	l, err := acquireLease(ctx, sockPath, req, onQueued)
	if ctx.Err() != nil {
		if l != nil {
			l.Close()
		}
		return nil, ctx.Err()
	}
	return l, err
}

func acquireLease(ctx context.Context, sockPath string, req Request, onQueued func(Response)) (*Lease, error) {
	req.Op = "submit"
	conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	b, err := json.Marshal(req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		conn.Close()
		return nil, err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)

	l := &Lease{conn: conn, sc: sc}
	// First event: queued (or assigned directly for dry_run).
	if !sc.Scan() {
		conn.Close()
		return nil, fmt.Errorf("computed closed before queuing: %v", sc.Err())
	}
	var first Response
	if err := json.Unmarshal(sc.Bytes(), &first); err != nil {
		conn.Close()
		return nil, err
	}
	if first.Error != "" {
		conn.Close()
		return nil, fmt.Errorf("%s", first.Error)
	}
	l.Queued = first
	if req.DryRun {
		l.Assign = first
		conn.Close()
		return l, nil
	}
	if onQueued != nil {
		onQueued(first)
	}

	// Second event: assigned (blocks cleanly while waiting in priority queue).
	if !sc.Scan() {
		conn.Close()
		return nil, fmt.Errorf("computed closed while queued: %v", sc.Err())
	}
	var assign Response
	if err := json.Unmarshal(sc.Bytes(), &assign); err != nil {
		conn.Close()
		return nil, err
	}
	if assign.Error != "" {
		conn.Close()
		return nil, fmt.Errorf("%s", assign.Error)
	}
	l.Assign = assign
	return l, nil
}

func (l *Lease) send(req Request) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = l.conn.Write(append(b, '\n'))
	return err
}

func (l *Lease) MarkRunning() error {
	if err := l.send(Request{Op: "state", Status: JobRunning}); err != nil {
		return err
	}
	if l.sc.Scan() {
		return nil
	}
	return l.sc.Err()
}

func (l *Lease) Telemetry(peakRAMMB, peakVRAMMB int) {
	_ = l.send(Request{Op: "telemetry", PeakRAMMB: peakRAMMB, PeakVRAMMB: peakVRAMMB})
}

func (l *Lease) Finish(exitCode, peakRAMMB, peakVRAMMB int, estUnits float64) (Response, error) {
	defer l.conn.Close()
	if err := l.send(Request{
		Op:         "finish",
		ExitCode:   exitCode,
		PeakRAMMB:  peakRAMMB,
		PeakVRAMMB: peakVRAMMB,
		EstUnits:   estUnits,
	}); err != nil {
		return Response{}, err
	}
	if !l.sc.Scan() {
		return Response{}, l.sc.Err()
	}
	var resp Response
	if err := json.Unmarshal(l.sc.Bytes(), &resp); err != nil {
		return Response{}, err
	}
	return resp, nil
}

func (l *Lease) Close() {
	if l != nil && l.conn != nil {
		_ = l.conn.Close()
	}
}
