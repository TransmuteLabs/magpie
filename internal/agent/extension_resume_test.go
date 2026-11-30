package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/filelock"
	"github.com/yetone/magpie/internal/testenv"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestExtensionResumeUsesOwnedConnectedProfile(t *testing.T) {
	host, _ := launchAgentFixture(t, launchAgentDescriptor())
	if _, err := PrepareExtensionResume(t.Context(), "foreign", "fixture-launch"); err == nil {
		t.Fatal("foreign module borrowed an agent profile")
	}
	if _, err := PrepareExtensionResume(t.Context(), "fixture.agent", "fixture-launch"); err == nil {
		t.Fatal("disconnected profile silently launched outside the SDK")
	}
	selected := Starter("fixture-launch")
	if _, err := selected.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareExtensionResume(t.Context(), "fixture.agent", "fixture-launch")
	if err != nil || !prepared.Starting.Active || len(prepared.Starting.Env) != 2 {
		t.Fatal("owned profile lost its SDK environment", prepared, err)
	}
	if _, err := PrepareExtensionResume(t.Context(), "fixture.agent", "fixture-start"); err == nil {
		t.Fatal("resume selected a profile through an alias")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(prepared.Recheck(ctx), context.Canceled) {
		t.Fatal("canceled resume retained launch authority")
	}
	if err := selected.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if prepared.Recheck(t.Context()) == nil {
		t.Fatal("old launch survived profile disconnection")
	}
	if _, err := selected.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	prepared, err = PrepareExtensionResume(t.Context(), "fixture.agent", "fixture-launch")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := host.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Recheck(t.Context()); err != nil {
		t.Fatal("checked launch requires a live helper after CLI exec preparation", err)
	}
}

func TestExtensionResumeRechecksCurrentOwnerAfterHelpersStop(t *testing.T) {
	for _, change := range []string{"off", "off-on", "config", "package", "remove"} {
		t.Run(change, func(t *testing.T) {
			host, _ := launchAgentFixture(t, launchAgentDescriptor())
			if _, err := Starter("fixture-launch").ConnectHow(); err != nil {
				t.Fatal(err)
			}
			prepared, err := PrepareExtensionResume(t.Context(), "fixture.agent", "fixture-launch")
			if err != nil {
				t.Fatal(err)
			}
			if err := host.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := prepared.Recheck(t.Context()); err != nil {
				t.Fatal("unchanged owner requires a running helper", err)
			}
			host = extension.Default()
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := host.Close(ctx); err != nil {
					t.Error(err)
				}
			})
			switch change {
			case "off", "off-on":
				if err := host.SetEnabled(t.Context(), "fixture.agent", false); err != nil {
					t.Fatal(err)
				}
				if change == "off-on" {
					if err := host.SetEnabled(t.Context(), "fixture.agent", true); err != nil {
						t.Fatal(err)
					}
				}
			case "config":
				config, err := host.ModuleConfig(t.Context(), "fixture.agent")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := host.CompareAndSwapModuleConfig(t.Context(), "fixture.agent", config.Version, json.RawMessage(`{"changed":true}`)); err != nil {
					t.Fatal(err)
				}
			case "package":
				replaceAgentFixture(t, host, launchAgentDescriptor(), "1.0.1", 5)
			case "remove":
				if err := host.Remove(t.Context(), "fixture.agent"); err != nil {
					t.Fatal(err)
				}
			}
			err = prepared.Recheck(t.Context())
			if err == nil {
				t.Fatal("resume retained authority after current SDK owner changed", change)
			}
			if (change == "config" || change == "package" || change == "off-on") && !errors.Is(err, extension.ErrActionChanged) {
				t.Fatal("replacement did not report stale launch authority", err)
			}
			if change == "off-on" {
				if _, err := PrepareExtensionResume(t.Context(), "fixture.agent", "fixture-launch"); err != nil {
					t.Fatal("re-enabled owner could not prepare a fresh launch", err)
				}
			}
		})
	}
}

