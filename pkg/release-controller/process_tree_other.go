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

	// OcCommandDefaultTimeout bounds oc invocations whose caller does not
	// set any deadline.
	OcCommandDefaultTimeout = 15 * time.Minute

	// ChangelogCommandTimeout bounds oc changelog and bug list generation.
	ChangelogCommandTimeout = 15 * time.Minute
)

// NewProcessGroupCommand prepares a subprocess. Process groups are a
// Unix concept, so on other platforms this only applies the bounded
// wait behavior.
func NewProcessGroupCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = ocCommandWaitDelay
	return cmd
}

// ArmProcessGroupCleanup is a no-op on platforms without process groups.
func ArmProcessGroupCleanup(*exec.Cmd) {}

// StartProcessGroupSweeper is a no-op on platforms without process
// groups.
func StartProcessGroupSweeper() {}
