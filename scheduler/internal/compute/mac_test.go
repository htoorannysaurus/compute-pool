package compute

import (
	"context"
	"slices"
	"testing"
	"time"
)

func macSSH(remote string) []string {
	return []string{"ssh", "-o", "BatchMode=yes", "-R", "1:127.0.0.1:2", "laptop", remote}
}

func TestIsMacBrowser(t *testing.T) {
	page := "export PATH=/opt/homebrew/bin:$PATH; cd ~/browser-tests && PAGE_URL=http://localhost:1 OUT=run/a/out node run/a/test.mjs"
	for _, c := range []struct {
		args []string
		want bool
	}{
		{macSSH(page), true},
		{[]string{"ssh", "me@laptop", "npx", "playwright", "test"}, true},
		{macSSH("cd app && xcodebuild test"), false},
		{macSSH("xcrun simctl boot x && npx playwright test"), false},
		{macSSH("node server.mjs"), false},
		{[]string{"ssh", "workstation", page}, false},
		{[]string{"ssh", "-n", "laptop", page}, false},
		{[]string{"ssh", "laptop"}, false},
		{[]string{"./record.sh", "a", "part1"}, false},
	} {
		if got := IsMacBrowser(c.args); got != c.want {
			t.Errorf("IsMacBrowser(%q) = %v", c.args, got)
		}
	}
}

var (
	macPage  = Request{Op: "submit", Project: "ml-project", Caller: "ssh", Key: "ml-project:ssh", CPUs: 8, Needs: []string{"macos"}, Privacy: "local-only", MacShared: true}
	macBuild = Request{Op: "submit", Project: "app", Caller: "xcode", CPUs: 8, Needs: []string{"macos"}, Privacy: "local-only"}
)

// later asks for the machine without waiting for it.
func later(t *testing.T, sock string, r Request) chan *Lease {
	t.Helper()
	ch := make(chan *Lease, 1)
	go func() {
		if l, err := AcquireLease(sock, r, nil); err == nil {
			ch <- l
		}
	}()
	time.Sleep(120 * time.Millisecond)
	return ch
}

func got(ch chan *Lease) *Lease {
	select {
	case l := <-ch:
		return l
	case <-time.After(300 * time.Millisecond):
		return nil
	}
}

func TestBrowserJobsShareTheMac(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	a, b := hold(t, sock, macPage), hold(t, sock, macPage)
	if a.Assign.Node != "mac" || b.Assign.Node != "mac" || a.Assign.CPUs != 4 {
		t.Fatalf("got %s and %s with %d threads", a.Assign.Node, b.Assign.Node, a.Assign.CPUs)
	}
	third, build, fourth := later(t, sock, macPage), later(t, sock, macBuild), later(t, sock, macPage)
	if got(third) != nil {
		t.Fatal("three browser jobs ran at once")
	}
	a.Close()
	if got(third) != nil {
		t.Fatal("a page took the free place while a build waited for the Mac")
	}
	b.Close()
	bl := got(build)
	if bl == nil {
		t.Fatal("the build did not go first once the Mac was free")
	}
	if got(third) != nil || got(fourth) != nil {
		t.Fatal("a page started beside a build")
	}
	bl.Close()
	c, e := got(third), got(fourth)
	if c == nil || e == nil {
		t.Fatal("the pages did not start after the build")
	}
	c.Close()
	e.Close()
}

func TestMacLimit(t *testing.T) {
	for _, c := range []struct {
		shared  bool
		longest int
		want    time.Duration
	}{{true, 60, time.Hour}, {true, 1800, 90 * time.Minute}, {true, 9000, 2 * time.Hour}, {false, 0, 2 * time.Hour}, {false, 90000, 4 * time.Hour}} {
		if m := macLimit(c.shared, c.longest); m != c.want {
			t.Errorf("macLimit(%v, %d) = %v", c.shared, c.longest, m)
		}
	}
}

