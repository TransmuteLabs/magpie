package cli

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestStopRuntimeHelpersSingleRunAndBounds(t *testing.T) {
	reset := func(t *testing.T) {
		t.Helper()
		oldSDK, oldHosts := stopSDKHook, endHostsHook
		oldHostsWait := hostsOnSignal
		clear := func() {
			runtimeStop.mu.Lock()
			runtimeStop.done = nil
			runtimeStop.mu.Unlock()
		}
		clear()
		t.Cleanup(func() {
			clear()
			stopSDKHook, endHostsHook = oldSDK, oldHosts
			hostsOnSignal = oldHostsWait
		})
	}

	t.Run("single_run_across_gui_exit_and_signal", func(t *testing.T) {
		reset(t)
		var order []string
		var sdkCalls, hostCalls atomic.Int32
		stopSDKHook = func() { sdkCalls.Add(1); order = append(order, "sdk") }
		endHostsHook = func() { hostCalls.Add(1); order = append(order, "hosts") }

		stopRuntimeHelpers(hostsOnSignal) // GUI OnShutdown / quitBy
		stopRuntimeHelpers(0)             // Linux/Windows Main -> exit(0)
		stopRuntimeHelpers(hostsOnSignal) // SIGHUP die

		if !slices.Equal(order, []string{"sdk", "hosts"}) || sdkCalls.Load() != 1 || hostCalls.Load() != 1 {
			t.Fatalf("order=%v sdk=%d hosts=%d, want [sdk hosts] 1 1", order, sdkCalls.Load(), hostCalls.Load())
		}
	})

	t.Run("bounded_timeout_does_not_reenter_or_hang_exit", func(t *testing.T) {
		reset(t)
		hostsOnSignal = 30 * time.Millisecond
		var sdkCalls, hostCalls atomic.Int32
		releaseHost := make(chan struct{})
		t.Cleanup(func() { close(releaseHost) })
		stopSDKHook = func() { sdkCalls.Add(1) }
		endHostsHook = func() { hostCalls.Add(1); <-releaseHost }

		start := time.Now()
		stopRuntimeHelpers(hostsOnSignal)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("bounded runtime stop hung for %v", elapsed)
		}
		exitStart := time.Now()
		stopRuntimeHelpers(0)
		if elapsed := time.Since(exitStart); elapsed > 200*time.Millisecond {
			t.Fatalf("exit blocked %v after bounded GUI teardown", elapsed)
		}
		if sdkCalls.Load() != 1 || hostCalls.Load() != 1 {
			t.Fatalf("counts sdk=%d hosts=%d, want 1 each", sdkCalls.Load(), hostCalls.Load())
		}
	})

	t.Run("concurrent_callers_share_single_teardown", func(t *testing.T) {
		reset(t)
		var sdkCalls, hostCalls atomic.Int32
		entered := make(chan struct{})
		proceed := make(chan struct{})
		stopSDKHook = func() {
			if sdkCalls.Add(1) == 1 {
				close(entered)
			}
			<-proceed
		}
		endHostsHook = func() { hostCalls.Add(1) }

		firstDone := make(chan struct{})
		go func() { defer close(firstDone); stopRuntimeHelpers(200 * time.Millisecond) }()
		<-entered

		secondDone := make(chan struct{})
		go func() { defer close(secondDone); stopRuntimeHelpers(200 * time.Millisecond) }()

		select {
		case <-secondDone:
			t.Fatal("concurrent caller returned before first teardown completed")
		case <-time.After(30 * time.Millisecond):
		}
		close(proceed)
		<-firstDone
		<-secondDone
		if sdkCalls.Load() != 1 || hostCalls.Load() != 1 {
			t.Fatalf("concurrent counts sdk=%d hosts=%d, want 1 each", sdkCalls.Load(), hostCalls.Load())
		}
	})
}
