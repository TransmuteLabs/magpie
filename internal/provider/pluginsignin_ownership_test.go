package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/testenv"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestInstallPluginCLIGuardsCommunityOwnership(t *testing.T) {
	setup := func(t *testing.T) (string, *atomic.Int32, func(func(context.Context, agentCLI) ([]byte, error))) {
		t.Helper()
		home := claudeHome(t)
		writePluginAuth(t, map[string]any{})
		exe := filepath.Join(home, ".grok", "bin", "grok")
		oldExe := GrokExecutable
		GrokExecutable = func() string {
			if isFile(exe) {
				return exe
			}
			return ""
		}
		t.Cleanup(func() { GrokExecutable = oldExe })
		var ran atomic.Int32
		var hook func(context.Context, agentCLI) ([]byte, error)
		oldRun := runInstaller
		runInstaller = func(ctx context.Context, c agentCLI) ([]byte, error) {
			ran.Add(1)
			if hook != nil {
				return hook(ctx, c)
			}
			if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
				return nil, err
			}
			return nil, testenv.WriteProgram(exe, "#!/bin/sh\n")
		}
		t.Cleanup(func() { runInstaller = oldRun })
		return exe, &ran, func(fn func(context.Context, agentCLI) ([]byte, error)) { hook = fn }
	}

	for _, tc := range []struct {
		name    string
		active  bool
		pending bool
	}{
		{name: "active", active: true},
		{name: "pending", pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ran, _ := setup(t)
			writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "sdk-grok", "grok", "grok", "rev-1", tc.active, tc.pending))
			err := InstallPluginCLI(t.Context(), "grok")
			if err == nil || !strings.Contains(err.Error(), "managed by an SDK plugin") {
				t.Fatalf("InstallPluginCLI(%s) = %v, want canonical SDK ownership refusal", tc.name, err)
			}
			if ran.Load() != 0 {
				t.Fatalf("companion CLI installer ran %d times despite %s SDK ownership", ran.Load(), tc.name)
			}
		})
	}

	t.Run("damaged_ownership_fails_closed", func(t *testing.T) {
		_, ran, _ := setup(t)
		writeMigrateSubscriptionOwners(t, []byte("{"))
		err := InstallPluginCLI(t.Context(), "grok")
		var failure *sdk.Error
		if !errors.As(err, &failure) || failure.Code != "store_unreadable" {
			t.Fatalf("InstallPluginCLI with damaged ownership = %v, want store_unreadable", err)
		}
		if ran.Load() != 0 {
			t.Fatalf("companion CLI installer ran %d times with damaged ownership", ran.Load())
		}
	})

	t.Run("exclusive_transfer_lock_blocks_install", func(t *testing.T) {
		_, ran, _ := setup(t)
		err := plugin.WithSavedAuths(t.Context(), "grok", func(map[string]extensionhost.SavedSignInRecord) error {
			installErr := InstallPluginCLI(t.Context(), "grok")
			if installErr == nil || !strings.Contains(installErr.Error(), "busy") {
				t.Fatalf("InstallPluginCLI under exclusive transfer lock = %v, want busy", installErr)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if ran.Load() != 0 {
			t.Fatalf("companion CLI installer ran %d times under exclusive transfer lock", ran.Load())
		}
	})

	t.Run("untransferred_provider_holds_and_releases_shared_lock", func(t *testing.T) {
		exe, ran, setHook := setup(t)
		writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "sdk-devin", "devin", "devin", "rev-1", true, false))
		setHook(func(ctx context.Context, c agentCLI) ([]byte, error) {
			if err := plugin.WithSavedAuths(ctx, "grok", func(map[string]extensionhost.SavedSignInRecord) error {
				return errors.New("exclusive transfer entered while InstallPluginCLI held shared guard")
			}); err == nil || !strings.Contains(err.Error(), "busy") {
				t.Errorf("WithSavedAuths(grok) during InstallPluginCLI = %v, want busy", err)
			}
			release, err := plugin.GuardCommunitySubscription(ctx, "grok")
			if err != nil {
				t.Errorf("shared admission during InstallPluginCLI failed: %v", err)
			} else {
				release()
			}
			if err := plugin.WithSavedAuths(ctx, "neighbor", func(map[string]extensionhost.SavedSignInRecord) error {
				return nil
			}); err != nil {
				t.Errorf("InstallPluginCLI(grok) blocked unrelated neighbor transfer: %v", err)
			}
			if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
				return nil, err
			}
			return nil, testenv.WriteProgram(exe, "#!/bin/sh\n")
		})
		if err := InstallPluginCLI(t.Context(), "grok"); err != nil {
			t.Fatalf("InstallPluginCLI for untransferred grok failed: %v", err)
		}
		if ran.Load() != 1 || !isFile(exe) {
			t.Fatalf("untransferred grok install: ran=%d exists=%v", ran.Load(), isFile(exe))
		}
		if err := plugin.WithSavedAuths(t.Context(), "grok", func(map[string]extensionhost.SavedSignInRecord) error {
			return nil
		}); err != nil {
			t.Fatalf("InstallPluginCLI leaked community guard lock after return: %v", err)
		}
	})

	t.Run("rollback_restores_install", func(t *testing.T) {
		exe, ran, _ := setup(t)
		writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "sdk-grok", "grok", "grok", "rev-1", false, false))
		if err := InstallPluginCLI(t.Context(), "grok"); err != nil {
			t.Fatalf("InstallPluginCLI after rollback failed: %v", err)
		}
		if ran.Load() != 1 || !isFile(exe) {
			t.Fatalf("rolled-back grok install: ran=%d exists=%v", ran.Load(), isFile(exe))
		}
	})
}

