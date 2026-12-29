//go:build !unix

package releasecontroller

import (
	"context"
	"os/exec"
	"time"
)

const (
	// ocCommandWaitDelay bounds how long Wait may block on the command's
	// I/O pipes after the process has exited.
	ocCommandWaitDelay = 30 * time.Second

	// ocCommandDefaultTimeout bounds oc invocations whose caller does not
	// set any deadline.
	ocCommandDefaultTimeout = 15 * time.Minute

	// changelogCommandTimeout bounds oc changelog and bug list generation.
	changelogCommandTimeout = 15 * time.Minute
)

// newProcessGroupCommand prepares a subprocess. Process groups are a
// Unix concept, so on other platforms this only applies the bounded
// wait behavior.
func newProcessGroupCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = ocCommandWaitDelay
	return cmd
}

// armProcessGroupCleanup is a no-op on platforms without process groups.
func armProcessGroupCleanup(*exec.Cmd) {}

// StartProcessGroupSweeper is a no-op on platforms without process
// groups.
func StartProcessGroupSweeper() {}