func TestExtensionResumeRejectsEditedLaunch(t *testing.T) {
	host, _ := launchAgentFixture(t, launchAgentDescriptor())
	if _, err := Starter("fixture-launch").ConnectHow(); err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareExtensionResume(t.Context(), "fixture.agent", "fixture-launch")
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	captured := prepared.Starting
	for _, field := range []string{"bin", "env", "args", "model", "flag", "plain", "active", "err"} {
		t.Run(field, func(t *testing.T) {
			prepared.Starting = captured
			prepared.Starting.Env = slices.Clone(captured.Env)
			prepared.Starting.Args = slices.Clone(captured.Args)
			prepared.Starting.Plain = slices.Clone(captured.Plain)
			switch field {
			case "bin":
				prepared.Starting.Bin = "unrelated"
			case "env":
				prepared.Starting.Env[0] = "FIXTURE_URL=http://unrelated.invalid"
			case "args":
				prepared.Starting.Args[1] = "plain"
			case "model":
				prepared.Starting.Model = "unrelated"
			case "flag":
				prepared.Starting.Flag = "--unrelated"
			case "plain":
				prepared.Starting.Plain = append(prepared.Starting.Plain, "resume")
			case "active":
				prepared.Starting.Active = false
			case "err":
				prepared.Starting.Err = errors.New("launch failed")
			}
			if err := prepared.Recheck(t.Context()); !errors.Is(err, extension.ErrActionChanged) {
				t.Fatal("edited prepared launch retained SDK authority", field, err)
			}
		})
	}
	prepared.Starting = captured
	if err := prepared.Recheck(t.Context()); err != nil {
		t.Fatal("unchanged launch was invalidated", err)
	}
}

func TestExtensionResumeOwnerStopsAtDeadline(t *testing.T) {
	host, _ := launchAgentFixture(t, launchAgentDescriptor())
	if _, err := Starter("fixture-launch").ConnectHow(); err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareExtensionResume(t.Context(), "fixture.agent", "fixture-launch")
	if err != nil {
		t.Fatal(err)
	}
	unlock, held := filelock.Lock(filepath.Join(host.Namespace(), "catalog.lock"), time.Second)
	if !held {
		t.Fatal("could not hold the SDK catalog lock")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- prepared.Recheck(ctx) }()
	select {
	case err := <-done:
		unlock()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("prepared launch returned %v instead of the deadline", err)
		}
	case <-time.After(3 * time.Second):
		unlock()
		<-done
		t.Fatal("prepared launch waited for the catalog after the deadline")
	}
	if err := prepared.Recheck(t.Context()); err != nil {
		t.Fatal("a canceled check broke the existing launch binding", err)
	}
}