func TestStartPluginSignInGuardsAsyncCLIInstallBoundary(t *testing.T) {
	settled := func(t *testing.T, id string) SignInState {
		t.Helper()
		for range 500 {
			if st, _ := SignInStatus(id); st.State != "installing" {
				return st
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("async plugin CLI install never settled")
		return SignInState{}
	}

	t.Run("owned_or_locked_refused_before_cli_probe", func(t *testing.T) {
		claudeHome(t)
		writePluginAuth(t, map[string]any{})
		t.Setenv("MAGPIE_NO_ACCOUNTS", "")
		var probes, ran atomic.Int32
		oldExe, oldRun := GrokExecutable, runInstaller
		GrokExecutable = func() string {
			probes.Add(1)
			return ""
		}
		runInstaller = func(context.Context, agentCLI) ([]byte, error) {
			ran.Add(1)
			return nil, errors.New("installer must not run")
		}
		t.Cleanup(func() {
			GrokExecutable = oldExe
			runInstaller = oldRun
		})

		writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "sdk-grok", "grok", "grok", "rev-1", true, false))
		if _, err := StartPluginSignInWithContext(t.Context(), "grok", 0, nil, SignInOptions{}); err == nil || !strings.Contains(err.Error(), "managed by an SDK plugin") {
			t.Fatalf("StartPluginSignInWithContext(active) = %v, want SDK ownership refusal", err)
		}
		writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "sdk-grok", "grok", "grok", "rev-1", false, false))
		if err := plugin.WithSavedAuths(t.Context(), "grok", func(map[string]extensionhost.SavedSignInRecord) error {
			if _, startErr := StartPluginSignInWithContext(t.Context(), "grok", 0, nil, SignInOptions{}); startErr == nil || !strings.Contains(startErr.Error(), "busy") {
				t.Fatalf("StartPluginSignInWithContext(busy) = %v, want busy", startErr)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if probes.Load() != 0 || ran.Load() != 0 {
			t.Fatalf("guarded start ran CLI side effects: probes=%d ran=%d", probes.Load(), ran.Load())
		}
	})

	t.Run("ownership_published_before_async_install_blocks_installer", func(t *testing.T) {
		claudeHome(t)
		t.Setenv("MAGPIE_NO_ACCOUNTS", "")
		var ran atomic.Int32
		var flip sync.Once
		oldExe, oldRun := GrokExecutable, runInstaller
		GrokExecutable = func() string {
			flip.Do(func() {
				writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "sdk-grok", "grok", "grok", "rev-2", true, false))
			})
			return ""
		}
		runInstaller = func(context.Context, agentCLI) ([]byte, error) {
			ran.Add(1)
			return nil, errors.New("installer must not run after cutover")
		}
		t.Cleanup(func() {
			GrokExecutable = oldExe
			runInstaller = oldRun
		})

		st, err := StartPluginSignInWithContext(t.Context(), "grok", 0, nil, SignInOptions{})
		if err != nil || st.State != "installing" {
			t.Fatalf("StartPluginSignInWithContext = %+v, %v", st, err)
		}
		got := settled(t, st.ID)
		if got.State != "failed" || !strings.Contains(got.Error, "managed by an SDK plugin") {
			t.Fatalf("async install after cutover settled as %+v, want failed ownership refusal", got)
		}
		if ran.Load() != 0 {
			t.Fatalf("async installer ran %d times after ownership cutover", ran.Load())
		}
	})

	t.Run("async_install_holds_shared_guard_and_releases_on_exit", func(t *testing.T) {
		claudeHome(t)
		writePluginAuth(t, map[string]any{})
		t.Setenv("MAGPIE_NO_ACCOUNTS", "")
		started, proceed := make(chan struct{}), make(chan struct{})
		releaseProceed := sync.OnceFunc(func() { close(proceed) })
		var ran atomic.Int32
		oldExe, oldRun := GrokExecutable, runInstaller
		GrokExecutable = func() string { return "" }
		runInstaller = func(ctx context.Context, _ agentCLI) ([]byte, error) {
			if ran.Add(1) == 1 {
				close(started)
			}
			select {
			case <-proceed:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, errors.New("controlled installer stop")
		}
		t.Cleanup(func() {
			releaseProceed()
			GrokExecutable = oldExe
			runInstaller = oldRun
		})

		st, err := StartPluginSignInWithContext(t.Context(), "grok", 0, nil, SignInOptions{})
		if err != nil || st.State != "installing" {
			t.Fatalf("StartPluginSignInWithContext = %+v, %v", st, err)
		}
		t.Cleanup(func() {
			releaseProceed()
			CancelSignIn(st.ID)
			settled(t, st.ID)
		})

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("async installer never started")
		}
		if err := plugin.WithSavedAuths(t.Context(), "grok", func(map[string]extensionhost.SavedSignInRecord) error {
			return errors.New("exclusive transfer entered during async companion CLI install")
		}); err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("WithSavedAuths(grok) during async install = %v, want busy", err)
		}
		if err := plugin.WithSavedAuths(t.Context(), "neighbor", func(map[string]extensionhost.SavedSignInRecord) error {
			return nil
		}); err != nil {
			t.Fatalf("async install of grok blocked unrelated neighbor: %v", err)
		}
		releaseProceed()
		got := settled(t, st.ID)
		if got.State != "failed" || !strings.Contains(got.Error, "controlled installer stop") {
			t.Fatalf("async install settled as %+v, want controlled failure", got)
		}
		if err := plugin.WithSavedAuths(t.Context(), "grok", func(map[string]extensionhost.SavedSignInRecord) error {
			return nil
		}); err != nil {
			t.Fatalf("async install leaked guard lock after completion: %v", err)
		}
	})
}
