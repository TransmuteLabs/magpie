//go:build !windows

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/proc"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/sessions"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	fgSignalHelperModeEnv  = "MAGPIE_CLI_TEST_FG_SIGNAL_MODE"
	fgSignalHelperReadyEnv = "MAGPIE_CLI_TEST_FG_SIGNAL_READY"
	fgSignalHelperLogEnv   = "MAGPIE_CLI_TEST_FG_SIGNAL_LOG"
)

func TestStartExecOSDispatchesDarwinNativeToForegroundChild(t *testing.T) {
	oldGOOS, oldLoaded := startExecGOOS, startNativeLoaded
	oldDirect, oldWait, oldLetGo := startExecDirect, startExecWait, startLetGo
	t.Cleanup(func() {
		startExecGOOS, startNativeLoaded = oldGOOS, oldLoaded
		startExecDirect, startExecWait, startLetGo = oldDirect, oldWait, oldLetGo
	})

	cases := []struct {
		name     string
		goos     string
		loaded   bool
		wantWait bool
	}{
		{name: "darwin-native", goos: "darwin", loaded: true, wantWait: true},
		{name: "darwin-plain", goos: "darwin", loaded: false, wantWait: false},
		{name: "linux-native", goos: "linux", loaded: true, wantWait: false},
		{name: "linux-plain", goos: "linux", loaded: false, wantWait: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			startExecGOOS = tc.goos
			startNativeLoaded = func() bool { return tc.loaded }
			directCalls, waitCalls, letGoCalls := 0, 0, 0
			var gotPath, gotName string
			var gotArgv, gotArgs, gotEnv []string
			sentinel := errors.New("sentinel-" + tc.name)
			startLetGo = func() error {
				letGoCalls++
				return nil
			}
			startExecDirect = func(argv0 string, argv []string, envv []string) error {
				directCalls++
				gotPath = argv0
				gotArgv = slices.Clone(argv)
				gotEnv = slices.Clone(envv)
				return sentinel
			}
			startExecWait = func(path, name string, args, env []string) error {
				waitCalls++
				gotPath, gotName = path, name
				gotArgs = slices.Clone(args)
				gotEnv = slices.Clone(env)
				return sentinel
			}

			if err := startPrepareExec(); err != nil {
				t.Fatalf("startPrepareExec error = %v", err)
			}
			args := []string{"run", "--flag", "value"}
			env := []string{"A=1", "B=2"}
			err := startExecOS("/usr/local/bin/opencode", "opencode", args, env)
			if !errors.Is(err, sentinel) {
				t.Fatalf("startExecOS error = %v, want %v", err, sentinel)
			}
			if tc.wantWait {
				if letGoCalls != 1 || waitCalls != 1 || directCalls != 0 {
					t.Fatalf("calls letGo=%d wait=%d direct=%d, want 1/1/0", letGoCalls, waitCalls, directCalls)
				}
				if gotPath != "/usr/local/bin/opencode" || gotName != "opencode" ||
					!slices.Equal(gotArgs, args) || !slices.Equal(gotEnv, env) {
					t.Fatalf("wait got (%q, %q, %v, %v)", gotPath, gotName, gotArgs, gotEnv)
				}
			} else {
				if letGoCalls != 0 || directCalls != 1 || waitCalls != 0 {
					t.Fatalf("calls letGo=%d direct=%d wait=%d, want 0/1/0", letGoCalls, directCalls, waitCalls)
				}
				wantArgv := append([]string{"opencode"}, args...)
				if gotPath != "/usr/local/bin/opencode" || !slices.Equal(gotArgv, wantArgv) || !slices.Equal(gotEnv, env) {
					t.Fatalf("direct got (%q, %v, %v)", gotPath, gotArgv, gotEnv)
				}
			}
		})
	}
}

