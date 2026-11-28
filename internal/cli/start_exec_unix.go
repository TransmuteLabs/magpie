//go:build !windows

package cli

import (
	"context"
	"fmt"
	"runtime"
	"syscall"
	"time"

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/proc"
)

var (
	startExecGOOS     = runtime.GOOS
	startNativeLoaded = extension.NativeLibraryLoaded
	startExecDirect   = syscall.Exec
	startExecWait     = startWaitOS
	// startLetGo hands the terminal and signals to the foreground child and
	// stops magpie's background helpers (probes, plugin hosts, active SDK
	// workers) before startRunChecked's final authority recheck. It uses
	// extension.Default().Close rather than extension.EndDefault so the
	// subsequent authority recheck can still inspect on-disk metadata without
	// starting workers; tests may replace it so process-wide hosts stay
	// reusable across subtests.
	startLetGo = func() error {
		leaveSignals()
		proc.EndProbes()
		plugin.EndHosts()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := extension.Default().Close(ctx); err != nil {
			return fmt.Errorf("stop SDK helpers before agent launch: %w", err)
		}
		return nil
	}
)

func startExecAvoidsInPlaceExec() bool {
	return startExecGOOS == "darwin" && startNativeLoaded()
}

// startPrepareExec runs foreground-child teardown before startRunChecked's
// final authority check whenever startExecOS will stay in-process rather than
// replacing the process via syscall.Exec. Direct-exec paths skip it.
func startPrepareExec() error {
	if !startExecAvoidsInPlaceExec() {
		return nil
	}
	return startLetGo()
}

// startExecOS runs the agent at path as name in magpie's place: the
// terminal's signals and exit code are the agent's own. On Darwin after a
// native SDK library has been dlopen'd in-process, syscall.Exec can deadlock
// in runtime_BeforeExec (Go #41702); start it as a foreground child through
// Go Start and proc.WaitFollowingStops instead.
func startExecOS(path, name string, args, env []string) error {
	if startExecAvoidsInPlaceExec() {
		return startExecWait(path, name, args, env)
	}
	return startExecDirect(path, append([]string{name}, args...), env)
}

// startWaitOS starts the agent as a foreground child without running any
// blocking teardown; startRunChecked runs startPrepareExec before the final
// authority check.
func startWaitOS(path, name string, args, env []string) error {
	return runForegroundUnix(path, name, args, env)
}
