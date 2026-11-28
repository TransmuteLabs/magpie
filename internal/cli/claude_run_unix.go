//go:build !windows

package cli

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/yetone/magpie/internal/proc"
)

// claudeRunOS starts claude and waits for it, to see what its session
// left in the user's settings.json (agent.ClaudeLaunchAfter). It runs in
// magpie's process group, so the terminal's Ctrl+C and Ctrl+\ reach it
// as they would reach claude started alone, and magpie only waits: a
// stop (Ctrl+Z) stops magpie beside it, so the shell has the terminal
// back, and fg continues both. A SIGTERM or SIGHUP sent to magpie alone
// is passed on. Its exit code is magpie's.
func claudeRunOS(bin string, args, env []string) error {
	return runForegroundUnix(bin, "", args, env)
}

// runForegroundUnix starts path (with argv[0] set to name when non-empty)
// as a foreground child in magpie's process group with its terminal and
// stdio, follows job-control stops via proc.WaitFollowingStops, and
// returns exitError for a non-zero exit or signal termination (128 + sig).
//
// Signal scope (foreground child vs in-place syscall.Exec):
//   - Signals already ignored by the parent (nohup, background jobs) stay
//     ignored in both magpie and the child.
//   - SIGINT, SIGQUIT, and SIGTSTP are caught (not ignored, so the child
//     resets them to default on exec) and not forwarded: terminal delivery
//     reaches the whole process group directly, so forwarding would
//     duplicate Ctrl+C/Ctrl+\/Ctrl+Z. A direct kill -INT/-QUIT/-TSTP to
//     magpie's PID alone is therefore not forwarded to the child.
//   - SIGTERM and SIGHUP are caught and forwarded to the child PID so a
//     direct signal to magpie reaches the child. If a supervisor or
//     terminal sends SIGTERM or SIGHUP to the entire process group, the
//     child receives the process-group signal and may also receive the
//     forwarded signal.
//   - Other signals sent directly to magpie's PID (for example SIGUSR1 or
//     SIGKILL) are not forwarded, and signal termination is reported via
//     exitError{128 + sig} rather than in-place exec's PID/wait-status
//     identity.
func runForegroundUnix(path, name string, args, env []string) error {
	cmd := proc.Command(path, args...)
	if name != "" {
		cmd.Args[0] = name
	}
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Caught rather than ignored: an ignored signal stays ignored in the child.
	// Signals already ignored by the parent (nohup, background job) stay ignored.
	var forward []os.Signal
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGQUIT, syscall.SIGTSTP, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			forward = append(forward, s)
		}
	}
	var sigs chan os.Signal
	if len(forward) > 0 {
		sigs = make(chan os.Signal, 8)
		signal.Notify(sigs, forward...)
	}
	if err := cmd.Start(); err != nil {
		if sigs != nil {
			signal.Stop(sigs)
		}
		return err
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	if sigs != nil {
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				case s := <-sigs:
					select {
					case <-stop:
						return
					default:
					}
					if s == syscall.SIGTERM || s == syscall.SIGHUP {
						_ = cmd.Process.Signal(s)
					}
				}
			}
		}()
	} else {
		close(done)
	}
	code, err := proc.WaitFollowingStops(cmd)
	if sigs != nil {
		signal.Stop(sigs)
	}
	close(stop)
	<-done
	if err != nil {
		return err
	}
	if code != 0 {
		return exitError{code: code}
	}
	return nil
}
