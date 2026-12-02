package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/testenv"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestExternalRegistryAgentOwnsOnlyItsRegistryAndLaunchKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture launcher requires a Unix shell")
	}
	descriptor := sdk.AgentDescriptor{ID: "fixture-desktop", Name: "Desktop fixture", Bin: "fixture-desktop",
		ConfigFiles: []string{".fixture-registry.json"},
		Launch: &sdk.AgentLaunch{Executable: "fixture-desktop", ExternalRegistry: true,
			DisconnectArgs: []string{"recover"},
			Env:            map[string]string{"FIXTURE_KEY": "{key}"}}}
	host, source := prepareAgentWorkerFixture(t, t.Context(), descriptor, "../extension/testdata/actionworker",
		sdk.AgentExternalRegistryAPIMinor)
	testenv.Program(t, filepath.Join(source, descriptor.Launch.Executable), "#!/bin/sh\n"+
		"test \"$1\" = recover && test -z \"${FIXTURE_KEY-}\" || exit 1\n"+
		"test ! -f \"$HOME/.fixture-recover-fail\" || exit 7\n"+
		"printf recovered > \"$HOME/.fixture-disconnect\"\n")
	if _, err := host.Install(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(home, ".fixture-registry.json")
	if err := os.WriteFile(registry, []byte(`{"note":"personal"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := Find(descriptor.ID)
	if err != nil || a.Start().Err == nil {
		t.Fatal("external registry launch before Connect was allowed", err)
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	start, err := PrepareExtensionStart(t.Context(), a)
	if err != nil || start == nil || !start.Starting.Active || len(start.Starting.Env) != 1 {
		t.Fatal("registered launch preparation failed", err)
	}
	key := strings.TrimPrefix(start.Starting.Env[0], "FIXTURE_KEY=")
	body, err := os.ReadFile(registry)
	if err != nil || !access.AgentCredential(key) || bytes.Contains(body, []byte(key)) {
		t.Fatal("external registry key escaped its launch environment", err)
	}
	if _, ok := access.Authenticate(key); !ok {
		t.Fatal("external registry key was not active")
	}
	if a.Launch != nil || a.Typed() != "" {
		t.Fatal("external registry exposed a terminal launcher")
	}
	replaceAgentThroughCatalog(t, host, descriptor, "1.0.1", sdk.AgentExternalRegistryAPIMinor)
	fresh, err := PrepareExtensionStart(t.Context(), a)
	if err != nil || !fresh.Starting.Active || !slices.Equal(fresh.Starting.Env, start.Starting.Env) ||
		fresh.Recheck(t.Context()) != nil || start.Recheck(t.Context()) == nil {
		t.Fatal("registry upgrade did not retain its scoped launch key and fence the old launch", err)
	}
	start = fresh
	before, err := os.ReadFile(extensionBindingPath())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]string
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	fields["note"] = "personal edit while connected"
	edited, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registry, edited, 0o600); err != nil {
		t.Fatal(err)
	}
	if a.Native.Read().Provider != "invalid" || start.Recheck(t.Context()) == nil {
		t.Fatal("registry drift retained a usable launch")
	}
	replaceAgentThroughCatalog(t, host, descriptor, "1.0.2", sdk.AgentExternalRegistryAPIMinor)
	if after, err := os.ReadFile(extensionBindingPath()); err != nil || !bytes.Equal(after, before) {
		t.Fatal("registry upgrade adopted the edited registry", err)
	}
	if got, err := os.ReadFile(registry); err != nil || !bytes.Equal(got, edited) {
		t.Fatal("registry upgrade rewrote the personal edit", err)
	}
	if err := a.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if status, err := os.ReadFile(filepath.Join(home, ".fixture-disconnect")); err != nil || string(status) != "recovered" {
		t.Fatal("Disconnect did not run the packaged recovery", err)
	}
	if _, ok := access.Authenticate(key); ok || a.Start().Err == nil {
		t.Fatal("Disconnect retained the external registry launch credential")
	}
	body, err = os.ReadFile(registry)
	if err != nil || string(body) != `{"note":"personal edit while connected"}` {
		t.Fatalf("Disconnect lost a personal registry edit: %s, %v", body, err)
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	reconnected, err := PrepareExtensionStart(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	newKey := strings.TrimPrefix(reconnected.Starting.Env[0], "FIXTURE_KEY=")
	if newKey == key || !access.AgentCredential(newKey) {
		t.Fatal("Connect reused an expired external registry key")
	}
	if _, ok := access.Authenticate(key); ok {
		t.Fatal("Connect reactivated the prior external registry key")
	}
	before, err = os.ReadFile(extensionBindingPath())
	if err != nil {
		t.Fatal(err)
	}
	owner := extensionBindingKey(home, extensionBindingPath()+"\x00fixture.agent", descriptor.ID)
	if _, err := access.Update("off-key", access.Change{Key: "agent-" + owner}); err != nil {
		t.Fatal(err)
	}
	replaceAgentThroughCatalog(t, host, descriptor, "1.0.3", sdk.AgentExternalRegistryAPIMinor)
	if after, err := os.ReadFile(extensionBindingPath()); err != nil || !bytes.Equal(after, before) {
		t.Fatal("registry upgrade renewed a binding with a disabled key", err)
	}
	if _, ok := access.Authenticate(newKey); ok {
		t.Fatal("registry upgrade enabled the disabled key")
	}
	if _, err := access.Update("on-key", access.Change{Key: "agent-" + owner}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".fixture-recover-fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.Disconnect(); err == nil || !strings.Contains(err.Error(), "was disconnected") {
		t.Fatal("Disconnect did not report the local recovery failure", err)
	}
	body, err = os.ReadFile(registry)
	if err != nil || string(body) != `{"note":"personal edit while connected"}` {
		t.Fatal("failed recovery changed the restored registry", err)
	}
	if _, ok := access.Authenticate(newKey); ok || a.Start().Err == nil || a.Native.Read().Provider == "connected" {
		t.Fatal("failed recovery left the agent connected")
	}
}

func TestManagedAgentBindingSurvivesLedgerRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	descriptor := sdk.AgentDescriptor{ID: "fixture-desktop", Name: "Desktop fixture", Bin: "fixture-desktop",
		Launch: &sdk.AgentLaunch{Executable: "fixture-desktop", ManagedProfile: true}}
	record := extensionBindingRecord{
		Plugin: "fixture.desktop", Agent: descriptor.ID, Home: t.TempDir(), Revision: 1, Descriptor: descriptor,
		Bin: descriptor.Bin, Values: map[string]string{}, RecoverySafe: true,
	}
	key := extensionBindingKey(record.Home, record.Plugin, record.Agent)
	ledger := extensionBindingLedger{Schema: 1, Records: map[string]extensionBindingRecord{}}
	for _, phase := range []string{"pending", "owned", "disconnected"} {
		record.Phase = phase
		ledger.Records[key] = record
		if err := extensionBindingWrite(ledger); err != nil {
			t.Fatalf("write %s binding: %v", phase, err)
		}
		loaded, err := extensionBindingRead()
		if err != nil {
			t.Fatalf("read %s binding: %v", phase, err)
		}
		got := loaded.Records[key]
		if got.Phase != phase || !extensionBindingSameDescriptor(got.Descriptor, descriptor) {
			t.Fatalf("%s binding was not retained", phase)
		}
		record.Revision++
	}
}

func TestManagedAgentOrdinaryConnectAndOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture launcher requires a Unix shell")
	}
	descriptor := sdk.AgentDescriptor{ID: "fixture-desktop", Name: "Desktop fixture", Bin: "fixture-desktop",
		Launch: &sdk.AgentLaunch{Executable: "fixture-desktop", ManagedProfile: true}}
	host, source := prepareAgentWorkerFixture(t, t.Context(), descriptor, "../extension/testdata/actionworker", sdk.AgentLaunchExecutableAPIMinor)
	t.Setenv("SHELL", "/bin/bash")
	home, _ := os.UserHomeDir()
	testenv.Program(t, filepath.Join(home, ".local", "bin", "zsh"), "#!/bin/sh\nexit 1\n")
	launcher := filepath.Join(source, descriptor.Launch.Executable)
	testenv.Program(t, launcher, `#!/bin/sh
set -eu
if [ "${1:-}" = "--prepare-managed-profile" ]; then
  test -f "$HOME/allow-prepare"
  mkdir -p "$2/desktop"
  printf '{}\n' > "$2/desktop/launch.json"
else
  test "$#" -eq 0
  test -f "$MAGPIE_AGENT_PROFILE/launcher.json"
  test -f "$MAGPIE_AGENT_PROFILE/desktop/launch.json"
  printf 'opened managed profile\n'
fi
`)
	entry, err := host.Install(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	a, err := Find(descriptor.ID)
	if err != nil || a.Start().Err == nil {
		t.Fatal("opening before Connect did not require a managed binding", err)
	}
	owner := extensionBindingKey(home, extensionBindingPath()+"\x00"+entry.Manifest.ID, descriptor.ID)
	profile := managedAgentProfilePath(home, owner)
	path := filepath.Join(profile, managedLauncherFilename)
	if _, err := a.ConnectHow(); err == nil {
		t.Fatal("Connect succeeded despite failed profile preparation")
	}
	if a.Wired() {
		t.Fatal("failed Connect published a binding")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("failed Connect left launcher credentials", err)
	}
	if err := os.WriteFile(filepath.Join(home, "allow-prepare"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	a, err = Find(descriptor.ID)
	if err != nil || !a.Wired() {
		t.Fatal("Connect did not publish a durable managed binding", err)
	}
	start := a.Start()
	if start.Err != nil || !start.Active || !filepath.IsAbs(start.Path) || len(start.Args) != 0 ||
		!slices.Equal(start.Env, []string{"MAGPIE_AGENT_PROFILE=" + profile}) {
		t.Fatal("Open did not select only the prepared profile", start.Err)
	}
	command := exec.CommandContext(t.Context(), start.Path, start.Args...)
	command.Env = append(os.Environ(), start.Env...)
	if out, err := command.Output(); err != nil || string(out) != "opened managed profile\n" {
		t.Fatal("zero-argument Open did not reach the packaged launcher", err)
	}
	body, err := os.ReadFile(path)
	var credentials managedLauncherConfig
	if err != nil || json.Unmarshal(body, &credentials) != nil {
		t.Fatal("cannot read the prepared profile", err)
	}
	if _, ok := access.Authenticate(credentials.GatewayKey); !ok {
		t.Fatal("Connect did not activate the profile gateway key")
	}
	prepared, err := PrepareExtensionStart(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	keyID := "agent-" + owner
	rotated, err := access.Update("rotate-key", access.Change{Key: keyID})
	if err != nil || rotated == credentials.GatewayKey {
		t.Fatal("rotate the managed gateway key", err)
	}
	if preview := a.StartEnvironment(); preview.Err == nil {
		t.Fatal("environment reported a ready profile with stale credentials")
	}
	if err := prepared.Recheck(t.Context()); err == nil {
		t.Fatal("a launch prepared before rotation accepted stale credentials")
	}
	prepared, err = PrepareExtensionStart(t.Context(), a)
	if err != nil {
		t.Fatal("ordinary Open did not reconcile the rotated key", err)
	}
	if err := prepared.Recheck(t.Context()); err != nil {
		t.Fatal("the reconciled profile was not launchable", err)
	}
	body, err = os.ReadFile(path)
	var updated managedLauncherConfig
	if err != nil || json.Unmarshal(body, &updated) != nil ||
		updated.GatewayKey != rotated || updated.ClientKey != credentials.ClientKey || updated.Launch != credentials.Launch {
		t.Fatal("rotation changed the local enrollment or retained stale gateway credentials", err)
	}
	credentials = updated
	if _, err := access.Update("off-key", access.Change{Key: keyID}); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareExtensionStart(t.Context(), a); err == nil {
		t.Fatal("ordinary Open accepted a disabled key")
	}
	if preview := a.StartEnvironment(); preview.Err == nil {
		t.Fatal("environment reported a ready profile with a disabled key")
	}
	if _, ok := access.Authenticate(rotated); ok {
		t.Fatal("ordinary Open enabled a disabled key")
	}
	history := filepath.Join(profile, "desktop", "history")
	if err := os.WriteFile(history, []byte("local conversation"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := entry.Manifest.Clone()
	manifest.Version = "2.0.0"
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, sdk.ManifestFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(launcher)
	if err != nil {
		t.Fatal(err)
	}
	script = bytes.Replace(script, []byte(`  mkdir -p "$2/desktop"`), []byte(`  test -d "$2/desktop"
  printf 'updated\n' > "$2/desktop/preparation-version"`), 1)
	if err := os.WriteFile(launcher, script, 0o700); err != nil {
		t.Fatal(err)
	}
	replacement, err := host.Install(t.Context(), source)
	if err != nil || replacement.Revision == entry.Revision {
		t.Fatal("install the updated managed launcher", err)
	}
	a, err = Find(descriptor.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareExtensionStart(t.Context(), a); err == nil {
		t.Fatal("ordinary Open accepted the old binding after install")
	}
	if err := a.Sync(); err == nil {
		t.Fatal("Sync accepted a disabled gateway key")
	}
	preparation := filepath.Join(profile, "desktop", "preparation-version")
	if _, err := os.Stat(preparation); !os.IsNotExist(err) {
		t.Fatal("Sync called the preparer before accepting the key", err)
	}
	if _, err := access.Update("on-key", access.Change{Key: keyID}); err != nil {
		t.Fatal(err)
	}
	SyncCatalogSoon()
	SyncCatalogSettled()
	if got, err := os.ReadFile(preparation); err != nil || string(got) != "updated\n" {
		t.Fatal("Sync skipped package-owned profile preparation", err)
	}
	if got, err := os.ReadFile(history); err != nil || string(got) != "local conversation" {
		t.Fatal("Sync replaced the retained local conversation", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
		t.Fatal("Sync changed the local session or gateway key", err)
	}
	if _, err := PrepareExtensionStart(t.Context(), a); err != nil {
		t.Fatal("ordinary Open refused the synchronized profile", err)
	}
	ledger, err := os.ReadFile(extensionBindingPath())
	if err != nil || bytes.Contains(ledger, []byte(credentials.GatewayKey)) ||
		bytes.Contains(ledger, []byte(credentials.ClientKey)) {
		t.Fatal("binding ledger did not keep credentials private", err)
	}
	if err := a.Disconnect(); err != nil {
		t.Fatal("Disconnect failed with the package still enabled", err)
	}
	if _, ok := access.Authenticate(credentials.GatewayKey); ok {
		t.Fatal("live Disconnect did not revoke the profile gateway key")
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatal("reconnect from live Disconnect", err)
	}
	if err := host.SetEnabled(t.Context(), entry.Manifest.ID, false); err != nil {
		t.Fatal(err)
	}
	a, err = Find(descriptor.ID)
	if err != nil || a.Start().Err == nil {
		t.Fatal("a disabled package could still start its profile", err)
	}
	if err := a.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if _, ok := access.Authenticate(credentials.GatewayKey); ok {
		t.Fatal("offline Disconnect did not revoke the profile gateway key")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("offline Disconnect lost the prepared profile", err)
	}
}

func TestManagedAgentProfileRetainsEnrollmentAcrossReconnect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("managed Desktop profile permissions use Unix modes")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home := t.TempDir()
	owner := strings.Repeat("d", 64)
	dir := managedAgentProfilePath(home, owner)
	history := filepath.Join(dir, "desktop", "history")
	path := filepath.Join(dir, managedLauncherFilename)
	prepare := func(_ context.Context, got string) error {
		if got != dir {
			t.Fatal("wrong managed profile directory")
		}
		return os.MkdirAll(filepath.Dir(history), 0o700)
	}
	undo, err := prepareManagedAgentProfile(t.Context(), home, owner, "Devin Desktop", true, prepare)
	if err != nil {
		t.Fatal(err)
	}
	read := func() managedLauncherConfig {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatal("managed launcher settings are not private", err)
		}
		body, err := os.ReadFile(path)
		var config managedLauncherConfig
		if err != nil || json.Unmarshal(body, &config) != nil {
			t.Fatal("cannot read managed launcher settings", err)
		}
		return config
	}
	first := read()
	if first.ClientKey == "" || first.ClientKey == first.GatewayKey || first.Launch != filepath.Join(dir, "desktop", "launch.json") {
		t.Fatal("managed launcher fields are invalid")
	}
	if err := undo(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("failed Connect leaves launcher settings", err)
	}
	if _, allowed := access.Authenticate(first.GatewayKey); allowed {
		t.Fatal("failed Connect leaves the gateway key enabled")
	}
	if _, err := prepareManagedAgentProfile(t.Context(), home, owner, "Devin Desktop", true, prepare); err != nil {
		t.Fatal(err)
	}
	connected := read()
	if err := os.WriteFile(history, []byte("existing private session"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := access.SetAgentKey(owner, "Devin Desktop", false); err != nil {
		t.Fatal(err)
	}
	if _, allowed := access.Authenticate(connected.GatewayKey); allowed {
		t.Fatal("disconnected key remains enabled")
	}
	if _, err := prepareManagedAgentProfile(t.Context(), home, owner, "Devin Desktop", true, prepare); err != nil {
		t.Fatal(err)
	}
	if read() != connected {
		t.Fatal("reconnect replaced the existing local sign-in")
	}
	if body, err := os.ReadFile(history); err != nil || string(body) != "existing private session" {
		t.Fatal("reconnect replaced the existing private session", err)
	}
	if err := os.Link(path, filepath.Join(home, "linked-launcher.json")); err != nil {
		t.Fatal(err)
	}
	if undo, err := prepareManagedAgentProfile(t.Context(), home, owner, "Devin Desktop", true, prepare); err == nil || undo != nil {
		t.Fatal("connect accepted a hard-linked credential file")
	}
}