func TestStartRunCheckedTeardownOrderAndMutation(t *testing.T) {
	helpHome(t)
	oldLook, oldExec := startLook, startExec
	oldGOOS, oldLoaded, oldLetGo := startExecGOOS, startNativeLoaded, startLetGo
	t.Cleanup(func() {
		startLook, startExec = oldLook, oldExec
		startExecGOOS, startNativeLoaded, startLetGo = oldGOOS, oldLoaded, oldLetGo
	})

	t.Run("darwin-native-order-and-foreground-child", func(t *testing.T) {
		startExecGOOS = "darwin"
		startNativeLoaded = func() bool { return true }
		startExec = startExecOS
		var events []string
		startLook = func(string) (string, error) {
			events = append(events, "look")
			return "/bin/sh", nil
		}
		startLetGo = func() error {
			events = append(events, "letGo")
			leaveSignals()
			return nil
		}

		outFile := filepath.Join(t.TempDir(), "checked.txt")
		t.Setenv("START_CHECKED_OUT", outFile)
		err := startRunChecked(
			agent.Starting{Bin: "opencode", Active: true, Env: []string{"MAGPIE_DARWIN_WAIT=ok"}},
			[]string{"-c", `printf '%s|%s' "$0" "$MAGPIE_DARWIN_WAIT" > "$START_CHECKED_OUT"; exit 23`},
			func() error {
				events = append(events, "check")
				return nil
			},
		)
		var exit exitError
		if !errors.As(err, &exit) || exit.code != 23 {
			t.Fatalf("startRunChecked = %v, want exitError{23}", err)
		}
		wantEvents := []string{"look", "letGo", "check"}
		if !slices.Equal(events, wantEvents) {
			t.Fatalf("events = %v, want %v (no post-check teardown)", events, wantEvents)
		}
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "opencode|ok" {
			t.Fatalf("child observed %q, want %q", string(got), "opencode|ok")
		}
	})

	t.Run("darwin-native-mutation-during-teardown-refused", func(t *testing.T) {
		startExecGOOS = "darwin"
		startNativeLoaded = func() bool { return true }
		startExec = startExecOS
		var events []string
		revokedDuringTeardown := false
		startLook = func(string) (string, error) {
			events = append(events, "look")
			return "/bin/sh", nil
		}
		startLetGo = func() error {
			events = append(events, "letGo")
			revokedDuringTeardown = true
			return nil
		}
		refusedFile := filepath.Join(t.TempDir(), "refused.txt")
		t.Setenv("START_CHECKED_OUT", refusedFile)
		refused := errors.New("revoked during teardown")
		err := startRunChecked(
			agent.Starting{Bin: "opencode", Active: true},
			[]string{"-c", `: > "$START_CHECKED_OUT"`},
			func() error {
				events = append(events, "check")
				if revokedDuringTeardown {
					return refused
				}
				return nil
			},
		)
		if !errors.Is(err, refused) {
			t.Fatalf("startRunChecked refusal = %v, want %v", err, refused)
		}
		if !slices.Equal(events, []string{"look", "letGo", "check"}) {
			t.Fatalf("events = %v, want [look letGo check]", events)
		}
		if _, statErr := os.Stat(refusedFile); !os.IsNotExist(statErr) {
			t.Fatalf("refused startRunChecked still started child: %v", statErr)
		}
	})

	t.Run("darwin-native-teardown-error-refused-before-check", func(t *testing.T) {
		startExecGOOS = "darwin"
		startNativeLoaded = func() bool { return true }
		teardownErr := errors.New("sdk helper stop timed out")
		startLook = func(string) (string, error) { return "/bin/sh", nil }
		startLetGo = func() error { return teardownErr }
		checkCalled, execCalled := false, false
		startExec = func(string, string, []string, []string) error {
			execCalled = true
			return nil
		}
		err := startRunChecked(agent.Starting{Bin: "opencode", Active: true}, nil, func() error {
			checkCalled = true
			return nil
		})
		if !errors.Is(err, teardownErr) || checkCalled || execCalled {
			t.Fatalf("teardown error = %v check=%v exec=%v", err, checkCalled, execCalled)
		}
	})

	for _, tc := range []struct {
		name   string
		goos   string
		loaded bool
	}{
		{name: "linux-native-preserves-direct-exec", goos: "linux", loaded: true},
		{name: "darwin-plain-preserves-direct-exec", goos: "darwin", loaded: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startExecGOOS = tc.goos
			startNativeLoaded = func() bool { return tc.loaded }
			var events []string
			startLook = func(string) (string, error) {
				events = append(events, "look")
				return "/fixture/agent", nil
			}
			startLetGo = func() error {
				events = append(events, "letGo")
				return nil
			}
			startExec = func(string, string, []string, []string) error {
				events = append(events, "exec")
				return nil
			}
			err := startRunChecked(agent.Starting{Bin: "opencode", Active: true}, nil, func() error {
				events = append(events, "check")
				return nil
			})
			if err != nil || !slices.Equal(events, []string{"look", "check", "exec"}) {
				t.Fatalf("direct exec events = %v err=%v, want [look check exec]", events, err)
			}
		})
	}
}

