package uninstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	sdkUninstallPlugin = "fixture.uninstall"
	sdkUninstallAgent  = "fixture-uninstall-sdk"
	sdkUninstallName   = "Uninstall SDK fixture"
)

type sdkBindingFixture struct {
	home       string
	configPath string
	ledgerPath string
	ledgerRaw  []byte
	backupPath string
	backupRaw  []byte
	original   []byte
	published  []byte
}

func isolatedSDKUninstallHome(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for k, v := range map[string]string{
		"HOME":            root,
		"USERPROFILE":     root,
		"XDG_CONFIG_HOME": filepath.Join(root, ".config"),
		"XDG_CACHE_HOME":  filepath.Join(root, ".cache"),
		"XDG_DATA_HOME":   filepath.Join(root, ".local", "share"),
		"XDG_STATE_HOME":  filepath.Join(root, ".local", "state"),
		"APPDATA":         filepath.Join(root, "AppData", "Roaming"),
		"LOCALAPPDATA":    filepath.Join(root, "AppData", "Local"),
	} {
		t.Setenv(k, v)
	}
	return root
}

func fakeUninstallSideEffects(t *testing.T) *int {
	t.Helper()
	started := 0
	wasFailover, wasLeftovers, wasPort, wasRestart := endFailover, endLeftovers, portRollouts, restartCodexApp
	wasService, wasAutostart, wasShortcut, wasScheme, wasPII, wasExe := removeService, autostartOff, removeShortcut, removeScheme, endPII, executable
	wasForget, wasStartAfter := forgetInstall, startAfter
	t.Cleanup(func() {
		endFailover, endLeftovers, portRollouts, restartCodexApp = wasFailover, wasLeftovers, wasPort, wasRestart
		removeService, autostartOff, removeShortcut, removeScheme, endPII, executable = wasService, wasAutostart, wasShortcut, wasScheme, wasPII, wasExe
		forgetInstall, startAfter = wasForget, wasStartAfter
	})
	endFailover = func() (bool, error) { return false, nil }
	endLeftovers = func() (bool, error) { return false, nil }
	portRollouts = func(time.Duration) {}
	restartCodexApp = func(context.Context, time.Duration) (int, bool, error) { return 0, false, nil }
	noop := func() error { return nil }
	removeService = noop
	autostartOff = noop
	removeShortcut = func(string) error { return nil }
	removeScheme = func(string) error { return nil }
	endPII = noop
	forgetInstall = noop
	executable = func() (string, error) { return "/opt/magpie/magpie", nil }
	startAfter = func(*exec.Cmd) error { started++; return nil }
	return &started
}

