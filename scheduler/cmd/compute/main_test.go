package main

import "testing"

func TestCmdRunHelpExitsZeroWithoutSubmitting(t *testing.T) {
	// Point to a non-existent socket so any accidental submit attempt fails immediately.
	badSock := t.TempDir() + "/missing.sock"
	for _, tc := range []struct {
		preset string
		args   []string
	}{
		{"", []string{"--help"}},
		{"", []string{"-h"}},
		{"", []string{"--gpu", "--help"}},
		{"big", []string{"--help"}},
		{"server", []string{"-h"}},
	} {
		if rc := cmdRun(badSock, tc.preset, tc.args); rc != 0 {
			t.Errorf("cmdRun(preset=%q, args=%q) = %d, want 0", tc.preset, tc.args, rc)
		}
	}
}

func TestCanRetry503(t *testing.T) {
	if canRetry503("pool-cpu-1", "pool-cpu-1", []string{"pool-cpu-1"}, false) {
		t.Error("pinned --on pool-cpu-1 must not retry after excluding pool-cpu-1")
	}
	if canRetry503("pool-l4-1", "pool-l4-1", []string{"pool-l4-1"}, false) {
		t.Error("pinned --on pool-l4-1 must not retry after excluding pool-l4-1")
	}
	if !canRetry503("colab-cpu", "pool-cpu-1", []string{"pool-cpu-1"}, false) {
		t.Error("--on colab-cpu should still try pool-cpu2-1 when only pool-cpu-1 is excluded")
	}
	if canRetry503("colab-cpu", "pool-cpu2-1", []string{"pool-cpu-1", "pool-cpu2-1"}, false) {
		t.Error("--on colab-cpu must not retry once both Colab CPUs are excluded")
	}
	if canRetry503("pool-l4-1", "pool-l4-1", []string{"pool-l4-1"}, true) {
		t.Error("--on colab-gpu (= pool-l4-1) must not retry once the GPU is excluded")
	}
	if !canRetry503("", "pool-l4-1", []string{"pool-l4-1"}, false) {
		t.Error("unpinned GPU job should still be allowed to spill")
	}
	if canRetry503("", "pool-l4-1", []string{"pool-l4-1"}, true) {
		t.Error("a GPU-only job must not be re-queued with nowhere to run")
	}
}