func TestStartCmdDarwinFallbackTeardownBeforeRecheck(t *testing.T) {
	helpHome(t)
	source := t.TempDir()
	entry := "worker"
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	build := proc.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin/go"), "build", "-mod=readonly", "-p=1", "-o",
		filepath.Join(source, entry), "../extension/testdata/actionworker")
	build.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, output)
	}
	manifest := sdk.Manifest{
		Schema: sdk.ManifestSchema, ID: "fixture.start-teardown", Version: "1.0.0", Runtime: "exec", Entry: entry,
		Contract: sdk.Contract{Version: sdk.APIVersion{Major: 1, Minor: 5}, Capabilities: []sdk.Capability{sdk.AgentWiring}},
		Agents: []sdk.AgentDescriptor{{
			ID: "sdk-teardown", Name: "SDK teardown", Bin: "sdk-teardown", Aliases: []string{"sdk-td"},
			Launch: &sdk.AgentLaunch{Env: map[string]string{"SDK_TD_URL": "{url}"}, Args: map[string]string{"--mode": "sdk"}},
		}},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, sdk.ManifestFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		if err := extension.Default().Close(cctx); err != nil {
			t.Error(err)
		}
	})
	if _, err := extension.Default().Install(ctx, source); err != nil {
		t.Fatal(err)
	}
	a, err := agent.Find("sdk-td")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatal(err)
	}

	oldExec, oldLook := startExec, startLook
	oldGOOS, oldLoaded, oldLetGo := startExecGOOS, startNativeLoaded, startLetGo
	t.Cleanup(func() {
		startExec, startLook = oldExec, oldLook
		startExecGOOS, startNativeLoaded, startLetGo = oldGOOS, oldLoaded, oldLetGo
	})

	var events []string
	execCalls := 0
	startLook = func(bin string) (string, error) {
		events = append(events, "look")
		return filepath.Join("/fixture", bin), nil
	}
	startExec = func(_, _ string, _, _ []string) error {
		events = append(events, "exec")
		execCalls++
		return nil
	}

	// Darwin+native admitted: real extension.Default().Close during startLetGo
	// runs before prepared.Recheck and does not poison on-disk metadata recheck.
	startExecGOOS = "darwin"
	startNativeLoaded = func() bool { return true }
	startLetGo = func() error {
		events = append(events, "letGo")
		leaveSignals()
		proc.EndProbes()
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		return extension.Default().Close(cctx)
	}
	if _, err := runOut(t, "sdk-td", "run", "hello"); err != nil {
		t.Fatalf("admitted Darwin fallback startCmd failed: %v", err)
	}
	if execCalls != 1 || !slices.Equal(events, []string{"look", "letGo", "exec"}) {
		t.Fatalf("admitted events=%v execCalls=%d, want [look letGo exec] / 1", events, execCalls)
	}

	// Mutation across teardown: disabling the package inside startLetGo must be
	// refused by prepared.Recheck before startExec.
	events = nil
	startLetGo = func() error {
		events = append(events, "letGo-disable")
		return extension.Default().SetEnabled(t.Context(), manifest.ID, false)
	}
	if _, err := runOut(t, "sdk-td", "run", "hello"); err == nil || execCalls != 1 {
		t.Fatalf("revoked startCmd reached exec after teardown disable: err=%v execCalls=%d", err, execCalls)
	}
	if !slices.Equal(events, []string{"look", "letGo-disable"}) {
		t.Fatalf("refused disable events=%v, want [look letGo-disable]", events)
	}

	// Re-enable, then mutate module config inside startLetGo: refused before startExec.
	if err := extension.Default().SetEnabled(t.Context(), manifest.ID, true); err != nil {
		t.Fatal(err)
	}
	events = nil
	startLetGo = func() error {
		events = append(events, "letGo-config")
		cfg, err := extension.Default().ModuleConfig(t.Context(), manifest.ID)
		if err != nil {
			return err
		}
		_, err = extension.Default().CompareAndSwapModuleConfig(t.Context(), manifest.ID, cfg.Version, json.RawMessage(`{"changed":true}`))
		return err
	}
	if _, err := runOut(t, "sdk-td", "run", "hello"); err == nil || execCalls != 1 {
		t.Fatalf("mutated config startCmd reached exec after teardown: err=%v execCalls=%d", err, execCalls)
	}
	if !slices.Equal(events, []string{"look", "letGo-config"}) {
		t.Fatalf("refused config events=%v, want [look letGo-config]", events)
	}

	// Re-sync and verify Linux direct-exec path does not run fallback startLetGo.
	a, err = agent.Find("sdk-td")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Sync(); err != nil {
		t.Fatal(err)
	}
	startExecGOOS = "linux"
	startNativeLoaded = func() bool { return true }
	events = nil
	startLetGo = func() error {
		events = append(events, "unexpected-letGo")
		return nil
	}
	if _, err := runOut(t, "sdk-td", "run", "hello"); err != nil || execCalls != 2 || !slices.Equal(events, []string{"look", "exec"}) {
		t.Fatalf("Linux direct startCmd: err=%v execCalls=%d events=%v", err, execCalls, events)
	}
}

