package gui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/settings"
)

// Wails may terminate without returning to Run (macOS). Its shutdown
// callback itself must drain the gateway, including a non-handover update.
// The Web shutdown integration test exercises the shared drain and resume;
// this guard covers the native callback even in a headless test build.
func TestDesktopShutdownDrainsGateway(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "app.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "OnShutdown" {
			return true
		}
		fn, ok := kv.Value.(*ast.FuncLit)
		if !ok {
			return true
		}
		for _, stmt := range fn.Body.List {
			if _, branch := stmt.(*ast.IfStmt); branch {
				break
			}
			e, ok := stmt.(*ast.ExprStmt)
			if !ok {
				continue
			}
			call, ok := e.X.(*ast.CallExpr)
			if !ok {
				continue
			}
			name, ok := call.Fun.(*ast.Ident)
			if ok && name.Name == "stopServing" {
				found = true
				break
			}
		}
		return false
	})
	if !found {
		t.Fatal("desktop shutdown does not wait for the gateway to save Claude sessions")
	}
}

// Desktop shutdown must stop SDK workers and plugin hosts across normal quit,
// non-handover update restart, handover update, and handover deadline exit,
// running teardown after restoreAgentsOnQuit finishes so agent restore can
// still start or use an SDK worker before shutdown fences it.
func TestDesktopShutdownStopsRuntimeAcrossRoutes(t *testing.T) {
	setup := func(t *testing.T) *[]string {
		t.Helper()
		sandboxHome(t)
		s := settings.Load()
		s.RestoreOnQuit = true
		if err := settings.Save(s); err != nil {
			t.Fatal(err)
		}
		oldStop, oldProbes := StopRuntime, shutdownEndProbes
		oldCodex, oldRelay, oldPort := shutdownEndCodex, shutdownRelayCodex, shutdownPortCodex
		oldRestoreFn, oldInstall := shutdownRestoreAgents, shutdownInstallUpdate
		oldServed, oldDetect, oldRestore := servedHere, quitDetect, quitRestore
		oldExit := handoverOSExit
		oldHanded, oldRestart := handedOver.Load(), restartArranged.Load()
		t.Cleanup(func() {
			StopRuntime, shutdownEndProbes = oldStop, oldProbes
			shutdownEndCodex, shutdownRelayCodex, shutdownPortCodex = oldCodex, oldRelay, oldPort
			shutdownRestoreAgents, shutdownInstallUpdate = oldRestoreFn, oldInstall
			servedHere, quitDetect, quitRestore = oldServed, oldDetect, oldRestore
			handoverOSExit = oldExit
			handedOver.Store(oldHanded)
			restartArranged.Store(oldRestart)
		})

		var steps []string
		handedOver.Store(false)
		restartArranged.Store(false)
		servedHere = func() bool { return true }
		shutdownEndProbes = func() { steps = append(steps, "probes") }
		shutdownEndCodex = func() (bool, error) { steps = append(steps, "codex-end"); return true, nil }
		shutdownRelayCodex = func() error { steps = append(steps, "codex-relay"); return nil }
		shutdownPortCodex = func(time.Duration) { steps = append(steps, "codex-port") }
		shutdownRestoreAgents = restoreAgentsOnQuit
		quitDetect = func() []*agent.Agent { return []*agent.Agent{{ID: "sdk-agent", Name: "SDK Agent"}} }
		quitRestore = func([]*agent.Agent) ([]string, error) {
			steps = append(steps, "restore-agents")
			return []string{"sdk-agent"}, nil
		}
		shutdownInstallUpdate = func() { steps = append(steps, "install-update") }
		StopRuntime = func() { steps = append(steps, "stop-runtime") }
		return &steps
	}

	t.Run("normal_quit_restores_before_stop", func(t *testing.T) {
		steps := setup(t)
		workerActive := false
		quitRestore = func([]*agent.Agent) ([]string, error) {
			workerActive = true // simulates SDK worker recreation during restore
			*steps = append(*steps, "restore-agents")
			return []string{"sdk-agent"}, nil
		}
		StopRuntime = func() {
			if !workerActive {
				t.Error("StopRuntime ran before restoreAgentsOnQuit recreated worker")
			}
			workerActive = false
			*steps = append(*steps, "stop-runtime")
		}
		finishDesktopShutdown()
		want := []string{"probes", "codex-end", "codex-relay", "codex-port", "restore-agents", "install-update", "stop-runtime"}
		if !slices.Equal(*steps, want) || workerActive {
			t.Fatalf("normal quit steps=%v workerActive=%v, want %v false", *steps, workerActive, want)
		}
	})

	t.Run("non_handover_update", func(t *testing.T) {
		steps := setup(t)
		restartArranged.Store(true)
		finishDesktopShutdown()
		want := []string{"probes", "codex-end", "codex-relay", "codex-port", "install-update", "stop-runtime"}
		if !slices.Equal(*steps, want) {
			t.Fatalf("non-handover update steps=%v, want %v", *steps, want)
		}
	})

	t.Run("handover", func(t *testing.T) {
		steps := setup(t)
		handedOver.Store(true)
		finishDesktopShutdown()
		want := []string{"probes", "stop-runtime"}
		if !slices.Equal(*steps, want) {
			t.Fatalf("handover steps=%v, want %v", *steps, want)
		}
	})

	t.Run("handover_watchdog_quitBy", func(t *testing.T) {
		steps := setup(t)
		handedOver.Store(true)
		exitCode := -1
		handoverOSExit = func(code int) {
			exitCode = code
			*steps = append(*steps, "os-exit")
		}
		exitAfterHandover(0)
		want := []string{"probes", "stop-runtime", "os-exit"}
		if !slices.Equal(*steps, want) || exitCode != 0 {
			t.Fatalf("handover watchdog steps=%v exitCode=%d, want %v 0", *steps, exitCode, want)
		}
	})
}
