package pid1

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSupervisor(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         int
	}{
		{"exit status", "exit 42", 42},
		{"signal status", "kill -KILL $$", 137},
		{"forward TERM", `trap 'exit 23' TERM; kill -TERM "$PPID"; sleep 0.5`, 23},
		{"forward INT", `trap 'exit 24' INT; kill -INT "$PPID"; sleep 0.5`, 24},
		{"reap orphans while controller runs", `
			command -v setsid
			# Model oc exiting with ordinary and detached children still alive.
			pids=$(sh -c 'sleep 0.1 </dev/null >/dev/null 2>&1 & echo $!
				setsid sleep 0.1 </dev/null >/dev/null 2>&1 & echo $!')
			for pid in $pids; do
				# A zombie still has a proc entry until its parent waits.
				i=0
				while test -e "/proc/$pid"; do
					i=$((i+1))
					test "$i" -lt 100 || exit 2
					sleep 0.02
				done
			done
			# The controller must retain its own children's exit statuses.
			sleep 0.4
			sh -c 'exit 37' || exit $?
		`, 37},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Isolate the process-wide subreaper flag and wait4 from the test runner.
			if os.Getenv("PID1_TEST_HELPER") == "1" {
				if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
					t.Fatal(err)
				}
				code, err := supervise("/bin/sh", []string{"sh", "-ec", tc.script})
				if err != nil {
					t.Fatal(err)
				}
				os.Exit(code)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^"+t.Name()+"$")
			cmd.Env = append(os.Environ(), "PID1_TEST_HELPER=1")
			cmd.WaitDelay = time.Second
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.want {
				t.Fatalf("want exit %d, got %v: %s", tc.want, err, out)
			}
		})
	}
}
