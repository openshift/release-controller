// Package pid1 reaps orphaned descendants of controller subprocesses.
package pid1

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// ReexecIfNeeded must run before starting controller work. Linux reparents
// orphaned processes (including detached git helpers) to namespace PID 1.
// Keep that role separate so wait4(-1) can never steal an oc exit status
// from the controller's os/exec calls. The child has a different PID and
// continues through main normally.
func ReexecIfNeeded() {
	if os.Getpid() != 1 {
		return
	}
	code, err := supervise("/proc/self/exe", os.Args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pid 1:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func supervise(path string, args []string) (int, error) {
	// Subscribe before starting the child so even an immediate exit is seen.
	exits := make(chan os.Signal, 1)
	signal.Notify(exits, syscall.SIGCHLD)
	defer signal.Stop(exits)
	shutdown := make(chan os.Signal, 2)
	signal.Notify(shutdown, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(shutdown)

	child, err := os.StartProcess(path, args, &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	})
	if err != nil {
		return 0, err
	}
	defer child.Release()

	for {
		select {
		case sig := <-shutdown:
			if err := child.Signal(sig); err != nil && err != os.ErrProcessDone {
				return 0, fmt.Errorf("forward %v: %w", sig, err)
			}
		case <-exits:
			// SIGCHLD can coalesce. Drain every available exit status.
			for {
				var status syscall.WaitStatus
				pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
				if err == syscall.EINTR {
					continue
				}
				if err != nil {
					return 0, fmt.Errorf("wait for children: %w", err)
				}
				if pid == 0 {
					break
				}
				if pid == child.Pid {
					if status.Signaled() {
						return 128 + int(status.Signal()), nil
					}
					return status.ExitStatus(), nil
				}
			}
		}
	}
}