func writeSDKBindingFixture(t *testing.T, phase string, recoverySafe bool, onDisk []byte) sdkBindingFixture {
	t.Helper()
	home := isolatedSDKUninstallHome(t)
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		canonical = strings.ToLower(canonical)
	}
	descriptor := sdk.AgentDescriptor{
		ID:          sdkUninstallAgent,
		Name:        sdkUninstallName,
		ConfigFiles: []string{".fixture-uninstall-sdk.json"},
		Fields:      []sdk.AgentField{{Key: "model", Label: "model"}},
	}
	original := []byte("{\"model\":\"own-model\",\"user\":\"preserved\"}\n")
	published := []byte("{\"model\":\"magpie/relay/new-model\",\"user\":\"preserved\"}\n")
	configPath := filepath.Join(home, descriptor.ConfigFiles[0])
	if err := os.WriteFile(configPath, published, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	snapshots := func(body []byte) []sdk.ActionSettingFile {
		return []sdk.ActionSettingFile{{
			Path:       descriptor.ConfigFiles[0],
			Body:       body,
			BeforeHash: fmt.Sprintf("%x", sha256.Sum256(body)),
			Mode:       uint32(info.Mode().Perm()),
			Exists:     true,
		}}
	}
	if onDisk != nil {
		if err := os.WriteFile(configPath, onDisk, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	identity, err := json.Marshal([]string{filepath.Clean(canonical), sdkUninstallPlugin, sdkUninstallAgent})
	if err != nil {
		t.Fatal(err)
	}
	record := map[string]any{
		"plugin":          sdkUninstallPlugin,
		"agent":           sdkUninstallAgent,
		"home":            home,
		"revision":        1,
		"phase":           phase,
		"descriptor":      descriptor,
		"packageRevision": "rev-1",
		"configVersion":   "cfg-1",
		"values":          map[string]string{},
		"before":          snapshots(original),
		"applied":         snapshots(published),
		"recoverySafe":    recoverySafe,
	}
	raw, err := json.Marshal(map[string]any{
		"schema":  1,
		"records": map[string]any{fmt.Sprintf("%x", sha256.Sum256(identity)): record},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Dir(provider.Path())
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(cfgDir, "sdk-agent-bindings.json")
	if err := os.WriteFile(ledgerPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(appdir.Config(), "extensions", "action-backups", sdkUninstallPlugin, sdkUninstallAgent, "snapshot.json")
	backupRaw := []byte("{\"backup\":\"retained\"}\n")
	write(t, backupPath, string(backupRaw))
	write(t, filepath.Join(appdir.Config(), "settings.json"), "{}")
	return sdkBindingFixture{
		home:       home,
		configPath: configPath,
		ledgerPath: ledgerPath,
		ledgerRaw:  raw,
		backupPath: backupPath,
		backupRaw:  backupRaw,
		original:   original,
		published:  published,
	}
}

func findConnectedSDKFixture(t *testing.T) *agent.Agent {
	t.Helper()
	for _, a := range Connected() {
		if a.ID == sdkUninstallAgent {
			return a
		}
	}
	t.Fatalf("uninstall.Connected() omitted recoverable SDK binding %q", sdkUninstallAgent)
	return nil
}

func checkFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s = %q, want %q: %v", path, got, want, err)
	}
}

func TestRunRecoversUnwiredSDKBindings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		phase string
	}{
		{name: "pending", phase: "pending"},
		{name: "disabled-owned", phase: "owned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeUninstallSideEffects(t)
			fix := writeSDKBindingFixture(t, tc.phase, true, nil)

			found := findConnectedSDKFixture(t)
			if found.Wired() {
				t.Fatalf("fixture %s unexpectedly reported Wired() == true", tc.name)
			}

			r := Run(context.Background())
			if r.Failed() {
				t.Fatalf("Run failed for recoverable %s SDK binding: %+v", tc.name, r)
			}
			checkFileBytes(t, fix.configPath, fix.original)
			if !gone(t, appdir.Config()) {
				t.Fatalf("config directory remained after clean %s recovery", tc.name)
			}
			foundDone := false
			for _, d := range r.Agents {
				if d.What == sdkUninstallName && d.Err == "" {
					foundDone = true
				}
			}
			if !foundDone {
				t.Fatalf("report omitted recovered SDK agent: %+v", r.Agents)
			}
		})
	}
}

