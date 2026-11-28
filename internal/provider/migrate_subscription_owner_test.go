package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/plugin"
)

func writeMigrateSubscriptionOwners(t *testing.T, raw []byte) {
	t.Helper()
	path := filepath.Join(extensionhost.Default().Namespace(), "private", ".saved-signins", "subscription-owners.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func marshalMigrateSubscriptionOwner(t *testing.T, module, providerID, publicID, revision string, active, pending bool) []byte {
	t.Helper()
	row := struct {
		extensionhost.SubscriptionOwner
		GrantRevision string            `json:"grantRevision"`
		Digests       map[string]string `json:"digests"`
		Tickets       []string          `json:"tickets"`
	}{
		SubscriptionOwner: extensionhost.SubscriptionOwner{
			Module:   module,
			Provider: providerID,
			PublicID: publicID,
			Revision: revision,
			Active:   active,
			Pending:  pending,
			Accounts: []extensionhost.SubscriptionAccount{{Key: "key-a", ID: "alice", User: "alice@example.com", LoginID: "login-a"}},
		},
		GrantRevision: strings.Repeat("a", 64),
		Digests:       map[string]string{"key-a": strings.Repeat("b", 64)},
		Tickets:       []string{"ticket-a"},
	}
	raw, err := json.Marshal([]any{row})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeMigrateTestPluginList(t *testing.T, pkgName, version string) string {
	t.Helper()
	pluginDir := filepath.Join(t.TempDir(), pkgName+"-plugin")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{"name":"`+pkgName+`","version":"`+version+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	path := plugin.ListPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plugin.List{Plugins: []plugin.Entry{{Spec: pluginDir}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return pluginDir
}

func writeMigrateTestPluginAuth(t *testing.T, providerID string) {
	t.Helper()
	path := plugin.AuthPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{providerID: map[string]any{"type": "oauth", "refresh": "r-saved"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSubscriptionOwnershipGuardsLegacyMigrationLifecycle(t *testing.T) {
	claudeHome(t)
	fakeMover(t)
	movers["fakeco"].pkg = "fake"
	movers["fakeco"].min = "0.2.0"
	retiredBuiltins["fakeco"] = true
	retiring = func() []string { return []string{"fakeco"} }
	oldProviders := pluginProviders
	t.Cleanup(func() {
		delete(retiredBuiltins, "fakeco")
		retiring = MovableIDs
		pluginProviders = oldProviders
	})

	var installs, providerCalls, importCalls int
	installPlugin = func(context.Context, string, string) error {
		installs++
		return nil
	}
	pluginSpec := writeMigrateTestPluginList(t, "fake", "0.2.0")
	pluginProviders = func(context.Context) ([]plugin.Provider, error) {
		providerCalls++
		return []plugin.Provider{{ID: "fakeco", Spec: pluginSpec}}, nil
	}
	importAuth = func(context.Context, string, map[string]any) (string, error) {
		importCalls++
		return "fakeco", nil
	}
	writeMigrateTestPluginAuth(t, "fakeco")

	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		record []byte
	}{
		{
			name:   "active",
			record: marshalMigrateSubscriptionOwner(t, "sdk-fakeco", "fakeco", "fakeco", "rev-active-1", true, false),
		},
		{
			name:   "pending",
			record: marshalMigrateSubscriptionOwner(t, "sdk-fakeco", "fakeco", "fakeco", "rev-pending-22", false, true),
		},
		{
			name:   "unreadable",
			record: []byte("{corrupt"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installs, providerCalls, importCalls = 0, 0, 0
			_ = os.Remove(migrationsPath())
			setFakeLogins(t, fakeLogin("a@fake", "r-a", true, true))
			writeMigrateSubscriptionOwners(t, tc.record)

			if err := PluginForTest("fakeco", "fakeco").CheckExecutor(ctx); err != errSubscriptionOwnerChanged {
				t.Fatalf("Community executor admitted a frozen subscription: %v", err)
			}
			quota := SubscriptionQuota{Provider: "fakeco", User: "a@fake", Balance: "12"}
			if got := ValidateSubscriptionQuotas(ctx, []SubscriptionQuota{quota})[0]; !got.ReadDeferred || got.Balance != "" {
				t.Fatalf("cached Community quota survived a frozen subscription: %+v", got)
			}

			if got := MoveCandidates(); len(got) != 0 {
				t.Fatalf("MoveCandidates() = %+v, want empty", got)
			}
			if err := Move(ctx, "fakeco"); err == nil {
				t.Fatal("Move succeeded while subscription was frozen")
			}
			if _, ok := MigrationOf("fakeco"); ok {
				t.Fatal("Move wrote a migration record while subscription was frozen")
			}
			if err := Adopt(ctx, "fakeco"); err == nil {
				t.Fatal("Adopt with accounts succeeded while subscription was frozen")
			}
			setFakeLogins(t)
			if err := Adopt(ctx, "fakeco"); err == nil {
				t.Fatal("Adopt without accounts succeeded while subscription was frozen")
			}

			// MovePlugin state must not trigger tidyMoved or keepMovedCurrent updates.
			setFakeLogins(t, fakeLogin("a@fake", "r-a", true, true))
			if err := setMigration("fakeco", func(m *Migration) {
				*m = Migration{State: MovePlugin, Package: "fake", At: time.Now().UTC()}
			}); err != nil {
				t.Fatal(err)
			}
			if err := Move(ctx, "fakeco"); err == nil {
				t.Fatal("Move returned nil on already-moved frozen subscription")
			}
			if out := MoveRetiring(ctx); len(out) != 0 {
				t.Fatalf("MoveRetiring() = %+v, want empty", out)
			}
			if len(fakeSaved(t)) != 1 {
				t.Fatalf("MoveRetiring tidied logins while frozen: %+v", fakeSaved(t))
			}
			keepMovedCurrent(ctx)

			// MoveRemoved state must not flip back to MovePlugin via HandOver.
			if err := setMigration("fakeco", func(m *Migration) {
				*m = Migration{State: MoveRemoved, Package: "fake", At: time.Now().UTC()}
			}); err != nil {
				t.Fatal(err)
			}
			if out := HandOver(ctx, true); len(out) != 0 {
				t.Fatalf("HandOver() = %+v, want empty", out)
			}
			if m, ok := MigrationOf("fakeco"); !ok || m.State != MoveRemoved {
				t.Fatalf("HandOver altered MoveRemoved while frozen: %+v (%v)", m, ok)
			}

			// MoveFailed state must not shorten nextRetiringRun below one hour.
			if err := setMigration("fakeco", func(m *Migration) {
				*m = Migration{State: MoveFailed, Package: "fake", At: time.Now().UTC()}
			}); err != nil {
				t.Fatal(err)
			}
			if d := nextRetiringRun(); d != time.Hour {
				t.Fatalf("nextRetiringRun() = %s, want %s", d, time.Hour)
			}
			if installs != 0 || providerCalls != 0 || importCalls != 0 {
				t.Fatalf("legacy plugin side effects occurred while frozen: installs=%d providers=%d imports=%d", installs, providerCalls, importCalls)
			}
		})
	}

	// Mapped SDK source provider (protocol-commandcode/commandcode-native -> commandcode-plan).
	t.Run("mapped_source_provider", func(t *testing.T) {
		installs, providerCalls, importCalls = 0, 0, 0
		writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(
			t, "protocol-commandcode", "commandcode-native", "commandcode-plan", "rev-cc-active-1", true, false,
		))
		if err := Move(ctx, "commandcode-plan"); err == nil {
			t.Fatal("Move succeeded for mapped SDK-owned commandcode-plan")
		}
		if err := Adopt(ctx, "commandcode-plan"); err == nil {
			t.Fatal("Adopt succeeded for mapped SDK-owned commandcode-plan")
		}
		if installs != 0 || providerCalls != 0 || importCalls != 0 {
			t.Fatalf("mapped provider triggered legacy calls: installs=%d providers=%d imports=%d", installs, providerCalls, importCalls)
		}
	})

	// Rolled-back ownership (Active: false, Pending: false) restores legitimate Community ownership
	// while still honoring in-flight exclusive transfer locks.
	t.Run("rolled_back_and_inflight_lock", func(t *testing.T) {
		installs, providerCalls, importCalls = 0, 0, 0
		_ = os.Remove(migrationsPath())
		setFakeLogins(t, fakeLogin("a@fake", "r-a", true, true))
		writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(
			t, "sdk-fakeco", "fakeco", "fakeco", "rev-rolledback-333", false, false,
		))

		if got := MoveCandidates(); len(got) != 1 || got[0].ID != "fakeco" {
			t.Fatalf("MoveCandidates() after rollback = %+v, want [fakeco]", got)
		}

		// Hold exclusive transfer lock on fakeco and confirm Move/Adopt/HandOver/keepMovedCurrent fail closed.
		if err := plugin.WithSavedAuths(ctx, "fakeco", func(map[string]extensionhost.SavedSignInRecord) error {
			if err := Move(ctx, "fakeco"); err == nil || !strings.Contains(err.Error(), "busy") {
				t.Fatalf("Move during exclusive lock = %v, want busy error", err)
			}
			setFakeLogins(t)
			if err := Adopt(ctx, "fakeco"); err == nil || !strings.Contains(err.Error(), "busy") {
				t.Fatalf("Adopt during exclusive lock = %v, want busy error", err)
			}
			if err := setMigration("fakeco", func(m *Migration) {
				*m = Migration{State: MoveRemoved, Package: "fake", At: time.Now().UTC()}
			}); err != nil {
				t.Fatal(err)
			}
			if out := HandOver(ctx, false); len(out) != 0 {
				t.Fatalf("HandOver during exclusive lock = %+v, want empty", out)
			}
			if m, ok := MigrationOf("fakeco"); !ok || m.State != MoveRemoved {
				t.Fatalf("HandOver flipped MoveRemoved during exclusive lock: %+v (%v)", m, ok)
			}
			if err := setMigration("fakeco", func(m *Migration) {
				*m = Migration{State: MovePlugin, Package: "fake", At: time.Now().UTC()}
			}); err != nil {
				t.Fatal(err)
			}
			keepMovedCurrent(ctx)
			if installs != 0 || providerCalls != 0 || importCalls != 0 {
				t.Fatalf("legacy calls ran under exclusive lock: installs=%d providers=%d imports=%d", installs, providerCalls, importCalls)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Once the exclusive lock is released, legitimate Community Adopt, HandOver, keepMovedCurrent,
		// and nextRetiringRun all resume normally.
		_ = os.Remove(migrationsPath())
		setFakeLogins(t)
		if err := Adopt(ctx, "fakeco"); err != nil || !Moved("fakeco") {
			t.Fatalf("Adopt after rollback = %v, moved=%v", err, Moved("fakeco"))
		}
		if installs != 1 || providerCalls != 1 {
			t.Fatalf("Adopt after rollback counts: installs=%d providers=%d", installs, providerCalls)
		}
		keepMovedCurrent(ctx)
		if installs != 2 {
			t.Fatalf("keepMovedCurrent after rollback installs=%d, want 2", installs)
		}
		if err := setMigration("fakeco", func(m *Migration) {
			*m = Migration{State: MoveRemoved, Package: "fake", At: time.Now().UTC()}
		}); err != nil {
			t.Fatal(err)
		}
		if out := HandOver(ctx, false); len(out) != 1 || out["fakeco"] != nil || !Moved("fakeco") {
			t.Fatalf("HandOver after rollback = %+v, moved=%v", out, Moved("fakeco"))
		}
		if err := setMigration("fakeco", func(m *Migration) {
			*m = Migration{State: MoveFailed, Package: "fake", At: time.Now().UTC()}
		}); err != nil {
			t.Fatal(err)
		}
		if d := nextRetiringRun(); d > retiredRetry || d < retiredRetry-time.Minute {
			t.Fatalf("nextRetiringRun() after rollback = %s, want near %s", d, retiredRetry)
		}
	})
}
