//go:build linux

package releasecontroller

import (
	"context"
	"errors"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// becomeSubreaper makes this process the reaper target for orphaned
// descendants, mirroring the container situation in which the
// release-controller runs as PID 1 and inherits every process whose
// parent dies.
func becomeSubreaper(t *testing.T) {
	t.Helper()
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Skipf("cannot set subreaper: %v", err)
	}
}

// waitForGroupGone sweeps until no member of the process group is left,
// neither alive nor as an unreaped zombie.
func waitForGroupGone(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		sweepProcessGroups()
		if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("processes from group %d were not swept", pgid)
}

func TestProcessGroupSweepReapsOrphanedGrandchildren(t *testing.T) {
	becomeSubreaper(t)

	cmd := newProcessGroupCommand(context.Background(), "sh", "-c", "sleep 300 & sleep 300 & exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	armProcessGroupCleanup(cmd)
	pgid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}

	// The two `sleep 300` processes are now orphaned and were reparented
	// to this process. The sweeper must kill them and reap the zombies;
	// without it they would linger forever and keep counting towards the
	// pids cgroup limit, which is how the release-controller-api pods
	// accumulated thousands of defunct git processes.
	waitForGroupGone(t, pgid)
}

func TestProcessGroupCancelKillsGrandchildren(t *testing.T) {
	becomeSubreaper(t)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	cmd := newProcessGroupCommand(ctx, "sh", "-c", "sleep 300 & sleep 300")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	armProcessGroupCleanup(cmd)
	pgid := cmd.Process.Pid
	// Depending on whether the process wait or the context watcher wins
	// the race, Wait reports either the context error or the process's
	// "signal: killed" exit status; both mean the command was aborted.
	if err := cmd.Wait(); err == nil {
		t.Fatal("expected Wait to return an error for a timed-out command")
	}

	// The context cancellation must have killed the whole process group,
	// not only the process spawned directly, and the sweeper must have
	// reaped what is left of it.
	waitForGroupGone(t, pgid)
}