func TestMacJobOverItsLimitStopsOnlyForAnother(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	l := hold(t, sock, macBuild)
	if err := l.MarkRunning(); err != nil {
		t.Fatal(err)
	}
	ask := func() string {
		r, err := Do(sock, Request{Op: "overdue", JobID: l.Assign.JobID}, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return r.Reason
	}
	age := func(h float64) {
		d.mu.Lock()
		at := nowSec() - h*3600
		d.active[l.Assign.JobID].job.StartedAt = &at
		d.mu.Unlock()
	}
	age(3)
	if why := ask(); why != "" {
		t.Errorf("stopped with nobody waiting: %s", why)
	}
	later(t, sock, macPage)
	if ask() == "" {
		t.Error("not stopped although it is past its limit and a job waits")
	}
	age(1)
	if why := ask(); why != "" {
		t.Errorf("stopped too early: %s", why)
	}
}

func TestWithMacLimitStops(t *testing.T) {
	wait := func(ctx context.Context) RunResult { <-ctx.Done(); return RunResult{ExitCode: 137} }
	if r := withMacLimit(context.Background(), RunOpts{Overdue: func() string { return "late" }}, 10*time.Millisecond, wait); r.ExitCode != TimedOut {
		t.Errorf("rc = %d", r.ExitCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if r := withMacLimit(ctx, RunOpts{}, 10*time.Millisecond, wait); r.ExitCode != 137 {
		t.Errorf("a cancelled job counts as out of time: rc = %d", r.ExitCode)
	}
}

func TestCancelledJobLeavesTheLine(t *testing.T) {
	d, sock := startTestDaemon(t)
	homeReady(d)
	hold(t, sock, macBuild)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := AcquireLeaseContext(ctx, sock, macPage, nil); done <- err }()
	time.Sleep(120 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Errorf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("still waiting after it was cancelled")
	}
	time.Sleep(100 * time.Millisecond)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.queue) != 0 {
		t.Errorf("%d jobs still in line", len(d.queue))
	}
}

func TestLightMacJobs(t *testing.T) {
	rec := []string{"./record.sh", "u:x", "part1", "600"}
	for _, c := range []struct {
		args []string
		cpus int
		want bool
	}{{rec, 1, true}, {rec, 2, true}, {rec, 0, false}, {rec, 8, false}, {[]string{"ssh", "laptop", "xcodebuild"}, 1, false}, {macSSH("cd ~/browser-tests && node a.mjs"), 1, false}} {
		if got := IsMacLight(c.args, c.cpus); got != c.want {
			t.Errorf("IsMacLight(%q, %d) = %v", c.args, c.cpus, got)
		}
	}
	d, sock := startTestDaemon(t)
	homeReady(d)
	light := Request{Op: "submit", Project: "audio", Caller: "rec", CPUs: 1, Needs: []string{"macos"}, Privacy: "local-only", MacLight: true}
	a := hold(t, sock, light)
	second, page := later(t, sock, light), later(t, sock, macPage)
	if got(second) != nil {
		t.Fatal("two recordings ran at once")
	}
	if p := got(page); p == nil || p.Assign.Node != "mac" {
		t.Fatal("a page did not start beside a recording")
	}
	a.Close()
	if got(second) == nil {
		t.Fatal("the second recording did not start after the first")
	}
}

// `compute pictures` goes to the PC, then to the Mac (two there), never to Colab or the server, and to the Mac while a game runs.
func TestPicturesGoToThePCThenTheMac(t *testing.T) {
	sp := map[string]bool{}
	for _, s := range DefaultNodeSpecs() {
		sp[s.ID] = hasAllFeatures(s.Features, []string{"pictures"})
	}
	for id, ok := range sp {
		if ok != (id == "pc" || id == "mac") {
			t.Errorf("%s takes pictures: %v", id, ok)
		}
	}
	d := &Daemon{}
	for _, privacy := range []string{"local-only", "cloud-ok"} {
		if got := d.candidateOrder(&leaseEntry{needs: []string{"pictures"}, privacy: privacy, macShared: true}); !slices.Equal(got, []string{"pc", "mac"}) {
			t.Errorf("%s: %v", privacy, got)
		}
	}
}
