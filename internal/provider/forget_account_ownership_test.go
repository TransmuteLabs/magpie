package provider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/plugin"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type batchForgetExtensionHost struct {
	*fixtureExtensionProviderHost
	logouts int
}

func (h *batchForgetExtensionHost) CheckSubscriptionScope(ctx context.Context, scope sdk.Scope, revision string) error {
	owners, err := h.store.SubscriptionOwners(ctx)
	if err != nil {
		return err
	}
	login := extensionhost.ResolveSubscriptionLogin(owners, scope)
	if !login.Visible || login.Revision != revision {
		return errors.New("fixture subscription owner changed")
	}
	return nil
}

func (h *batchForgetExtensionHost) DeleteSubscriptionAccount(_ context.Context, scope sdk.Scope, _ string) error {
	h.logouts++
	return h.store.DeleteAccount(scope.Plugin, scope.Provider, scope.Account, scope.Generation)
}

func TestForgetSelectedLoginsRejectsSDKSelection(t *testing.T) {
	providerFileHome(t)
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t,
		"sdk-vendor", "vendor", "vendor", "rev-active", true, false))
	for _, agent := range []string{"extension-standalone", "vendor"} {
		t.Run(agent, func(t *testing.T) {
			results, err := ForgetSelectedLogins(agent, []string{"alice@example.com"})
			if len(results) != 0 || err == nil || !strings.Contains(err.Error(), "requires the current SDK account selection") {
				t.Fatalf("SDK names-only batch: results=%+v, err=%v", results, err)
			}
		})
	}
	writeMigrateSubscriptionOwners(t, []byte("{"))
	if results, err := ForgetSelectedLogins("vendor", []string{"alice@example.com"}); len(results) != 0 || err == nil {
		t.Fatalf("unreadable ownership: results=%+v, err=%v", results, err)
	}
}

func TestForgetSelectedLoginsStaysOnCommunityAfterCutover(t *testing.T) {
	testForgetSelectedCommunityLogins(t, true)
}

func TestForgetSelectedLoginsRemovesCommunityAccounts(t *testing.T) {
	testForgetSelectedCommunityLogins(t, false)
}

func testForgetSelectedCommunityLogins(t *testing.T, cutover bool) {
	t.Helper()
	fixture := fixtureExtensionProvider(t, false)
	manager := extensionhost.Default()
	fixture.store, fixture.namespace = manager.Store(), manager.Namespace()
	fixture.manifest.Contract.Capabilities = append(fixture.manifest.Contract.Capabilities, sdk.AccountAuth)
	host := &batchForgetExtensionHost{fixtureExtensionProviderHost: fixture}
	providerExtensionHost = func() extensionProviderHost { return host }
	var logoutCalls int
	fixture.call = func(_ context.Context, method string, _ sdk.Scope, _ any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		if method == sdk.MethodAuthLogout {
			logoutCalls++
		}
		return json.RawMessage("{}"), nil
	}
	before, err := fixture.store.SaveAccount(extensionhost.Account{
		Plugin: fixture.manifest.ID, Provider: "vendor", ID: "alice", Auth: json.RawMessage(`{"access":"fixture"}`),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	spec := writeMigrateTestPluginList(t, "batch-forget-fixture", "1.0.0")
	plugin.UseCached([]plugin.Provider{{ID: "vendor", Spec: spec, Name: "Vendor"}})
	t.Cleanup(func() { plugin.UseCached(nil) })
	writeFile(t, plugin.AuthPath(), map[string]any{
		"vendor":        map[string]string{"type": "oauth", "accountId": "primary", "refresh": "primary-fixture"},
		"vendor#first":  map[string]string{"type": "oauth", "accountId": "first", "refresh": "first-fixture"},
		"vendor#second": map[string]string{"type": "oauth", "accountId": "alice@example.com", "refresh": "second-fixture"},
	})

	writeFile(t, loginsPath(), []savedLogin{
		{Agent: "plugin:vendor", User: "primary", Home: "vendor", First: true, On: true},
		{Agent: "plugin:vendor", User: "first", Home: "vendor#first", On: true},
		{Agent: "plugin:vendor", User: "alice@example.com", Home: "vendor#second", On: true},
	})

	old := forgetOne
	t.Cleanup(func() { forgetOne = old })
	forgetOne = func(remove func(string) error, user string) error {
		if err := remove(user); err != nil {
			return err
		}
		if cutover && user == "first" {
			writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t,
				fixture.manifest.ID, "vendor", "vendor", "rev-cutover", true, false))
		}
		return nil
	}

	results, err := ForgetSelectedLogins("vendor", []string{"first", "alice@example.com"})
	if err != nil || len(results) != 2 || results[0].Error != "" {
		t.Fatalf("first legacy removal: results=%+v, err=%v", results, err)
	}
	if cutover {
		if !strings.Contains(results[1].Error, "managed by an SDK plugin") {
			t.Errorf("cutover must fence the remaining legacy removal: %+v", results[1])
		}
	} else if results[1].Error != "" {
		t.Errorf("second legacy removal: %+v", results[1])
	}
	if logoutCalls != 0 || host.logouts != 0 {
		t.Errorf("SDK logout calls=%d, deletes=%d", logoutCalls, host.logouts)
	}
	after, err := fixture.store.GetAccount(fixture.manifest.ID, "vendor", "alice")
	if err != nil || after.Generation != before.Generation {
		t.Errorf("SDK login changed: generation=%d, want %d, err=%v", after.Generation, before.Generation, err)
	}

	raw, err := os.ReadFile(plugin.AuthPath())
	if err != nil {
		t.Fatal(err)
	}
	var auth map[string]json.RawMessage
	if err := json.Unmarshal(raw, &auth); err != nil {
		t.Fatal(err)
	}
	if auth["vendor#first"] != nil || (auth["vendor#second"] != nil) != cutover || auth["vendor"] == nil {
		t.Error("Community auth differs from the expected selected and unselected records")
	}
	saved := readLogins()
	has := func(key string) bool {
		return slices.ContainsFunc(saved, func(l savedLogin) bool { return l.Agent == "plugin:vendor" && l.Home == key })
	}
	if has("vendor#first") || has("vendor#second") != cutover || !has("vendor") {
		t.Error("Community login records differ from the expected selected and unselected records")
	}
}
