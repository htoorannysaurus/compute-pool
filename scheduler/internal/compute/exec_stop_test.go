package compute

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A stopped job's helper gets the chance to stop the job on the other machine.
func TestStopLetsTheHelperCleanUp(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "cleaned")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	execWith503Capture(ctx, "bash", []string{"-c", `trap 'echo yes > "$0"; exit 143' TERM; while :; do sleep 0.05; done`, mark}, t.TempDir(), nil)
	if _, err := os.Stat(mark); err != nil {
		t.Fatal("the helper was killed before it could clean up")
	}
}
