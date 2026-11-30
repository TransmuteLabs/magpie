package gui

import (
	"log"
	"time"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/proc"
)

// StopRuntime stops the process's SDK workers and plugin hosts once,
// bounded for shutdown. cli wires it before starting the desktop app so
// Wails OnShutdown (which exits directly on macOS), handover quitBy, and
// cli's exit, signal, and reexec paths share a single teardown owner.
var StopRuntime func()

// hooks, vars for shutdown tests
var (
	shutdownEndProbes     = proc.EndProbes
	shutdownEndCodex      = agent.EndCodexFailover
	shutdownRelayCodex    = agent.RelayOpenCodex
	shutdownPortCodex     = agent.PortCodexRollouts
	shutdownRestoreAgents = restoreAgentsOnQuit
	shutdownInstallUpdate = func() { updates.install(false) }
)

func endRuntimeHelpers() {
	if stop := StopRuntime; stop != nil {
		stop()
	}
}

// finishDesktopShutdown completes Wails OnShutdown after stopServing has
// drained the gateway. StopRuntime runs last via defer so normal quit,
// non-handover update restart, and handover update all stop SDK workers
// and plugin hosts after restoreAgentsOnQuit has finished using them.
func finishDesktopShutdown() {
	defer endRuntimeHelpers()
	shutdownEndProbes()
	if handedOver.Load() {
		return
	}
	if servedHere() {
		ended, err := shutdownEndCodex()
		if err != nil {
			log.Println("codex failover:", err)
		}
		// the threads Codex has open keep the gateway's address
		// they began with: a relay serves them there on Codex's
		// own sign-in once the gateway has let go (codexrelay;
		// idkatbro on X: 503 "Unknown error" till magpie reopened)
		if ended {
			if err := shutdownRelayCodex(); err != nil {
				log.Println("codex relay:", err)
			}
		}
	}
	// the compactions magpie made in Codex's threads written as
	// Codex's own, for the threads no Codex has open: with magpie
	// gone they still go on (LukeMa on X)
	shutdownPortCodex(3 * time.Second)
	shutdownRestoreAgents()
	shutdownInstallUpdate()
}
