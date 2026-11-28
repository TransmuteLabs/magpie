//go:build darwin && cgo

package cli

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

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/proc"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	darwinNativeExecDistEnv = "MAGPIE_CLI_TEST_DARWIN_NATIVE_DIST"
	darwinNativeExecRootEnv = "MAGPIE_CLI_TEST_DARWIN_NATIVE_ROOT"
)

func TestStartExecOSAfterNativeDlopenDarwin(t *testing.T) {
	if dist := os.Getenv(darwinNativeExecDistEnv); dist != "" {
		root := os.Getenv(darwinNativeExecRootEnv)
		if root == "" {
			t.Fatal("missing parent-owned native catalog root")
		}
		testStartExecOSAfterNativeDlopenChild(t, dist, root)
		return
	}

	rootDir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dist := t.TempDir()
	body, err := os.ReadFile(filepath.Join(rootDir, "examples", "extensions", "echo-native", sdk.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	var manifest sdk.Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Entry = "plugin.dylib"
	body, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, sdk.ManifestFile), body, 0o600); err != nil {
		t.Fatal(err)
	}

	buildCtx, buildCancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer buildCancel()
	build := proc.CommandContext(buildCtx, filepath.Join(runtime.GOROOT(), "bin/go"), "build",
		"-trimpath", "-buildmode=c-shared", "-mod=readonly", "-p=1",
		"-o", filepath.Join(dist, manifest.Entry), "./examples/extensions/echo-native")
	build.Dir = rootDir
	build.Env = append(os.Environ(), "CGO_ENABLED=1", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build native echo dylib: %v\n%s", err, output)
	}

	runCtx, runCancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer runCancel()
	child := proc.CommandContext(runCtx, os.Args[0], "-test.run=^TestStartExecOSAfterNativeDlopenDarwin$", "-test.v")
	child.Env = append(os.Environ(),
		darwinNativeExecDistEnv+"="+dist,
		darwinNativeExecRootEnv+"="+filepath.Join(t.TempDir(), "catalog"),
	)
	output, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("Darwin dlopen -> startExecOS child failed: %v\n%s", err, output)
	}
}

func testStartExecOSAfterNativeDlopenChild(t *testing.T, dist, root string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	manager := extension.NewManager(root)
	entry, err := manager.Install(ctx, dist)
	if err != nil {
		t.Fatal(err)
	}
	var pidResult sdk.ToolResult
	if err := manager.Invoke(ctx, entry.Manifest.ID, sdk.MethodToolCall, sdk.Scope{},
		sdk.ToolRequest{ID: "pid", Arguments: json.RawMessage(`{"text":"darwin-exec"}`)}, &pidResult, nil); err != nil {
		t.Fatal(err)
	}
	if !extension.NativeLibraryLoaded() {
		t.Fatal("extension.NativeLibraryLoaded remained false after native Invoke")
	}
	closeCtx, stopClose := context.WithTimeout(context.Background(), 5*time.Second)
	err = manager.Close(closeCtx)
	stopClose()
	if err != nil {
		t.Fatal(err)
	}

	// Spin across goroutines so host async preemption (SIGURG) fires after
	// the c-shared Go runtime replaced the process-wide signal handler.
	prevProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prevProcs)
	var sink uint64
	spinDone := make(chan struct{})
	go func() {
		defer close(spinDone)
		deadline := time.Now().Add(40 * time.Millisecond)
		for time.Now().Before(deadline) {
			for i := 0; i < 1_000_000; i++ {
				sink += uint64(i)
			}
		}
	}()
	<-spinDone
	if sink == 0 {
		t.Fatal("unexpected zero spin")
	}

	oldLook, oldLetGo := startLook, startLetGo
	t.Cleanup(func() { startLook, startLetGo = oldLook, oldLetGo })
	var events []string
	startLook = func(string) (string, error) {
		events = append(events, "look")
		return "/bin/sh", nil
	}
	startLetGo = func() error {
		events = append(events, "letGo")
		return oldLetGo()
	}

	outFile := filepath.Join(t.TempDir(), "out.txt")
	t.Setenv("MAGPIE_DARWIN_NATIVE_OUT", outFile)
	err = startRunChecked(
		agent.Starting{Bin: "opencode-darwin", Active: true, Env: []string{"MAGPIE_DARWIN_NATIVE_VAL=ok"}},
		[]string{"-c", `printf '%s|%s' "$0" "$MAGPIE_DARWIN_NATIVE_VAL" > "$MAGPIE_DARWIN_NATIVE_OUT"; exit 23`},
		func() error {
			events = append(events, "check")
			return nil
		},
	)
	var exit exitError
	if !errors.As(err, &exit) || exit.code != 23 {
		t.Fatalf("startRunChecked after Darwin native dlopen = %v, want exitError{23}", err)
	}
	if !slices.Equal(events, []string{"look", "letGo", "check"}) {
		t.Fatalf("events = %v, want [look letGo check]", events)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "opencode-darwin|ok" {
		t.Fatalf("child observed %q, want %q", string(got), "opencode-darwin|ok")
	}

	refusedFile := filepath.Join(t.TempDir(), "refused.txt")
	t.Setenv("MAGPIE_DARWIN_NATIVE_OUT", refusedFile)
	revoked := false
	startLetGo = func() error {
		revoked = true
		return oldLetGo()
	}
	refused := errors.New("revoked during darwin teardown")
	err = startRunChecked(
		agent.Starting{Bin: "opencode-darwin", Active: true},
		[]string{"-c", `: > "$MAGPIE_DARWIN_NATIVE_OUT"`},
		func() error {
			if revoked {
				return refused
			}
			return nil
		},
	)
	if !errors.Is(err, refused) {
		t.Fatalf("refused startRunChecked after Darwin dlopen = %v, want %v", err, refused)
	}
	if _, statErr := os.Stat(refusedFile); !os.IsNotExist(statErr) {
		t.Fatalf("refused Darwin fallback still started child: %v", statErr)
	}
}