func installPackagedLaunchFixture(t *testing.T, executable string, includeBin bool) (*extension.Manager, extension.Installed) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	desc := sdk.AgentDescriptor{
		ID:      "fixture-packaged",
		Name:    "Fixture packaged",
		Bin:     "fixture-packaged",
		Aliases: []string{"fixture-pkg"},
		Launch: &sdk.AgentLaunch{
			Executable: executable,
			Env:        map[string]string{"FIXTURE_URL": "{url}", "FIXTURE_KEY": "{key}"},
			Args:       map[string]string{"--mode": "sdk"},
			Plain:      []string{"login"},
		},
	}
	minor := 5
	if executable != "" {
		minor = sdk.AgentLaunchExecutableAPIMinor
	}
	host, source := prepareAgentWorkerFixture(t, ctx, desc, "../extension/testdata/actionworker", minor)
	if includeBin {
		rel := "bin/fixture-packaged"
		if executable != "" {
			rel = executable
		}
		target := filepath.Join(source, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	entry, err := host.Install(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	t.Setenv("SHELL", "/bin/bash")
	if runtime.GOOS != "windows" {
		testenv.Program(t, filepath.Join(home, ".local", "bin", "zsh"), "#!/bin/sh\nexit 1\n")
	}
	for _, name := range []string{".bashrc", ".bash_profile", ".zshrc"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("# personal\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	return host, entry
}

func TestExtensionPackagedProfileAdoptsAndReleasesTheOriginalCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX launcher")
	}
	descriptor := sdk.AgentDescriptor{
		ID: "fixture-devin", Name: "Fixture Devin", Bin: "devin",
		Profile: &sdk.AgentProfile{Target: "devin"},
		Launch: &sdk.AgentLaunch{
			Executable: "launcher", Env: map[string]string{"FIXTURE_URL": "{url}"},
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	host, source := prepareAgentWorkerFixture(t, ctx, descriptor, "../extension/testdata/actionworker",
		sdk.AgentProfileExecutableAPIMinor)
	if err := os.WriteFile(filepath.Join(source, "launcher"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	installed, err := host.Install(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", "/bin/bash")
	home, _ := os.UserHomeDir()
	for _, name := range []string{".bashrc", ".bash_profile", ".zshrc"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("# personal\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := Find(descriptor.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	owner := Starter("devin")
	if owner == nil || owner.ID != descriptor.ID {
		t.Fatal("the ordinary Devin command lost its connected SDK profile")
	}
	start, err := PrepareExtensionStart(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(host.Namespace(), filepath.FromSlash(installed.Directory), "launcher")
	if start == nil || !start.Starting.Active || start.Starting.Bin != "devin" || start.Starting.Path != want {
		t.Fatalf("adopted command did not select the verified packaged launcher: %+v", start)
	}
	if !start.Starting.PlainUsesPATH {
		t.Fatal("plain invocations would reenter the packaged launcher")
	}
	if err := start.Recheck(ctx); err != nil {
		t.Fatal(err)
	}
	if err := owner.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if owner := Starter("devin"); owner != nil && owner.ID == descriptor.ID {
		t.Fatal("disconnected profile still owns the ordinary Devin command")
	}
	start, err = PrepareExtensionStart(ctx, owner)
	if err != nil || start == nil || start.Starting.Active || start.Starting.Path != "" {
		t.Fatalf("disconnected wrapper does not fall back to Devin on PATH: %+v %v", start, err)
	}
}

func TestExtensionAgentPackagedExecutableLifecycleAndRecheck(t *testing.T) {
	host, entry := installPackagedLaunchFixture(t, "bin/fixture-packaged", true)
	wantPath := filepath.Join(host.Namespace(), filepath.FromSlash(entry.Directory), filepath.FromSlash("bin/fixture-packaged"))

	a, err := Find("fixture-pkg")
	if err != nil {
		t.Fatal(err)
	}
	if !a.Detected() || a.Launch == nil || a.Launch() != "magpie fixture-packaged run" {
		t.Fatal("packaged executable agent missed ordinary detection or its launch command")
	}
	if start := a.Start(); start.Err != nil || start.Active || start.Path != wantPath {
		t.Fatalf("disconnected packaged Start = %+v, want Path=%q Active=false", start, wantPath)
	}
	disconnectedPrepared, err := PrepareExtensionStart(t.Context(), a)
	if err != nil || disconnectedPrepared.Starting.Active || disconnectedPrepared.Starting.Path != wantPath {
		t.Fatalf("disconnected PrepareExtensionStart = (%+v, %v)", disconnectedPrepared, err)
	}
	if err := disconnectedPrepared.Recheck(t.Context()); err != nil {
		t.Fatalf("disconnected Recheck failed: %v", err)
	}

	// Cheap detection stays inventory-backed on tamper while Connect prepare verifies the package.
	if err := os.WriteFile(wantPath, []byte("#!/bin/sh\necho tampered\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !a.Detected() {
		t.Fatal("periodic detection unexpectedly hashed packaged executable")
	}
	if _, err := a.ConnectHow(); err == nil {
		t.Fatal("Connect accepted tampered packaged executable")
	}
	if err := os.WriteFile(wantPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := a.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	if start := a.Start(); start.Err != nil || !start.Active || start.Path != wantPath {
		t.Fatalf("connected packaged Start = %+v, want Path=%q Active=true", start, wantPath)
	}
	prepared, err := PrepareExtensionStart(t.Context(), a)
	if err != nil || !prepared.Starting.Active || prepared.Starting.Path != wantPath {
		t.Fatalf("connected PrepareExtensionStart = (%+v, %v)", prepared, err)
	}
	if err := host.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Recheck(t.Context()); err != nil {
		t.Fatalf("Recheck failed after helper close: %v", err)
	}
	reopened := extension.Default()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := reopened.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	a, err = Find("fixture-pkg")
	if err != nil {
		t.Fatal(err)
	}
	prepared, err = PrepareExtensionStart(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}

	prepared.Starting.Path = wantPath + ".other"
	if err := prepared.Recheck(t.Context()); err == nil {
		t.Fatal("Recheck accepted mutated Starting.Path")
	}
	prepared.Starting.Path = wantPath

	// Tampering after preparation fails the final Recheck exec fence while Disconnect still recovers.
	if err := os.WriteFile(wantPath, []byte("#!/bin/sh\necho tampered\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Recheck(t.Context()); err == nil {
		t.Fatal("Recheck accepted tampered packaged executable")
	}
	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect failed to recover after packaged executable tamper: %v", err)
	}
}

func TestExtensionAgentPathDeclarationNeverSilentlySwitchesToPackagedFile(t *testing.T) {
	installPackagedLaunchFixture(t, "", true)
	a, err := Find("fixture-pkg")
	if err != nil {
		t.Fatal(err)
	}
	if a.Detected() {
		t.Fatal("PATH-only SDK agent unexpectedly detected a packaged file without opt-in")
	}
	if start := a.Start(); start.Err != nil || start.Path != "" {
		t.Fatalf("PATH-only SDK agent Start = %+v, want empty Path", start)
	}
	prepared, err := PrepareExtensionStart(t.Context(), a)
	if err != nil || prepared.Starting.Path != "" {
		t.Fatalf("PATH-only SDK agent PrepareExtensionStart = (%+v, %v), want empty Path", prepared, err)
	}
}