func TestSessionResumeDarwinFallbackTeardownBeforeRecheck(t *testing.T) {
	home := helpHome(t)
	t.Setenv("SHELL", "/bin/bash")
	for _, name := range []string{".bashrc", ".zshrc"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("# personal\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	workDir := filepath.Join(home, "resume-work")
	storeDir := filepath.Join(home, ".fixture-resume", "jsonl")
	for _, dir := range []string{workDir, storeDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const owner = "fixture-resume-td"
	const pluginID = "fixture.resume-teardown"
	const sessionID = "resume-sess"
	journal := filepath.Join(storeDir, sessionID+".jsonl")
	writeJournal := func(dir string) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"cwd": dir})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(journal, append(body, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeJournal(workDir)

	source := t.TempDir()
	entry := "worker"
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	build := proc.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin/go"), "build", "-mod=readonly", "-p=1", "-o",
		filepath.Join(source, entry), "./testdata/resumeworker")
	build.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build resumeworker: %v\n%s", err, output)
	}
	manifest := sdk.Manifest{
		Schema: sdk.ManifestSchema, ID: pluginID, Version: "1.0.0", Runtime: "exec", Entry: entry,
		Contract: sdk.Contract{
			Version:      sdk.APIVersion{Major: 1, Minor: 10},
			Capabilities: []sdk.Capability{sdk.AgentWiring, sdk.SessionSource},
		},
		Agents: []sdk.AgentDescriptor{{
			ID: owner, Name: "Fixture resume TD", Bin: owner,
			Launch: &sdk.AgentLaunch{
				Env:  map[string]string{"FIXTURE_RESUME_TD_URL": "{url}"},
				Args: map[string]string{"--mode": "sdk"},
			},
		}},
		SessionSources: []sdk.SessionSourceDescriptor{{
			ID: "history", Agent: owner, Codec: "fixture-jsonl", Container: "jsonl",
			Transcript: true, Resume: "agent",
			AgentResume: &sdk.SessionResumeRecipe{Agent: owner, Args: []string{"resume", "{sessionId}"}},
			Stores:      []sdk.SessionSourceStore{{Slot: "main", HomeRelativePath: ".fixture-resume/jsonl"}},
			Layout:      sdk.SessionSourceLayout{Kind: "flat", IDFrom: "filename-stem"},
		}},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, sdk.ManifestFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		if err := extension.Default().Close(cctx); err != nil {
			t.Error(err)
		}
	})
	if _, err := extension.Default().Install(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := sessions.SetReads(nil, map[string]bool{owner: true}); err != nil {
		t.Fatal(err)
	}
	a, err := agent.Find(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	resumeArgs := func() []string {
		t.Helper()
		if err := sessions.PrepareSessionSources(t.Context()); err != nil {
			t.Fatal(err)
		}
		selected, ok := sessions.Find(owner, sessionID)
		if !ok || selected.Resume == "" {
			t.Fatalf("resume command missing for %s/%s: %+v", owner, sessionID, selected)
		}
		_, token, found := strings.Cut(selected.Resume, " --expected ")
		token = strings.Trim(token, "'")
		if !found || len(token) != 64 {
			t.Fatalf("unexpected resume token in %q", selected.Resume)
		}
		return []string{owner, sessionID, "--expected", token}
	}

	oldExec, oldLook := startExec, startLook
	oldGOOS, oldLoaded, oldLetGo := startExecGOOS, startNativeLoaded, startLetGo
	t.Cleanup(func() {
		startExec, startLook = oldExec, oldLook
		startExecGOOS, startNativeLoaded, startLetGo = oldGOOS, oldLoaded, oldLetGo
	})

	previousCwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	execCalls := 0
	var execArgs []string
	startLook = func(bin string) (string, error) {
		events = append(events, "look")
		return filepath.Join("/fixture", bin), nil
	}
	startExec = func(_, _ string, args, _ []string) error {
		events = append(events, "exec")
		execCalls++
		execArgs = slices.Clone(args)
		gotCwd, err := os.Getwd()
		if err != nil || !sameProgram(gotCwd, workDir) {
			t.Fatalf("resume exec cwd = %q (%v), want %q", gotCwd, err, workDir)
		}
		return nil
	}

	// Darwin+native admitted: fallback teardown runs before final plan+agent recheck.
	startExecGOOS = "darwin"
	startNativeLoaded = func() bool { return true }
	startLetGo = func() error {
		events = append(events, "letGo")
		leaveSignals()
		proc.EndProbes()
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		return extension.Default().Close(cctx)
	}
	args := resumeArgs()
	if err := sessionResumeIn(t.Context(), args); err != nil {
		t.Fatalf("admitted Darwin fallback sessionResumeIn failed: %v", err)
	}
	wantExecArgs := []string{"--mode", "sdk", "resume", sessionID}
	if execCalls != 1 || !slices.Equal(events, []string{"look", "letGo", "exec"}) || !slices.Equal(execArgs, wantExecArgs) {
		t.Fatalf("admitted resume: events=%v execCalls=%d args=%v", events, execCalls, execArgs)
	}

	// Mutation across teardown 1: disable extension during startLetGo -> refused & cwd restored.
	events = nil
	startLetGo = func() error {
		events = append(events, "letGo-disable")
		return extension.Default().SetEnabled(t.Context(), pluginID, false)
	}
	if err := sessionResumeIn(t.Context(), args); err == nil || execCalls != 1 {
		t.Fatalf("disabled resume reached exec after teardown: err=%v execCalls=%d", err, execCalls)
	}
	if !slices.Equal(events, []string{"look", "letGo-disable"}) {
		t.Fatalf("disabled resume events=%v, want [look letGo-disable]", events)
	}
	if gotCwd, err := os.Getwd(); err != nil || !sameProgram(gotCwd, previousCwd) {
		t.Fatalf("refused resume did not restore cwd: got=%q (%v) want=%q", gotCwd, err, previousCwd)
	}

	// Re-enable and re-prepare, then mutate session journal during startLetGo -> refused by plan.Recheck.
	if err := extension.Default().SetEnabled(t.Context(), pluginID, true); err != nil {
		t.Fatal(err)
	}
	args = resumeArgs()
	otherDir := filepath.Join(home, "other-work")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	events = nil
	startLetGo = func() error {
		events = append(events, "letGo-source-mutate")
		writeJournal(otherDir)
		return nil
	}
	if err := sessionResumeIn(t.Context(), args); err == nil || execCalls != 1 {
		t.Fatalf("mutated-source resume reached exec after teardown: err=%v execCalls=%d", err, execCalls)
	}
	if !slices.Equal(events, []string{"look", "letGo-source-mutate"}) {
		t.Fatalf("mutated-source resume events=%v, want [look letGo-source-mutate]", events)
	}
	if gotCwd, err := os.Getwd(); err != nil || !sameProgram(gotCwd, previousCwd) {
		t.Fatalf("mutated-source refused resume did not restore cwd: got=%q (%v) want=%q", gotCwd, err, previousCwd)
	}

	// Restore journal and verify Linux direct-exec path does not run fallback startLetGo.
	writeJournal(workDir)
	args = resumeArgs()
	startExecGOOS = "linux"
	startNativeLoaded = func() bool { return true }
	events = nil
	startLetGo = func() error {
		events = append(events, "unexpected-letGo")
		return nil
	}
	if err := sessionResumeIn(t.Context(), args); err != nil || execCalls != 2 || !slices.Equal(events, []string{"look", "exec"}) {
		t.Fatalf("Linux direct resume: err=%v execCalls=%d events=%v", err, execCalls, events)
	}
}

func TestClaudeRunTeardownOrderAndMutationAcrossPlatforms(t *testing.T) {
	home := helpHome(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if err := provider.Save(provider.Provider{
		ID: "relay", Name: "Relay", Anthropic: "https://example.test", Key: "k",
		Models: []string{"claude-opus-4-6"},
	}); err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	entry := "worker"
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	build := proc.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin/go"), "build", "-mod=readonly", "-p=1", "-o",
		filepath.Join(source, entry), "../extension/testdata/actionworker")
	build.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, output)
	}
	config := ".fixture-claude-td/settings.json"
	manifest := sdk.Manifest{
		Schema: sdk.ManifestSchema, ID: "fixture.claude-teardown", Version: "1.0.0", Runtime: "exec", Entry: entry,
		Contract: sdk.Contract{Version: sdk.APIVersion{Major: 1, Minor: 5}, Capabilities: []sdk.Capability{sdk.AgentWiring}},
		Agents: []sdk.AgentDescriptor{{
			ID: "claude-td", Name: "Claude TD", Profile: &sdk.AgentProfile{Target: "claude"},
			ConfigFiles: []string{config}, Fields: []sdk.AgentField{{Key: "model", Label: "Model"}},
			Launch: &sdk.AgentLaunch{
				Env:   map[string]string{"CLAUDE_TD_URL": "{url}"},
				Args:  map[string]string{"--settings": "{config}"},
				Model: "--model",
			},
		}},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, sdk.ManifestFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		if err := extension.Default().Close(cctx); err != nil {
			t.Error(err)
		}
	})
	if _, err := extension.Default().Install(ctx, source); err != nil {
		t.Fatal(err)
	}
	a, err := agent.Find("claude-td")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatal(err)
	}

	oldExec, oldLook := startExec, startLook
	oldGOOS, oldLoaded, oldStartLetGo := startExecGOOS, startNativeLoaded, startLetGo
	oldClaudeLetGo := claudeLetGo
	t.Cleanup(func() {
		startExec, startLook = oldExec, oldLook
		startExecGOOS, startNativeLoaded, startLetGo = oldGOOS, oldLoaded, oldStartLetGo
		claudeLetGo = oldClaudeLetGo
	})

	var events []string
	execCalls := 0
	startLook = func(bin string) (string, error) {
		events = append(events, "look")
		return filepath.Join(home, bin), nil
	}
	startExec = func(_, _ string, _, env []string) error {
		events = append(events, "exec")
		execCalls++
		if !slices.Contains(env, "CLAUDE_TD_URL="+gateway.URL()) {
			t.Fatalf("missing expected Claude gateway env: %v", env)
		}
		return exitError{code: 19}
	}

	// 1. Linux with native loaded: preserves direct exec and original claudeLetGo -> Recheck order.
	startExecGOOS = "linux"
	startNativeLoaded = func() bool { return true }
	startLetGo = func() error {
		events = append(events, "unexpected-startLetGo")
		return nil
	}
	claudeLetGo = func() {
		events = append(events, "claudeLetGo")
	}
	var exit exitError
	if _, err := runOut(t, "claude", "run"); !errors.As(err, &exit) || exit.code != 19 {
		t.Fatalf("Linux claude run = %v, want exitError{19}", err)
	}
	if execCalls != 1 || !slices.Equal(events, []string{"look", "claudeLetGo", "exec"}) {
		t.Fatalf("Linux claude events=%v execCalls=%d, want [look claudeLetGo exec] / 1", events, execCalls)
	}

	// Linux mutation during claudeLetGo must still be refused by prepared.Recheck.
	events = nil
	claudeLetGo = func() {
		events = append(events, "claudeLetGo-disable")
		if err := extension.Default().SetEnabled(t.Context(), manifest.ID, false); err != nil {
			t.Error(err)
		}
	}
	if _, err := runOut(t, "claude", "run"); err == nil || errors.As(err, &exit) || execCalls != 1 {
		t.Fatalf("Linux claude run admitted launch disabled during claudeLetGo: err=%v execCalls=%d", err, execCalls)
	}
	if !slices.Equal(events, []string{"look", "claudeLetGo-disable"}) {
		t.Fatalf("Linux refused events=%v, want [look claudeLetGo-disable]", events)
	}
	if err := extension.Default().SetEnabled(t.Context(), manifest.ID, true); err != nil {
		t.Fatal(err)
	}

	// 2. Darwin with native loaded: both startLetGo and claudeLetGo run before prepared.Recheck.
	startExecGOOS = "darwin"
	startNativeLoaded = func() bool { return true }
	events = nil
	startLetGo = func() error {
		events = append(events, "startLetGo")
		leaveSignals()
		proc.EndProbes()
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		return extension.Default().Close(cctx)
	}
	claudeLetGo = func() {
		events = append(events, "claudeLetGo")
	}
	if _, err := runOut(t, "claude", "run"); !errors.As(err, &exit) || exit.code != 19 {
		t.Fatalf("Darwin fallback claude run = %v, want exitError{19}", err)
	}
	if execCalls != 2 || !slices.Equal(events, []string{"look", "startLetGo", "claudeLetGo", "exec"}) {
		t.Fatalf("Darwin fallback claude events=%v execCalls=%d, want [look startLetGo claudeLetGo exec] / 2", events, execCalls)
	}

	// Darwin mutation during startLetGo must be refused by prepared.Recheck before startExec.
	events = nil
	startLetGo = func() error {
		events = append(events, "startLetGo-disable")
		return extension.Default().SetEnabled(t.Context(), manifest.ID, false)
	}
	claudeLetGo = func() {
		events = append(events, "claudeLetGo")
	}
	if _, err := runOut(t, "claude", "run"); err == nil || errors.As(err, &exit) || execCalls != 2 {
		t.Fatalf("Darwin claude run admitted launch disabled during startLetGo: err=%v execCalls=%d", err, execCalls)
	}
	if !slices.Equal(events, []string{"look", "startLetGo-disable", "claudeLetGo"}) {
		t.Fatalf("Darwin startLetGo-disable events=%v, want [look startLetGo-disable claudeLetGo]", events)
	}
	if err := extension.Default().SetEnabled(t.Context(), manifest.ID, true); err != nil {
		t.Fatal(err)
	}

	// Darwin mutation during claudeLetGo must also be refused by prepared.Recheck before startExec.
	events = nil
	startLetGo = func() error {
		events = append(events, "startLetGo")
		return nil
	}
	claudeLetGo = func() {
		events = append(events, "claudeLetGo-disable")
		if err := extension.Default().SetEnabled(t.Context(), manifest.ID, false); err != nil {
			t.Error(err)
		}
	}
	if _, err := runOut(t, "claude", "run"); err == nil || errors.As(err, &exit) || execCalls != 2 {
		t.Fatalf("Darwin claude run admitted launch disabled during claudeLetGo: err=%v execCalls=%d", err, execCalls)
	}
	if !slices.Equal(events, []string{"look", "startLetGo", "claudeLetGo-disable"}) {
		t.Fatalf("Darwin claudeLetGo-disable events=%v, want [look startLetGo claudeLetGo-disable]", events)
	}
}

