//go:build unix

package releasecontroller

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const (
	// ocCommandWaitDelay bounds how long Wait may block on the command's
	// I/O pipes after the oc process has exited: grandchildren (git
	// processes spawned by oc) can inherit the pipe write ends and keep
	// Wait (and the HTTP handler behind it) blocked forever.
	ocCommandWaitDelay = 30 * time.Second

	// OcCommandDefaultTimeout bounds oc invocations whose caller does not
	// set any deadline, so a hung oc process cannot hold pod resources
	// (pids cgroup budget, memory) forever.
	OcCommandDefaultTimeout = 15 * time.Minute

	// ChangelogCommandTimeout bounds oc changelog and bug list generation,
	// which fetches every component repository. It mirrors the 900s
	// timeout the oc-prepare init container uses for the same operation
	// when pre-populating the git cache.
	ChangelogCommandTimeout = 15 * time.Minute

	// sweepInterval is how often the sweeper checks pending process
	// groups for leftover processes.
	sweepInterval = 200 * time.Millisecond

	// sweepMaxAge bounds how long a process group can stay in the
	// sweeper's pending set, even if something goes wrong while draining
	// it.
	sweepMaxAge = 24 * time.Hour
)

// pendingSweeps tracks the process groups of commands that have been
// waited for already but may still contain leftover (grandchild)
// processes. The background sweeper kills and reaps them until the
// groups are empty.
var pendingSweeps sync.Map // map[int]time.Time: pgid -> time queued

// NewProcessGroupCommand prepares a subprocess that runs in its own
// process group so that the whole child tree (the command itself plus
// any processes it spawns, e.g. git processes spawned by oc) can be
// signalled, killed and reaped as a unit.
func NewProcessGroupCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = ocCommandWaitDelay
	return cmd
}

// ArmProcessGroupCleanup ensures no process left behind in cmd's process
// group can escape:
//
//   - when the command's context is done, the whole group is killed
//     (not just the command itself), and
//   - once the command has been waited for, the group is queued for the
//     background sweeper, which kills and reaps orphaned members.
//
// It must be called after a successful Start, before Wait.
func ArmProcessGroupCleanup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
	cmd.Cancel = func() error {
		// Kill the whole process group so grandchildren die with the
		// command itself. ESRCH means the group is already empty.
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	pendingSweeps.Store(pgid, time.Now())
}

// StartProcessGroupSweeper starts a background goroutine that kills and
// reaps processes left behind in the process groups of completed
// commands.
//
// This is required to prevent orphaned grandchildren (git processes
// spawned by oc) from accumulating as zombies: the release-controller
// runs as the container's PID 1 and therefore inherits every process
// whose parent dies, but a Go process never reaps children it did not
// wait for itself. Zombies still count towards the pod cgroup's pids
// limit, so enough of them eventually cause every fork and
// pthread_create in the pod to fail with EAGAIN, which makes oc abort
// with "runtime/cgo: pthread_create failed" and renders the release
// pages' changelog and Node Image Info sections unusable.
func StartProcessGroupSweeper() {
	go func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for range ticker.C {
			sweepProcessGroups()
		}
	}()
}

// sweepProcessGroups kills and reaps all leftover processes in pending
// process groups and drops the groups once they are empty.
func sweepProcessGroups() {
	now := time.Now()
	pendingSweeps.Range(func(key, value any) bool {
		pgid, queued := key.(int), value.(time.Time)

		// Kill anything still alive in the group. ESRCH means the group
		// no longer has any members (alive or zombie) at all.
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				pendingSweeps.Delete(key)
				return true
			}
		}

		// Reap zombies in the group. Its members are children of this
		// process now that their original parent (the command we
		// spawned) has exited. Wait until there are no unwaited children
		// left in the group before dropping it.
		var status syscall.WaitStatus
		for {
			pid, err := syscall.Wait4(-pgid, &status, syscall.WNOHANG, nil)
			if err != nil {
				if errors.Is(err, syscall.ECHILD) {
					// No unwaited children are left in the group.
					pendingSweeps.Delete(key)
				}
				break
			}
			if pid <= 0 {
				// Children are still alive; try again on the next pass.
				break
			}
		}

		if now.Sub(queued) > sweepMaxAge {
			// Do not track groups forever even if draining goes wrong.
			pendingSweeps.Delete(key)
		}
		return true
	})
}
