package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/testenv"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func readFixtureMap(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	values := map[string]string{}
	if err := json.Unmarshal(raw, &values); err != nil {
		t.Fatalf("decode %s: %v (%s)", path, err, raw)
	}
	return values
}

func readQuitRestoredIDs(t *testing.T) []string {
	t.Helper()
	raw := peek(quitRestoredKey)[quitRestoredKey]
	if raw == "" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		t.Fatalf("decode %s: %v (%s)", quitRestoredKey, err, raw)
	}
	return ids
}

func TestExtensionAgentRestoreOnQuitAndRewireOnStart(t *testing.T) {
	t.Run("file_only_quit_rewire_and_explicit_disconnect", func(t *testing.T) {
		desc := sdk.AgentDescriptor{
			ID:          "fixture-quit-file",
			Name:        "Fixture quit file",
			ConfigFiles: []string{".fixture-agent.json"},
			Fields:      []sdk.AgentField{{Key: "model", Label: "Model"}},
		}
		host := installAgentActionFixture(t, desc)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(home, ".fixture-agent.json")
		if err := os.WriteFile(cfgPath, []byte(`{"gateway":"https://own.example","model":"own-model","note":"keep"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		a, err := Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if err := a.Native.Apply("model", "magpie/test-model"); err != nil {
			t.Fatal(err)
		}
		if !a.Wired() || a.Disconnected() {
			t.Fatalf("connected state mismatch: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}

		// Quit restore puts pre-Magpie config back without marking user disconnect.
		ids, err := RestoreOnQuit(Detected())
		if err != nil || !slices.Equal(ids, []string{desc.ID}) {
			t.Fatalf("RestoreOnQuit = %v, %v", ids, err)
		}
		a, err = Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if a.Wired() || a.Disconnected() {
			t.Fatalf("after RestoreOnQuit: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}
		restored := readFixtureMap(t, cfgPath)
		if restored["gateway"] != "https://own.example" || restored["model"] != "own-model" || restored["note"] != "keep" || restored["key"] != "" {
			t.Fatalf("RestoreOnQuit did not restore pre-Magpie config: %+v", restored)
		}

		// Next start rewires the agent once.
		rewired, err := RewireOnStart(All())
		if err != nil || !slices.Equal(rewired, []string{desc.ID}) {
			t.Fatalf("RewireOnStart = %v, %v", rewired, err)
		}
		a, err = Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Wired() || a.Disconnected() {
			t.Fatalf("after RewireOnStart: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}
		if again, err := RewireOnStart(All()); err != nil || len(again) != 0 {
			t.Fatalf("RewireOnStart rewired twice: %v, %v", again, err)
		}

		// Explicit disconnect while closed after RestoreOnQuit must prevent RewireOnStart.
		if ids, err := RestoreOnQuit(Detected()); err != nil || !slices.Equal(ids, []string{desc.ID}) {
			t.Fatalf("second RestoreOnQuit = %v, %v", ids, err)
		}
		a, err = Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		startController := newExtensionController(home, host, ExtensionAgent{Plugin: "fixture.agent", Agent: desc}, nil)
		startPlan, err := startController.prepare(t.Context(), "connect", "", "")
		if err != nil {
			t.Fatal(err)
		}
		startPlan.resumeOnStart = true
		quitKey := extensionQuitRestoredKey(extensionBindingKey(home, "fixture.agent", desc.ID))
		quitMarker := peek(quitKey)[quitKey]
		if quitMarker == "" {
			t.Fatal("quit restore did not record the startup revision")
		}
		if err := a.Disconnect(); err != nil {
			t.Fatalf("explicit Disconnect while quit-restored: %v", err)
		}
		// An unrelated stash writer may still have the old marker.
		stash(map[string]string{quitKey: quitMarker})
		if err := startController.apply(t.Context(), startPlan); !errors.Is(err, extension.ErrActionChanged) {
			t.Fatalf("stale startup plan after explicit Disconnect: %v", err)
		}
		if !a.Disconnected() || a.Wired() {
			t.Fatalf("explicit Disconnect after quit did not mark disconnected: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}
		if rewired, err := RewireOnStart(All()); err != nil || len(rewired) != 0 {
			t.Fatalf("RewireOnStart reconnected explicitly disconnected agent: %v, %v", rewired, err)
		}
		if a.Wired() || !a.Disconnected() {
			t.Fatalf("after skipped RewireOnStart: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}

		// Explicit disconnect before RestoreOnQuit stays disconnected across quit and start.
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if err := a.Disconnect(); err != nil {
			t.Fatal(err)
		}
		if !a.Disconnected() || a.Wired() {
			t.Fatalf("after explicit Disconnect: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}
		if ids, err := RestoreOnQuit(Detected()); err != nil || len(ids) != 0 {
			t.Fatalf("RestoreOnQuit touched explicitly disconnected agent: %v, %v", ids, err)
		}
		if rewired, err := RewireOnStart(All()); err != nil || len(rewired) != 0 || a.Wired() || !a.Disconnected() {
			t.Fatalf("RewireOnStart touched explicitly disconnected agent: %v, %v", rewired, err)
		}

		// Legacy schema-1 disconnected binding without a quit-restored stash marker stays disconnected.
		ledger, err := extensionBindingRead()
		if err != nil || ledger.Schema != 1 || len(ledger.Records) != 1 {
			t.Fatalf("unexpected ledger schema or records: %+v, %v", ledger, err)
		}
		_ = os.Remove(stashPath())
		rawIDs, _ := json.Marshal([]string{desc.ID})
		stash(map[string]string{quitRestoredKey: string(rawIDs)})
		a, err = Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Disconnected() {
			t.Fatal("legacy disconnected binding lost disconnected status without stash marker")
		}
		if rewired, err := RewireOnStart(All()); err != nil || len(rewired) != 0 || a.Wired() || !a.Disconnected() {
			t.Fatalf("RewireOnStart reconnected legacy disconnected binding: %v, %v", rewired, err)
		}
	})

	t.Run("launch_only_binding_quit_rewire", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture launcher requires a Unix shell")
		}
		launchAgentFixture(t, launchAgentDescriptor())
		a, err := Find("fixture-launch")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if !a.Wired() || !a.Start().Active {
			t.Fatalf("launch-only agent not active after connect: wired=%v start=%+v", a.Wired(), a.Start())
		}

		oldPlan, err := a.Native.Disconnect()
		if err != nil {
			t.Fatal(err)
		}
		ids, err := RestoreOnQuit(Detected())
		if err != nil || !slices.Equal(ids, []string{"fixture-launch"}) {
			t.Fatalf("RestoreOnQuit = %v, %v", ids, err)
		}
		a, err = Find("fixture-launch")
		if err != nil {
			t.Fatal(err)
		}
		if a.Wired() || a.Disconnected() || a.Start().Active {
			t.Fatalf("after RestoreOnQuit: wired=%v disconnected=%v active=%v", a.Wired(), a.Disconnected(), a.Start().Active)
		}
		if err := a.Native.Execute(oldPlan); !errors.Is(err, extension.ErrActionChanged) {
			t.Fatalf("stale launch-only Disconnect plan: %v", err)
		}

		rewired, err := RewireOnStart(All())
		if err != nil || !slices.Equal(rewired, []string{"fixture-launch"}) {
			t.Fatalf("RewireOnStart = %v, %v", rewired, err)
		}
		a, err = Find("fixture-launch")
		if err != nil {
			t.Fatal(err)
		}
		if !a.Wired() || a.Disconnected() || !a.Start().Active {
			t.Fatalf("after RewireOnStart: wired=%v disconnected=%v start=%+v", a.Wired(), a.Disconnected(), a.Start())
		}
	})

	t.Run("external_registry_after_action_failure_keeps_quit_schedule", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture launcher requires a Unix shell")
		}
		t.Setenv("MAGPIE_ADDR", "")
		desc := sdk.AgentDescriptor{
			ID:          "fixture-quit-desktop",
			Name:        "Desktop quit fixture",
			Bin:         "fixture-desktop",
			ConfigFiles: []string{".fixture-registry.json"},
			Launch: &sdk.AgentLaunch{
				Executable:       "fixture-desktop",
				ExternalRegistry: true,
				DisconnectArgs:   []string{"recover"},
				Env:              map[string]string{"FIXTURE_KEY": "{key}"},
			},
		}
		host, source := prepareAgentWorkerFixture(t, t.Context(), desc, "../extension/testdata/actionworker",
			sdk.AgentExternalRegistryAPIMinor)
		testenv.Program(t, filepath.Join(source, desc.Launch.Executable), "#!/bin/sh\nexit 1\n")
		if _, err := host.Install(t.Context(), source); err != nil {
			t.Fatal(err)
		}
		setPort(t, 3591)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		registry := filepath.Join(home, ".fixture-registry.json")
		if err := os.WriteFile(registry, []byte(`{"note":"personal"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		a, err := Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}

		ids, err := RestoreOnQuit(Detected())
		if err == nil || !strings.Contains(err.Error(), "local sign-in needs recovery") || !slices.Equal(ids, []string{desc.ID}) {
			t.Fatalf("RestoreOnQuit = %v, %v", ids, err)
		}
		a, err = Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if a.Wired() || a.Disconnected() {
			t.Fatalf("after failed after-action RestoreOnQuit: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}
		restored := readFixtureMap(t, registry)
		if restored["note"] != "personal" || restored["gateway"] != "" {
			t.Fatalf("registry was not restored: %+v", restored)
		}
		quitKey := extensionQuitRestoredKey(extensionBindingKey(home, "fixture.agent", desc.ID))
		if peek(quitKey)[quitKey] == "" || !slices.Equal(readQuitRestoredIDs(t), []string{desc.ID}) {
			t.Fatalf("quit schedule missing after after-action failure: marker=%q ids=%v", peek(quitKey)[quitKey], readQuitRestoredIDs(t))
		}

		rewired, err := RewireOnStart(All())
		if err != nil || !slices.Equal(rewired, []string{desc.ID}) {
			t.Fatalf("RewireOnStart = %v, %v", rewired, err)
		}
		a, err = Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Wired() || a.Disconnected() || len(readQuitRestoredIDs(t)) != 0 {
			t.Fatalf("after RewireOnStart: wired=%v disconnected=%v pending=%v", a.Wired(), a.Disconnected(), readQuitRestoredIDs(t))
		}

		// Explicit Disconnect after a failed after-action quit restore must still cancel RewireOnStart.
		ids, err = RestoreOnQuit(Detected())
		if err == nil || !strings.Contains(err.Error(), "local sign-in needs recovery") || !slices.Equal(ids, []string{desc.ID}) {
			t.Fatalf("second RestoreOnQuit = %v, %v", ids, err)
		}
		a, err = Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Disconnect(); err != nil {
			t.Fatalf("explicit Disconnect after failed after-action quit restore: %v", err)
		}
		if a.Wired() || !a.Disconnected() {
			t.Fatalf("explicit Disconnect did not hold: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}
		if rewired, err := RewireOnStart(All()); err != nil || len(rewired) != 0 || a.Wired() || !a.Disconnected() || len(readQuitRestoredIDs(t)) != 0 {
			t.Fatalf("RewireOnStart reconnected explicitly disconnected agent: %v, %v pending=%v", rewired, err, readQuitRestoredIDs(t))
		}
	})

	t.Run("disabled_and_failed_start_retain_pending_retry", func(t *testing.T) {
		desc := sdk.AgentDescriptor{
			ID:          "fixture-quit-retry",
			Name:        "Fixture quit retry",
			ConfigFiles: []string{".fixture-agent.json"},
			Fields:      []sdk.AgentField{{Key: "model", Label: "Model"}},
		}
		host := installAgentActionFixture(t, desc)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(home, ".fixture-agent.json")
		if err := os.WriteFile(cfgPath, []byte(`{"gateway":"https://own.example","model":"own-model","note":"keep"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		a, err := Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if err := a.Native.Apply("model", "magpie/test-model"); err != nil {
			t.Fatal(err)
		}
		ids, err := RestoreOnQuit(Detected())
		if err != nil || !slices.Equal(ids, []string{desc.ID}) {
			t.Fatalf("RestoreOnQuit = %v, %v", ids, err)
		}

		// Disabled SDK plugin is omitted from All() at startup, so quit.restored must stay pending.
		if err := host.SetEnabled(t.Context(), "fixture.agent", false); err != nil {
			t.Fatal(err)
		}
		if containsAgent(All(), desc.ID) {
			t.Fatal("disabled quit-restored SDK agent appeared in All()")
		}
		if rewired, err := RewireOnStart(All()); err != nil || len(rewired) != 0 {
			t.Fatalf("RewireOnStart while disabled = %v, %v", rewired, err)
		}
		if !slices.Equal(readQuitRestoredIDs(t), []string{desc.ID}) {
			t.Fatalf("disabled SDK agent lost pending quit.restored: %v", readQuitRestoredIDs(t))
		}

		// Transient start reconnect failure keeps pending retry while quit-restored revision holds.
		if err := host.SetEnabled(t.Context(), "fixture.agent", true); err != nil {
			t.Fatal(err)
		}
		captured := All()
		if !containsAgent(captured, desc.ID) {
			t.Fatal("re-enabled SDK agent missing from All()")
		}
		if err := host.SetEnabled(t.Context(), "fixture.agent", false); err != nil {
			t.Fatal(err)
		}
		if rewired, err := RewireOnStart(captured); err == nil || len(rewired) != 0 {
			t.Fatalf("expected failed RewireOnStart for disabled runtime: %v, %v", rewired, err)
		}
		if !slices.Equal(readQuitRestoredIDs(t), []string{desc.ID}) {
			t.Fatalf("failed RewireOnStart dropped pending SDK retry: %v", readQuitRestoredIDs(t))
		}

		// Binding ledger read failure retains pending retry both when present in all and when omitted.
		if err := host.SetEnabled(t.Context(), "fixture.agent", true); err != nil {
			t.Fatal(err)
		}
		ledgerPath := extensionBindingPath()
		ledgerBytes, err := os.ReadFile(ledgerPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.WriteFile(ledgerPath, ledgerBytes, 0o600) })
		if err := os.WriteFile(ledgerPath, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if rewired, err := RewireOnStart(All()); err == nil || len(rewired) != 0 {
			t.Fatalf("expected failed RewireOnStart on unreadable ledger: %v, %v", rewired, err)
		}
		if !slices.Equal(readQuitRestoredIDs(t), []string{desc.ID}) {
			t.Fatalf("unreadable ledger dropped pending SDK retry: %v", readQuitRestoredIDs(t))
		}
		if rewired, err := RewireOnStart(nil); err == nil || len(rewired) != 0 {
			t.Fatalf("expected failed RewireOnStart for omitted ID on unreadable ledger: %v, %v", rewired, err)
		}
		if !slices.Equal(readQuitRestoredIDs(t), []string{desc.ID}) {
			t.Fatalf("unreadable ledger dropped omitted pending SDK retry: %v", readQuitRestoredIDs(t))
		}
		if err := os.WriteFile(ledgerPath, ledgerBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		// Concurrent quit.restored edits must not be clobbered when pending is non-empty.
		if err := host.SetEnabled(t.Context(), "fixture.agent", false); err != nil {
			t.Fatal(err)
		}
		initialPending, _ := json.Marshal([]string{desc.ID, "concurrent-writer"})
		if err := stash(map[string]string{quitRestoredKey: string(initialPending)}); err != nil {
			t.Fatal(err)
		}
		concurrentEdit, _ := json.Marshal([]string{desc.ID, "concurrent-added"})
		writer := &Agent{
			ID:   "concurrent-writer",
			Name: "Concurrent writer",
			Native: &NativeConnection{
				Read: func() NativeState { return NativeState{Provider: "disconnected"} },
				Connect: func() error {
					return stash(map[string]string{quitRestoredKey: string(concurrentEdit)})
				},
			},
		}
		if rewired, err := RewireOnStart([]*Agent{writer}); err != nil || !slices.Equal(rewired, []string{"concurrent-writer"}) {
			t.Fatalf("RewireOnStart with concurrent edit = %v, %v", rewired, err)
		}
		if !slices.Equal(readQuitRestoredIDs(t), []string{desc.ID, "concurrent-added"}) {
			t.Fatalf("non-empty pending clobbered concurrent quit.restored edit: %v", readQuitRestoredIDs(t))
		}
		onlySDK, _ := json.Marshal([]string{desc.ID})
		if err := stash(map[string]string{quitRestoredKey: string(onlySDK)}); err != nil {
			t.Fatal(err)
		}

		if err := host.SetEnabled(t.Context(), "fixture.agent", true); err != nil {
			t.Fatal(err)
		}
		rewired, err := RewireOnStart(All())
		if err != nil || !slices.Equal(rewired, []string{desc.ID}) {
			t.Fatalf("retry RewireOnStart = %v, %v", rewired, err)
		}
		if len(readQuitRestoredIDs(t)) != 0 {
			t.Fatalf("pending quit.restored not cleared after retry: %v", readQuitRestoredIDs(t))
		}
		a, err = Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Wired() || a.Disconnected() {
			t.Fatalf("after retry RewireOnStart: wired=%v disconnected=%v", a.Wired(), a.Disconnected())
		}
	})
}

func TestExtensionAgentPortRewireMovesConfigAndExternalRegistry(t *testing.T) {
	t.Run("file_only_config", func(t *testing.T) {
		t.Setenv("MAGPIE_ADDR", "")
		desc := sdk.AgentDescriptor{
			ID:          "fixture-port-file",
			Name:        "Fixture port file",
			ConfigFiles: []string{".fixture-agent.json"},
			Fields:      []sdk.AgentField{{Key: "model", Label: "Model"}},
		}
		installAgentActionFixture(t, desc)
		setPort(t, 3591)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(home, ".fixture-agent.json")
		if err := os.WriteFile(cfgPath, []byte(`{"gateway":"https://own.example","model":"own-model","note":"keep"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		a, err := Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if err := a.Native.Apply("model", "magpie/test-model"); err != nil {
			t.Fatal(err)
		}
		beforeMove := readFixtureMap(t, cfgPath)
		if beforeMove["gateway"] != "http://127.0.0.1:3591" || beforeMove["model"] != "magpie/test-model" {
			t.Fatalf("unexpected initial config: %+v", beforeMove)
		}

		on := OnGateway()
		if !containsAgent(on, desc.ID) {
			t.Fatalf("OnGateway omitted connected file-only SDK agent")
		}
		setPort(t, 3592)
		moved, err := Rewire(on)
		if err != nil || !slices.Contains(moved, desc.Name) {
			t.Fatalf("Rewire = %v, %v", moved, err)
		}
		afterMove := readFixtureMap(t, cfgPath)
		if afterMove["gateway"] != "http://127.0.0.1:3592" || afterMove["model"] != "magpie/test-model" || afterMove["note"] != "keep" {
			t.Fatalf("config not moved cleanly: %+v", afterMove)
		}
		if !a.Wired() || a.Drift() != nil {
			t.Fatalf("agent not clean after port move: wired=%v drift=%+v", a.Wired(), a.Drift())
		}

		// Pre-Magpie original must survive port move and restore on Disconnect.
		if err := a.Disconnect(); err != nil {
			t.Fatal(err)
		}
		restored := readFixtureMap(t, cfgPath)
		if restored["gateway"] != "https://own.example" || restored["model"] != "own-model" || restored["note"] != "keep" || restored["key"] != "" {
			t.Fatalf("Disconnect lost pre-Magpie original after port move: %+v", restored)
		}

		// Disconnected SDK agent is excluded from OnGateway and direct Rewire.
		if containsAgent(OnGateway(), desc.ID) {
			t.Fatal("OnGateway included disconnected SDK agent")
		}
		setPort(t, 3593)
		if moved, err := Rewire([]*Agent{a}); err != nil || len(moved) != 0 || a.Wired() {
			t.Fatalf("Rewire reconnected disconnected SDK agent: %v, %v", moved, err)
		}

		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		on = OnGateway()
		if !containsAgent(on, desc.ID) {
			t.Fatal("connected file-only SDK agent cannot be captured for rewire")
		}
		const manual = `{"gateway":"https://own.example","model":"changed-by-user"}`
		if err := os.WriteFile(cfgPath, []byte(manual), 0o600); err != nil {
			t.Fatal(err)
		}
		setPort(t, 3594)
		if moved, err := Rewire(on); err != nil || len(moved) != 0 {
			t.Fatalf("Rewire changed a file manually disconnected after capture: %v, %v", moved, err)
		}
		if raw, err := os.ReadFile(cfgPath); err != nil || string(raw) != manual {
			t.Fatalf("manual settings were not preserved: %v", err)
		}
	})

	t.Run("external_registry_fieldless", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture launcher requires a Unix shell")
		}
		t.Setenv("MAGPIE_ADDR", "")
		desc := sdk.AgentDescriptor{
			ID:          "fixture-port-desktop",
			Name:        "Desktop port fixture",
			Bin:         "fixture-desktop",
			ConfigFiles: []string{".fixture-registry.json"},
			Launch: &sdk.AgentLaunch{
				Executable:       "fixture-desktop",
				ExternalRegistry: true,
				DisconnectArgs:   []string{"recover"},
				Env:              map[string]string{"FIXTURE_KEY": "{key}"},
			},
		}
		host, source := prepareAgentWorkerFixture(t, t.Context(), desc, "../extension/testdata/actionworker",
			sdk.AgentExternalRegistryAPIMinor)
		testenv.Program(t, filepath.Join(source, desc.Launch.Executable), "#!/bin/sh\n"+
			"test \"$1\" = recover && test -z \"${FIXTURE_KEY-}\" || exit 1\n")
		if _, err := host.Install(t.Context(), source); err != nil {
			t.Fatal(err)
		}
		setPort(t, 3591)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		registry := filepath.Join(home, ".fixture-registry.json")
		if err := os.WriteFile(registry, []byte(`{"note":"personal"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		a, err := Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		start, err := PrepareExtensionStart(t.Context(), a)
		if err != nil || start == nil || !start.Starting.Active || len(start.Starting.Env) != 1 {
			t.Fatalf("PrepareExtensionStart = %+v, %v", start, err)
		}
		key := strings.TrimPrefix(start.Starting.Env[0], "FIXTURE_KEY=")
		if !access.AgentCredential(key) {
			t.Fatal("expected a scoped launch key")
		}
		if got := readFixtureMap(t, registry); got["gateway"] != "http://127.0.0.1:3591" || got["note"] != "personal" {
			t.Fatalf("unexpected initial registry: %+v", got)
		}

		on := OnGateway()
		if !containsAgent(on, desc.ID) {
			t.Fatal("OnGateway omitted connected fieldless ExternalRegistry SDK agent")
		}
		setPort(t, 3592)
		moved, err := Rewire(on)
		if err != nil || !slices.Contains(moved, desc.Name) {
			t.Fatalf("Rewire = %v, %v", moved, err)
		}
		afterMove := readFixtureMap(t, registry)
		if afterMove["gateway"] != "http://127.0.0.1:3592" || afterMove["note"] != "personal" {
			t.Fatalf("registry not moved cleanly: %+v", afterMove)
		}
		if !a.Wired() || a.Drift() != nil {
			t.Fatalf("ExternalRegistry not clean after port move: wired=%v drift=%+v", a.Wired(), a.Drift())
		}
		if _, ok := access.Authenticate(key); !ok {
			t.Fatal("port rewire invalidated active ExternalRegistry launch key")
		}

		// Tampered registry file must be skipped by OnGateway and direct Rewire.
		if err := os.WriteFile(registry, []byte(`{"note":"user-owned"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if containsAgent(OnGateway(), desc.ID) {
			t.Fatal("OnGateway included tampered ExternalRegistry SDK agent")
		}
		setPort(t, 3593)
		if moved, err := Rewire([]*Agent{a}); err != nil || len(moved) != 0 {
			t.Fatalf("Rewire overwrote tampered ExternalRegistry: %v, %v", moved, err)
		}
		raw, err := os.ReadFile(registry)
		if err != nil || string(raw) != `{"note":"user-owned"}` {
			t.Fatalf("tampered registry was modified: %s, %v", raw, err)
		}
	})

	t.Run("launch_only_no_config_files_skipped", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture launcher requires a Unix shell")
		}
		t.Setenv("MAGPIE_ADDR", "")
		launchAgentFixture(t, launchAgentDescriptor())
		setPort(t, 3591)
		a, err := Find("fixture-launch")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if containsAgent(OnGateway(), "fixture-launch") {
			t.Fatal("OnGateway included launch-only SDK agent without ConfigFiles")
		}
		setPort(t, 3592)
		if moved, err := Rewire([]*Agent{a}); err != nil || len(moved) != 0 {
			t.Fatalf("Rewire touched launch-only SDK agent without ConfigFiles: %v, %v", moved, err)
		}
		start := a.Start()
		if start.Err != nil || !start.Active || !slices.Contains(start.Env, "FIXTURE_URL=http://127.0.0.1:3592") {
			t.Fatalf("launch-only Start did not pick up new port dynamically: %+v", start)
		}
	})

	t.Run("owned_invalid_runtime_surfaces_error", func(t *testing.T) {
		t.Setenv("MAGPIE_ADDR", "")
		desc := sdk.AgentDescriptor{
			ID:          "fixture-port-invalid",
			Name:        "Fixture port invalid",
			ConfigFiles: []string{".fixture-agent.json"},
			Fields:      []sdk.AgentField{{Key: "model", Label: "Model"}},
		}
		host := installAgentActionFixture(t, desc)
		setPort(t, 3591)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(home, ".fixture-agent.json")
		if err := os.WriteFile(cfgPath, []byte(`{"gateway":"https://own.example","model":"own-model","note":"keep"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		a, err := Find(desc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if err := a.Native.Apply("model", "magpie/test-model"); err != nil {
			t.Fatal(err)
		}
		on := OnGateway()
		if !containsAgent(on, desc.ID) {
			t.Fatal("OnGateway omitted connected file-only SDK agent")
		}

		if err := host.SetEnabled(t.Context(), "fixture.agent", false); err != nil {
			t.Fatal(err)
		}
		setPort(t, 3592)
		moved, err := Rewire(on)
		if err == nil || len(moved) != 0 {
			t.Fatalf("Rewire swallowed invalid runtime error for owned SDK agent: moved=%v err=%v", moved, err)
		}
		if got := readFixtureMap(t, cfgPath); got["gateway"] != "http://127.0.0.1:3591" {
			t.Fatalf("config changed while runtime was disabled: %+v", got)
		}

		if err := host.SetEnabled(t.Context(), "fixture.agent", true); err != nil {
			t.Fatal(err)
		}
		moved, err = Rewire(on)
		if err != nil || !slices.Contains(moved, desc.Name) {
			t.Fatalf("Rewire after re-enabling plugin = %v, %v", moved, err)
		}
		if got := readFixtureMap(t, cfgPath); got["gateway"] != "http://127.0.0.1:3592" {
			t.Fatalf("config did not move after re-enable: %+v", got)
		}
		if !a.Wired() || a.Drift() != nil {
			t.Fatalf("agent not clean after port move: wired=%v drift=%+v", a.Wired(), a.Drift())
		}
	})
}