func TestStartWaitOSPreservesArgv0ArgsEnvAndExitCode(t *testing.T) {
	oldLetGo := startLetGo
	t.Cleanup(func() { startLetGo = oldLetGo })
	letGoCalls := 0
	startLetGo = func() error {
		letGoCalls++
		return nil
	}

	outFile := filepath.Join(t.TempDir(), "argv0.txt")
	env := append(os.Environ(), "START_WAIT_OUT="+outFile, "START_WAIT_ENV=from-start-wait")
	if err := startWaitOS("/bin/sh", "custom-agent-bin", []string{"-c", `printf '%s|%s' "$0" "$START_WAIT_ENV" > "$START_WAIT_OUT"`}, env); err != nil {
		t.Fatalf("startWaitOS exit 0 failed: %v", err)
	}
	if letGoCalls != 0 {
		t.Fatalf("startWaitOS ran startLetGo %d times, want 0 (teardown must precede check)", letGoCalls)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "custom-agent-bin|from-start-wait" {
		t.Fatalf("child observed %q, want %q", string(got), "custom-agent-bin|from-start-wait")
	}

	argsFile := filepath.Join(t.TempDir(), "args.txt")
	env = append(os.Environ(), "START_WAIT_OUT="+argsFile)
	err = startWaitOS("/bin/sh", "custom-agent-bin", []string{"-c", `printf '%s|%s' "$1" "$2" > "$START_WAIT_OUT"; exit 17`, "--", "first", "second arg"}, env)
	var exit exitError
	if !errors.As(err, &exit) || exit.code != 17 || err.Error() != "" {
		t.Fatalf("startWaitOS exit 17 = %v (msg=%q), want silent exitError{17}", err, err.Error())
	}
	if letGoCalls != 0 {
		t.Fatalf("startWaitOS ran startLetGo %d times, want 0", letGoCalls)
	}
	got, err = os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "first|second arg" {
		t.Fatalf("child args = %q, want %q", string(got), "first|second arg")
	}
}

func TestStartRunCheckedDarwinForwardsDirectSIGTERMAndSIGHUP(t *testing.T) {
	helpHome(t)
	oldLook, oldExec := startLook, startExec
	oldGOOS, oldLoaded, oldLetGo := startExecGOOS, startNativeLoaded, startLetGo
	t.Cleanup(func() {
		startLook, startExec = oldLook, oldExec
		startExecGOOS, startNativeLoaded, startLetGo = oldGOOS, oldLoaded, oldLetGo
	})
	startLook = func(string) (string, error) { return "/bin/sh", nil }
	startExec = startExecOS
	startExecGOOS = "darwin"
	startNativeLoaded = func() bool { return true }
	startLetGo = func() error {
		leaveSignals()
		return nil
	}

	t.Run("direct-SIGTERM", func(t *testing.T) {
		died := deaths(t, syscall.SIGTERM)
		t.Cleanup(endProbesOnSignal(nil))

		ready := filepath.Join(t.TempDir(), "ready")
		t.Setenv("START_WAIT_READY", ready)
		done := make(chan error, 1)
		go func() {
			done <- startRunChecked(
				agent.Starting{Bin: "signal-agent", Active: true},
				[]string{"-c", `: > "$START_WAIT_READY"; exec sleep 30`},
				func() error { return nil },
			)
		}()

		waitForFile(t, ready, 3*time.Second)
		send(t, syscall.SIGTERM)
		select {
		case err := <-done:
			var exit exitError
			want := 128 + int(syscall.SIGTERM)
			if !errors.As(err, &exit) || exit.code != want {
				t.Fatalf("startRunChecked on direct SIGTERM = %v, want exitError{%d}", err, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("startRunChecked did not forward direct SIGTERM and return")
		}
		livesOn(t, died, "while foreground child handled forwarded SIGTERM")
	})

	t.Run("direct-SIGHUP", func(t *testing.T) {
		if signal.Ignored(syscall.SIGHUP) {
			t.Skip("SIGHUP is ignored in test environment")
		}
		died := deaths(t, syscall.SIGHUP)
		t.Cleanup(endProbesOnSignal(nil))

		ready := filepath.Join(t.TempDir(), "ready-hup")
		t.Setenv("START_WAIT_READY", ready)
		done := make(chan error, 1)
		go func() {
			done <- startRunChecked(
				agent.Starting{Bin: "signal-agent", Active: true},
				[]string{"-c", `: > "$START_WAIT_READY"; exec sleep 30`},
				func() error { return nil },
			)
		}()

		waitForFile(t, ready, 3*time.Second)
		send(t, syscall.SIGHUP)
		select {
		case err := <-done:
			var exit exitError
			want := 128 + int(syscall.SIGHUP)
			if !errors.As(err, &exit) || exit.code != want {
				t.Fatalf("startRunChecked on direct SIGHUP = %v, want exitError{%d}", err, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("startRunChecked did not forward direct SIGHUP and return")
		}
		livesOn(t, died, "while foreground child handled forwarded SIGHUP")
	})
}

func TestRunForegroundUnixDirectVsProcessGroupSignals(t *testing.T) {
	if mode := os.Getenv(fgSignalHelperModeEnv); mode != "" {
		runForegroundSignalHelper(t, mode)
		return
	}

	t.Run("direct-SIGINT-to-wrapper-not-forwarded", func(t *testing.T) {
		if signal.Ignored(os.Interrupt) {
			t.Skip("SIGINT is ignored in test environment")
		}
		dir := t.TempDir()
		ready := filepath.Join(dir, "ready")
		doneFlag := filepath.Join(dir, "done")
		logFile := filepath.Join(dir, "int.log")
		env := append(os.Environ(),
			"FG_READY="+ready,
			"FG_DONE="+doneFlag,
			"FG_LOG="+logFile,
		)
		done := make(chan error, 1)
		go func() {
			done <- startWaitOS("/bin/sh", "int-agent", []string{"-c", `
trap 'printf "int\n" >> "$FG_LOG"' INT
: > "$FG_READY"
while [ ! -f "$FG_DONE" ]; do
	sleep 0.05 2>/dev/null || sleep 1
done
`}, env)
		}()

		waitForFile(t, ready, 3*time.Second)
		send(t, syscall.SIGINT)
		time.Sleep(150 * time.Millisecond)
		if err := os.WriteFile(doneFlag, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("startWaitOS on direct SIGINT returned %v, want nil", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("startWaitOS did not finish after direct SIGINT")
		}
		if raw, err := os.ReadFile(logFile); err == nil && len(raw) > 0 {
			t.Fatalf("direct SIGINT to wrapper was forwarded to child: %q", string(raw))
		}
	})

	t.Run("process-group-SIGINT-single-delivery", func(t *testing.T) {
		dir := t.TempDir()
		ready := filepath.Join(dir, "ready")
		logFile := filepath.Join(dir, "count.log")
		runCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := proc.CommandContext(runCtx, os.Args[0], "-test.run=^TestRunForegroundUnixDirectVsProcessGroupSignals$", "-test.v")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Env = append(os.Environ(),
			fgSignalHelperModeEnv+"=pg-sigint",
			fgSignalHelperReadyEnv+"="+ready,
			fgSignalHelperLogEnv+"="+logFile,
		)
		if err := startWithDefaultSignals(cmd, os.Interrupt); err != nil {
			t.Fatal(err)
		}
		waited := false
		defer func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if !waited {
				_ = cmd.Wait()
			}
		}()
		waitForFile(t, ready, 5*time.Second)
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
			t.Fatalf("kill process group SIGINT: %v", err)
		}
		waited = true
		if err := cmd.Wait(); err != nil {
			t.Fatalf("process-group SIGINT helper failed: %v", err)
		}
		got, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(got)) != "1" {
			t.Fatalf("process-group SIGINT deliveries = %q, want 1", strings.TrimSpace(string(got)))
		}
	})

	t.Run("process-group-SIGTERM-terminates-child", func(t *testing.T) {
		dir := t.TempDir()
		ready := filepath.Join(dir, "ready")
		runCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := proc.CommandContext(runCtx, os.Args[0], "-test.run=^TestRunForegroundUnixDirectVsProcessGroupSignals$", "-test.v")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Env = append(os.Environ(),
			fgSignalHelperModeEnv+"=pg-sigterm",
			fgSignalHelperReadyEnv+"="+ready,
		)
		if err := startWithDefaultSignals(cmd, syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waited := false
		defer func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if !waited {
				_ = cmd.Wait()
			}
		}()
		waitForFile(t, ready, 5*time.Second)
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
			t.Fatalf("kill process group SIGTERM: %v", err)
		}
		waited = true
		if err := cmd.Wait(); err != nil {
			t.Fatalf("process-group SIGTERM helper failed: %v", err)
		}
	})

	t.Run("inherited-ignored-SIGHUP-preserved", func(t *testing.T) {
		runCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := proc.CommandContext(runCtx, os.Args[0], "-test.run=^TestRunForegroundUnixDirectVsProcessGroupSignals$", "-test.v")
		cmd.Env = append(os.Environ(), fgSignalHelperModeEnv+"=ignored-sighup")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("inherited ignored SIGHUP helper failed: %v\n%s", err, output)
		}
	})
}

func runForegroundSignalHelper(t *testing.T, mode string) {
	t.Helper()
	ready := os.Getenv(fgSignalHelperReadyEnv)
	logFile := os.Getenv(fgSignalHelperLogEnv)
	switch mode {
	case "pg-sigint":
		if signal.Ignored(os.Interrupt) {
			t.Fatal("pg-sigint helper unexpectedly inherited ignored SIGINT")
		}
		env := append(os.Environ(), "FG_READY="+ready, "FG_LOG="+logFile)
		err := startWaitOS("/bin/sh", "pg-int-agent", []string{"-c", `
n=0
trap 'n=$((n+1)); printf "%d\n" "$n" > "$FG_LOG"; kill "$spid" 2>/dev/null || true; exit 42' INT
sleep 30 &
spid=$!
: > "$FG_READY"
wait "$spid"
`}, env)
		var exit exitError
		if !errors.As(err, &exit) || exit.code != 42 {
			t.Fatalf("pg-sigint startWaitOS = %v, want exitError{42}", err)
		}
	case "pg-sigterm":
		if signal.Ignored(syscall.SIGTERM) {
			t.Fatal("pg-sigterm helper unexpectedly inherited ignored SIGTERM")
		}
		env := append(os.Environ(), "FG_READY="+ready)
		err := startWaitOS("/bin/sh", "pg-term-agent", []string{"-c", `: > "$FG_READY"; exec sleep 30`}, env)
		var exit exitError
		want := 128 + int(syscall.SIGTERM)
		if !errors.As(err, &exit) || exit.code != want {
			t.Fatalf("pg-sigterm startWaitOS = %v, want exitError{%d}", err, want)
		}
	case "ignored-sighup":
		signal.Ignore(syscall.SIGHUP)
		err := startWaitOS("/bin/sh", "nohup-agent", []string{"-c", `kill -HUP $$; exit 0`}, os.Environ())
		if err != nil {
			t.Fatalf("ignored-sighup startWaitOS = %v, want nil (child should inherit SIG_IGN)", err)
		}
	default:
		t.Fatalf("unknown signal helper mode %q", mode)
	}
}

// startWithDefaultSignals starts cmd so each signal in sigs inherits SIG_DFL
// in the child via Go's fork/exec signal reset even when the parent runner
// inherited SIG_IGN, then restores any signals the parent had ignored.
func startWithDefaultSignals(cmd *exec.Cmd, sigs ...os.Signal) error {
	var restoreIgnored []os.Signal
	for _, s := range sigs {
		if signal.Ignored(s) {
			restoreIgnored = append(restoreIgnored, s)
		}
	}
	if len(restoreIgnored) == 0 {
		return cmd.Start()
	}
	notifyCh := make(chan os.Signal, 1)
	signal.Notify(notifyCh, restoreIgnored...)
	err := cmd.Start()
	signal.Stop(notifyCh)
	signal.Ignore(restoreIgnored...)
	return err
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