func TestRunRetainsSnapshotsWhenSDKDisconnectFails(t *testing.T) {
	edited := []byte("{\"model\":\"user-edited-model\",\"user\":\"preserved\"}\n")
	for _, tc := range []struct {
		name         string
		phase        string
		recoverySafe bool
		onDisk       []byte
	}{
		{name: "rebased-edits", phase: "pending", recoverySafe: false, onDisk: nil},
		{name: "modified-after-transition", phase: "owned", recoverySafe: true, onDisk: edited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := fakeUninstallSideEffects(t)
			fix := writeSDKBindingFixture(t, tc.phase, tc.recoverySafe, tc.onDisk)
			wantOnDisk := fix.published
			if tc.onDisk != nil {
				wantOnDisk = tc.onDisk
			}

			found := findConnectedSDKFixture(t)
			if found.Wired() {
				t.Fatalf("fixture %s unexpectedly reported Wired() == true", tc.name)
			}

			// CLI path: Run must fail, leave agent file alone, skip Data, and retain snapshots.
			r := Run(context.Background())
			if !r.Failed() {
				t.Fatalf("Run unexpectedly succeeded when SDK disconnect failed: %+v", r)
			}
			if len(r.Data) != 0 {
				t.Fatalf("Run attempted Data deletion after SDK disconnect failed: %+v", r.Data)
			}
			if len(r.Kept) != 1 || r.Kept[0].What != appdir.Config() {
				t.Fatalf("Run did not record kept config dir: %+v", r.Kept)
			}
			sdkErrors := 0
			for _, d := range r.Agents {
				if d.What == sdkUninstallName && d.Err != "" {
					sdkErrors++
				}
				if d.What == "SDK agent bindings" {
					t.Fatalf("unexpected duplicate SDK agent bindings error: %+v", r.Agents)
				}
			}
			if sdkErrors != 1 {
				t.Fatalf("expected 1 failure for %s, got %+v", sdkUninstallName, r.Agents)
			}
			checkFileBytes(t, fix.configPath, wantOnDisk)
			checkFileBytes(t, fix.ledgerPath, fix.ledgerRaw)
			checkFileBytes(t, fix.backupPath, fix.backupRaw)

			// GUI step 1: Agents reports failure so the UI stops before /api/uninstall/finish.
			guiRep := &Report{}
			Agents(context.Background(), guiRep)
			if !guiRep.Failed() {
				t.Fatalf("Agents did not report SDK disconnect failure: %+v", guiRep)
			}

			// GUI step 2 guard: DataAfterExit refuses to spawn --data-after while bindings remain.
			if err := DataAfterExit(); err == nil {
				t.Fatal("DataAfterExit succeeded while active SDK binding remained")
			}
			if *started != 0 {
				t.Fatalf("DataAfterExit spawned child %d times despite active SDK binding", *started)
			}

			// Direct Data / --data-after guard refuses deletion and keeps snapshots intact.
			dataRep := &Report{}
			Data(dataRep)
			if !dataRep.Failed() {
				t.Fatalf("Data unexpectedly succeeded while active SDK binding remained: %+v", dataRep)
			}
			checkFileBytes(t, fix.ledgerPath, fix.ledgerRaw)
			checkFileBytes(t, fix.backupPath, fix.backupRaw)
		})
	}
}

func TestRunFailsClosedOnUnreadableSDKBindingLedger(t *testing.T) {
	started := fakeUninstallSideEffects(t)
	isolatedSDKUninstallHome(t)
	cfgDir := filepath.Dir(provider.Path())
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(cfgDir, "sdk-agent-bindings.json")
	corrupt := []byte("{invalid-json")
	if err := os.WriteFile(ledgerPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(appdir.Config(), "extensions", "action-backups", sdkUninstallPlugin, sdkUninstallAgent, "snapshot.json")
	backupRaw := []byte("{\"backup\":\"retained\"}\n")
	write(t, backupPath, string(backupRaw))
	write(t, filepath.Join(appdir.Config(), "settings.json"), "{}")

	r := Run(context.Background())
	if !r.Failed() {
		t.Fatalf("Run unexpectedly succeeded on unreadable SDK binding ledger: %+v", r)
	}
	if len(r.Data) != 0 {
		t.Fatalf("Run attempted Data deletion on unreadable SDK binding ledger: %+v", r.Data)
	}
	foundErr := false
	for _, d := range r.Agents {
		if d.What == "SDK agent bindings" && d.Err != "" {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("report omitted unreadable SDK binding ledger error: %+v", r.Agents)
	}
	checkFileBytes(t, ledgerPath, corrupt)
	checkFileBytes(t, backupPath, backupRaw)

	if err := DataAfterExit(); err == nil || *started != 0 {
		t.Fatalf("DataAfterExit allowed deletion on unreadable ledger: err=%v started=%d", err, *started)
	}
}
