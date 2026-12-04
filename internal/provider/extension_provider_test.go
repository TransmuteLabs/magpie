package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/catalog"
	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/filelock"
	sdk "github.com/yetone/magpie/pkg/extension"
	"github.com/yetone/magpie/pkg/protocolext"
)

type fixtureExtensionProviderHost struct {
	manifest  sdk.Manifest
	store     *extensionhost.Store
	namespace string
	disabled  bool
	config    string
	call      func(context.Context, string, sdk.Scope, any, func(extensionhost.Event) error) (json.RawMessage, error)
	refresh   func(context.Context, string, sdk.Scope) (sdk.AuthResult, error)
}

func (host *fixtureExtensionProviderHost) List() ([]extensionhost.Installed, error) {
	return []extensionhost.Installed{{Manifest: host.manifest, Disabled: host.disabled, Revision: "fixture"}}, nil
}

func (host *fixtureExtensionProviderHost) ListContext(ctx context.Context) ([]extensionhost.Installed, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return host.List()
}

func (host *fixtureExtensionProviderHost) Manifest(id string) (sdk.Manifest, error) {
	if host.disabled || id != host.manifest.ID {
		return sdk.Manifest{}, errors.New("extension is not enabled")
	}
	return host.manifest, nil
}

func (host *fixtureExtensionProviderHost) Store() *extensionhost.Store { return host.store }

func (host *fixtureExtensionProviderHost) PublishModelCatalog(ctx context.Context, _ extensionhost.Installed, _ string, scope sdk.Scope, key string, expected uint64, value json.RawMessage) (extensionhost.VersionedValue, error) {
	scope = sdk.Scope{Plugin: scope.Plugin}
	current, err := host.store.StateGetContext(ctx, scope, key)
	if err != nil || current.Version == expected && bytes.Equal(current.Value, value) {
		return current, err
	}
	return host.store.StateCASContext(ctx, scope, key, expected, value)
}

func (host *fixtureExtensionProviderHost) CheckSubscriptionScope(ctx context.Context, _ sdk.Scope, revision string) error {
	if revision != "" {
		return errors.New("fixture has no subscription owner")
	}
	return ctx.Err()
}

func (host *fixtureExtensionProviderHost) SaveSubscriptionAccount(_ context.Context, scope sdk.Scope, account extensionhost.Account) (extensionhost.AccountGeneration, error) {
	saved, err := host.store.SaveAccount(account, scope.Generation)
	return extensionhost.AccountGeneration{ID: saved.ID, Generation: saved.Generation}, err
}

func (host *fixtureExtensionProviderHost) Namespace() string { return host.namespace }

func (host *fixtureExtensionProviderHost) ModuleConfig(ctx context.Context, id string) (sdk.ConfigSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return sdk.ConfigSnapshot{}, err
	}
	if id != host.manifest.ID {
		return sdk.ConfigSnapshot{}, errors.New("unknown fixture module")
	}
	version := host.config
	if version == "" {
		version = "0"
	}
	return sdk.ConfigSnapshot{Version: version, Values: json.RawMessage(`{}`)}, nil
}

func (host *fixtureExtensionProviderHost) RefreshAccount(ctx context.Context, id string, scope sdk.Scope) (sdk.AuthResult, error) {
	if host.refresh == nil {
		return sdk.AuthResult{}, errors.New("fixture has no refresh transaction")
	}
	return host.refresh(ctx, id, scope)
}

func (host *fixtureExtensionProviderHost) Call(ctx context.Context, id, method string, scope sdk.Scope, params any, consume func(extensionhost.Event) error) (json.RawMessage, error) {
	if id != host.manifest.ID || scope.Plugin != id {
		return nil, errors.New("wrong module scope")
	}
	if host.call == nil {
		return nil, errors.New("unexpected extension invocation")
	}
	raw, err := host.call(ctx, method, scope, params, consume)
	if err != nil || method != sdk.MethodProviderUsage || scope.Account == "" || host.manifest.Contract.Version.Minor < 4 {
		return raw, err
	}
	result, fresh, err := sdk.ValidateUsageResult(host.manifest, raw)
	if err != nil {
		return nil, err
	}
	request, ok := params.(sdk.UsageRequest)
	if !ok {
		return nil, errors.New("wrong usage request")
	}
	stamp, err := host.store.UsageStampContext(ctx, scope)
	if err != nil {
		return nil, err
	}
	if result.Revision != request.Revision || stamp.Version() != request.Revision {
		return nil, &sdk.Error{Code: "usage_stale", Message: "Usage revision changed."}
	}
	if fresh && stamp.Dirty {
		if _, err := host.store.AcknowledgeUsageContext(ctx, scope, stamp.Revision); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

func fixtureExtensionProvider(t *testing.T, authenticated bool) *fixtureExtensionProviderHost {
	t.Helper()
	providerFileHome(t)
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	root := t.TempDir()
	host := &fixtureExtensionProviderHost{store: extensionhost.NewStore(root), namespace: root, manifest: sdk.Manifest{
		Schema: sdk.ManifestSchema, ID: "fixture.external", Version: "1.0.0", Runtime: "exec", Entry: "worker",
		Contract: sdk.Contract{Version: sdk.APIVersion{Major: 1, Minor: 3}, Capabilities: []sdk.Capability{sdk.OutboundExecutor, sdk.ModelDiscovery, sdk.UsageReporter}},
		Providers: []sdk.ProviderDescriptor{{ID: "vendor", Name: "Fixture vendor", Protocols: []protocolext.Protocol{"chat", "messages"},
			Models: []sdk.Model{{ID: "m1", Name: "Model", ContextWindow: 32768, MaxOutput: 4096, Protocols: []protocolext.Protocol{"chat"}}}}},
	}}
	if authenticated {
		host.manifest.Contract.Capabilities = append(host.manifest.Contract.Capabilities, sdk.AccountAuth)
		for _, id := range []string{"alice", "bob"} {
			if _, err := host.store.SaveAccount(extensionhost.Account{Plugin: host.manifest.ID, Provider: "vendor", ID: id,
				Auth: json.RawMessage(`{"access":"private-` + id + `"}`)}, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	before := providerExtensionHost
	providerExtensionHost = func() extensionProviderHost { return host }
	t.Cleanup(func() {
		providerExtensionHost = before
		Changed()
	})
	return host
}

func TestExtensionProviderAccountsModelsAndPolicy(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	all := extensionAccounts()
	if len(all) != 1 || !all[0].IsExtension() || all[0].IsPlugin() || all[0].Account.User != "alice" {
		t.Fatalf("external provider projection: %+v", all)
	}
	first := all[0]
	scope, ok := first.ExtensionScope()
	if !ok || scope.Plugin != host.manifest.ID || scope.Provider != "vendor" || scope.Account != "alice" || scope.Generation != 1 {
		t.Fatalf("account scope: %+v", scope)
	}
	if apis := first.ListedAPIs("m1"); len(apis) != 1 || apis[0] != Chat {
		t.Fatalf("per-model protocols: %v", apis)
	}
	others := first.AlsoOn()
	if len(others) != 1 || others[0].Account.User != "bob" {
		t.Fatalf("additional accounts: %+v", others)
	}
	if err := SetLoginOn(first.ID, "alice", false); err != nil {
		t.Fatal(err)
	}
	if selected := extensionAccounts(); len(selected) != 1 || selected[0].Account.User != "bob" || len(selected[0].AlsoOn()) != 0 {
		t.Fatalf("paused account remains routable: %+v", selected)
	}
	t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
	if providers, err := ExtensionProviders(); err != nil || len(providers) != 0 {
		t.Fatalf("account discovery off: %+v %v", providers, err)
	}
}

func TestExtensionProviderGenerationAndDisabledFence(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	provider := extensionAccounts()[0]
	scope, _ := provider.ExtensionScope()
	if _, err := host.store.SaveAccount(extensionhost.Account{Plugin: scope.Plugin, Provider: scope.Provider, ID: scope.Account,
		Auth: json.RawMessage(`{"access":"replacement"}`)}, scope.Generation); err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodPost, provider.Chat+"/chat/completions", strings.NewReader(`{"model":"m1"}`))
	if _, err := provider.Do(http.DefaultClient, request); err == nil || !strings.Contains(err.Error(), "generation") {
		t.Fatalf("stale generation was executed: %v", err)
	}
	current := extensionAccounts()[0]
	host.disabled = true
	request, _ = http.NewRequest(http.MethodPost, current.Chat+"/chat/completions", strings.NewReader(`{"model":"m1"}`))
	if _, err := current.Do(http.DefaultClient, request); err == nil {
		t.Fatal("disabled extension remained executable")
	}
}

func TestExtensionProviderModelsAndQuotaUseAccountScope(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	provider := extensionAccounts()[0]
	host.call = func(_ context.Context, method string, scope sdk.Scope, params any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		if scope.Provider != "vendor" || scope.Account != "alice" || scope.Generation != 1 {
			t.Fatalf("scope lost: %+v", scope)
		}
		wire, _ := json.Marshal(params)
		if strings.Contains(string(wire), "private-alice") {
			t.Fatal("adapter copied credentials into params")
		}
		if method == sdk.MethodProviderModels {
			return json.RawMessage(`{"models":[{"id":"m2","protocols":["messages"],"contextWindow":64000,"maxOutput":8000}]}`), nil
		}
		if method == sdk.MethodProviderUsage {
			return json.RawMessage(`{"usage":{},"windows":[{"name":"Weekly","used":62,"resetsAt":1800000000000}]}`), nil
		}
		t.Fatalf("unexpected method %s", method)
		return nil, nil
	}
	models, err := provider.Account.fetch(context.Background())
	if err != nil || len(models) != 1 || models[0].ID != "m2" || models[0].APIs[0] != string(Anthropic) {
		t.Fatalf("model discovery: %+v %v", models, err)
	}
	if listed := provider.Account.models(); len(listed) != 2 || listed[0].ID != "m2" || listed[1].ID != "m1" {
		t.Fatalf("refreshed models were not published: %+v", listed)
	}
	logins, _ := extensionLogins(provider.ID)
	quota := loginQuota(context.Background(), logins[0])
	if quota.Error != "" || len(quota.Windows) != 1 || quota.Windows[0].Used != 62 || quota.Windows[0].ResetsAt == nil {
		t.Fatalf("account quota: %+v", quota)
	}
}

func TestExtensionProviderRefreshesEnabledAccountCatalogs(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	ctx := t.Context()
	module := sdk.Scope{Plugin: host.manifest.ID}
	const vendor = "vendor"
	scope := func(account string, generation uint64) sdk.Scope {
		return sdk.Scope{Plugin: module.Plugin, Provider: vendor, Account: account, Generation: generation}
	}
	save := func(account string, generation uint64) {
		t.Helper()
		if _, err := host.store.SaveAccount(extensionhost.Account{
			Plugin: module.Plugin, Provider: vendor, ID: account, Auth: json.RawMessage(`{"access":"synthetic"}`),
		}, generation); err != nil {
			t.Fatal(err)
		}
		Changed()
	}
	save("carol", 0)
	id := ExtensionProviderID(module.Plugin, vendor)
	if err := SetLoginOn(id, "carol", false); err != nil {
		t.Fatal(err)
	}
	var calls []sdk.Scope
	host.call = func(_ context.Context, method string, selected sdk.Scope, params any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		calls = append(calls, selected)
		if _, ok := params.(sdk.ModelsRequest); !ok || method != sdk.MethodProviderModels || selected.Account == "carol" {
			return nil, errors.New("unexpected account catalog invocation")
		}
		if selected == scope("bob", 2) {
			return json.RawMessage(`{"models":[]}`), nil
		}
		return json.Marshal(sdk.ModelsResult{Models: []sdk.Model{
			{ID: selected.Account + "-model", Protocols: []protocolext.Protocol{"chat"}, ContextWindow: 32768, MaxOutput: 4096},
		}})
	}
	requireCalls := func(want ...sdk.Scope) {
		t.Helper()
		if !slices.Equal(calls, want) {
			t.Fatalf("catalog calls = %+v, want %+v", calls, want)
		}
		calls = nil
	}
	requireModels := func(models []catalog.Model, want ...string) {
		t.Helper()
		var ids []string
		for _, model := range models {
			ids = append(ids, model.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("catalog models = %v, want %v", ids, want)
		}
	}
	findBinding := func(account string) *extensionAccount {
		t.Helper()
		providers, err := ExtensionProviders()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range providers {
			if p.Account.User == account {
				return p.Account.extension
			}
		}
		t.Fatalf("account %s is unavailable", account)
		return nil
	}
	root := func(binding *extensionAccount) extensionhost.VersionedValue {
		t.Helper()
		value, err := host.store.StateGetContext(ctx, module, binding.modelCatalogKey())
		if err != nil {
			t.Fatal(err)
		}
		return value
	}

	p, err := Find(id)
	if err != nil {
		t.Fatal(err)
	}
	first, second := scope("alice", 1), scope("bob", 1)
	models, dropped, err := p.Refetch(ctx)
	if err != nil || len(dropped) != 0 {
		t.Fatalf("public refresh dropped %v: %v", dropped, err)
	}
	requireCalls(first, second)
	requireModels(models, "alice-model", "bob-model")
	requireModels(p.Account.models(), "alice-model", "bob-model")
	alice, bob := findBinding("alice"), findBinding("bob")
	aliceRoot, bobRoot := root(alice), root(bob)
	if aliceRoot.Version == 0 || bobRoot.Version == 0 || bytes.Equal(aliceRoot.Value, bobRoot.Value) || root(findBinding("carol")).Version != 0 {
		t.Fatal("each enabled account must keep its own durable catalog")
	}
	if _, err := p.Account.fetch(ctx); err != nil {
		t.Fatal(err)
	}
	requireCalls(first)
	if !slices.ContainsFunc(RefreshLists(ctx), func(list Listed) bool {
		return list.ID == id && list.Models == 2
	}) {
		t.Fatal("RefreshLists missed the combined public provider")
	}
	requireCalls(first, second)

	key := bob.modelCatalogKey()
	path := host.store.ModelCatalogPath(module.Plugin, key)
	old := time.Now().Add(-2 * accountListAge)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	extensionModelCache.Delete(key)
	relistAccounts(ctx, time.Now())
	requireCalls(second)
	after := root(bob)
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Before(time.Now().Add(-accountListAge)) ||
		after.Version != bobRoot.Version || !bytes.Equal(after.Value, bobRoot.Value) {
		t.Fatalf("unchanged relist rewrote the durable catalog: %v", err)
	}
	relistAccounts(ctx, time.Now())
	requireCalls()

	save("bob", 1)
	bob = findBinding("bob")
	if root(bob).Version != 0 {
		t.Fatal("a new generation reused the old catalog")
	}
	if FetchNew(3 * time.Second) {
		t.Fatal("FetchNew left the new generation unlisted")
	}
	requireCalls(scope("bob", 2))
	knownEmpty, known, err := bob.selectedModels(ctx)
	if !known || err != nil || len(knownEmpty) != 0 {
		t.Fatalf("empty discovered catalog = %v, known %v, error %v", knownEmpty, known, err)
	}
	if FetchNew(3 * time.Second) {
		t.Fatal("FetchNew treated an empty catalog as missing")
	}
	requireCalls()

	emptyRoot := root(bob)
	if _, err := host.store.StateCASContext(ctx, module, bob.modelCatalogKey(), emptyRoot.Version, json.RawMessage(`{"schema":2}`)); err != nil {
		t.Fatal(err)
	}
	if !FetchNew(3 * time.Second) {
		t.Fatal("FetchNew reported an unreadable catalog as resolved")
	}
	requireCalls()

	save("bob", 2)
	relistAccounts(ctx, time.Now())
	requireCalls(scope("bob", 3))
	if root(findBinding("bob")).Version == 0 {
		t.Fatal("periodic refresh did not save the current generation")
	}
}

func TestExtensionRelistHidesDeletedPickUntilItReturns(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	ctx := t.Context()
	const own, alias, keep = "old-model", "local-model", "keep-model"
	id := ExtensionProviderID(host.manifest.ID, "vendor")
	host.manifest.Providers[0].Models = []sdk.Model{{ID: own}, {ID: keep}}
	byAccount := map[string][]string{"alice": {keep}, "bob": {own}}
	var failAccount string
	host.call = func(_ context.Context, method string, scope sdk.Scope, _ any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		ids, ok := byAccount[scope.Account]
		if method != sdk.MethodProviderModels || !ok {
			t.Fatalf("unexpected model call: %s, account %q", method, scope.Account)
		}
		if failAccount == scope.Account || failAccount == "*" {
			return nil, errors.New("vendor catalog temporarily unavailable")
		}
		models := make([]sdk.Model, 0, len(ids))
		for _, id := range ids {
			models = append(models, sdk.Model{ID: id})
		}
		return json.Marshal(sdk.ModelsResult{Models: models})
	}
	find := func() *Provider {
		t.Helper()
		p, err := Find(id)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, changed, err := SetModelID(id+"/"+own, alias); err != nil || !changed {
		t.Fatalf("set model alias: changed=%t, %v", changed, err)
	}
	if err := SetModels(id, []string{alias, keep}); err != nil {
		t.Fatal(err)
	}
	expect := func(stage string, want ...string) {
		t.Helper()
		defer Hold()()
		p := find()
		for _, projection := range [][]catalog.Model{p.Exposed(), KeptListingContext(ctx, *p).Exposed} {
			var got []string
			for _, model := range projection {
				got = append(got, model.ID)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: exposed models %v, want %v", stage, got, want)
			}
		}
		if !slices.Equal(p.Models, []string{alias, keep}) {
			t.Fatalf("%s: relist changed saved picks %v", stage, p.Models)
		}
		shown, _ := CatalogFor("")
		var got []string
		for _, entry := range shown {
			if entry.Provider != nil && entry.Provider.ID == id {
				got = append(got, entry.ID)
			}
		}
		wantIDs := make([]string, 0, len(want))
		for _, model := range want {
			wantIDs = append(wantIDs, id+"/"+model)
		}
		slices.Sort(got)
		slices.Sort(wantIDs)
		if !slices.Equal(got, wantIDs) {
			t.Fatalf("%s: agent catalog %v, want %v", stage, got, wantIDs)
		}
	}
	expect("before first discovery", alias, keep)
	failAccount = "bob"
	if _, _, err := find().Refetch(ctx); err == nil {
		t.Fatal("partial refresh error was lost")
	}
	expect("while an enabled peer is unconfirmed", alias, keep)
	failAccount = ""
	if _, _, err := find().Refetch(ctx); err != nil {
		t.Fatal(err)
	}
	expect("on enabled peer", alias, keep)

	byAccount["bob"] = nil
	later := time.Now().Add(2 * accountListAge)
	if got := relistAccounts(ctx, later); !slices.Equal(got, []string{id, id}) {
		t.Fatalf("periodic relist: %v, want both accounts", got)
	}
	expect("after peer dropped the aliased model", keep)
	failAccount = "*"
	if _, _, err := find().Refetch(ctx); err == nil {
		t.Fatal("temporary refresh error was lost")
	}
	expect("after failed refresh", keep)
	failAccount = ""

	if err := catalog.SaveLive(id, "https://fixture.invalid", []catalog.Model{{ID: "legacy"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := find().Fetched(); ok {
		t.Fatal("SDK provider read a legacy live catalog")
	}
	byAccount["alice"] = nil
	if _, _, err := find().Refetch(ctx); err != nil {
		t.Fatal(err)
	}
	expect("after confirmed empty catalog")

	byAccount["bob"] = []string{own}
	if _, _, err := find().Refetch(ctx); err != nil {
		t.Fatal(err)
	}
	expect("after the same model returned on its peer", alias)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if available, exposed := find().AvailableAndExposed(canceled); len(available) != 0 || len(exposed) != 0 {
		t.Fatalf("canceled request returned available %v and exposed %v", available, exposed)
	}
}

func TestFetchNewBehindDoesNotWaitForExtensionStore(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	var calls atomic.Int32
	host.call = func(_ context.Context, method string, _ sdk.Scope, _ any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		if method != sdk.MethodProviderModels {
			return nil, errors.New("unexpected SDK method")
		}
		calls.Add(1)
		return json.RawMessage(`{"models":[{"id":"fixture-live"}]}`), nil
	}
	Changed()
	unlock, held := filelock.Lock(filepath.Join(host.Namespace(), "private", ".lock"), time.Second)
	if !held {
		t.Fatal("could not hold the SDK Store")
	}
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		FetchNewBehind(8 * time.Second)
	}()
	select {
	case <-returned:
		if !FetchingNew() {
			unlock()
			waitFetchingNew(t)
			t.Fatal("the pending catalog check was not reported")
		}
	case <-time.After(4 * time.Second):
		unlock()
		<-returned
		waitFetchingNew(t)
		t.Fatal("FetchNewBehind waited for the SDK Store")
	}
	unlock()
	waitFetchingNew(t)
	if asked := calls.Load(); asked != 2 {
		t.Fatalf("background check asked %d accounts, want 2", asked)
	}
}

func TestFetchNewBehindRechecksAccountInventory(t *testing.T) {
	const timeout = 5 * time.Second
	t.Run("enabled_during_refresh", func(t *testing.T) {
		host := fixtureExtensionProvider(t, true)
		id := ExtensionProviderID(host.manifest.ID, "vendor")
		if err := SetLoginOn(id, "bob", false); err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{})
		resume := make(chan struct{}, 1)
		t.Cleanup(func() {
			close(resume)
			waitFetchingNew(t)
		})
		var aliceCalls, bobCalls atomic.Int32
		host.call = func(ctx context.Context, method string, scope sdk.Scope, _ any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
			if method != sdk.MethodProviderModels || scope.Plugin != host.manifest.ID || scope.Provider != "vendor" || scope.Generation != 1 {
				return nil, errors.New("unexpected catalog scope")
			}
			switch scope.Account {
			case "alice":
				if aliceCalls.Add(1) == 1 {
					close(entered)
					select {
					case <-resume:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			case "bob":
				bobCalls.Add(1)
			default:
				return nil, errors.New("unexpected catalog account")
			}
			return json.Marshal(sdk.ModelsResult{Models: []sdk.Model{{ID: scope.Account + "-model"}}})
		}
		FetchNewBehind(timeout)
		select {
		case <-entered:
		case <-time.After(timeout):
			t.Fatal("Alice's catalog request did not start")
		}
		if err := SetLoginOn(id, "bob", true); err != nil {
			t.Fatal(err)
		}
		resume <- struct{}{}
		waitFetchingNew(t)
		if alice, bob := aliceCalls.Load(), bobCalls.Load(); alice != 1 || bob != 0 {
			t.Fatalf("first catalog check called Alice %d and Bob %d times, want 1 and 0", alice, bob)
		}
		FetchNewBehind(timeout)
		waitFetchingNew(t)
		if alice, bob := aliceCalls.Load(), bobCalls.Load(); alice != 1 || bob != 1 {
			t.Fatalf("immediate follow-up called Alice %d and Bob %d times in total, want 1 and 1", alice, bob)
		}
		providers, err := ExtensionProviders()
		if err != nil {
			t.Fatal(err)
		}
		pos := slices.IndexFunc(providers, func(p Provider) bool { return p.Account.User == "bob" })
		if pos < 0 {
			t.Fatal("Bob's account is missing")
		}
		binding := providers[pos].Account.extension
		root, err := host.store.StateGetContext(t.Context(), sdk.Scope{Plugin: host.manifest.ID}, binding.modelCatalogKey())
		if err != nil || root.Version == 0 {
			t.Fatalf("Bob's catalog was not published: version %d, error %v", root.Version, err)
		}
	})
	t.Run("incomplete_inventory", func(t *testing.T) {
		host, _, healthy := fixtureExtensionDiscovery(t)
		if err := SetLoginOn(healthy, "carol", false); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { waitFetchingNew(t) })
		var calls atomic.Int32
		host.call = func(_ context.Context, method string, scope sdk.Scope, _ any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
			if method != sdk.MethodProviderModels || scope.Plugin != host.manifest.ID {
				return nil, errors.New("unexpected catalog call")
			}
			calls.Add(1)
			return json.RawMessage(`{"models":[{"id":"discovered"}]}`), nil
		}
		host.configError = host.manifest.ID
		missing := FetchNew(timeout)
		if asked := calls.Load(); asked != 0 {
			t.Fatalf("an unavailable module received %d catalog calls", asked)
		}
		host.configError = ""
		FetchNewBehind(timeout)
		waitFetchingNew(t)
		if !missing || calls.Load() != 2 {
			t.Fatalf("incomplete inventory reported missing %v and recovery asked %d accounts, want true and 2", missing, calls.Load())
		}
	})
}

func TestExtensionProviderStreamAndAcceptedReplayFence(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	provider := extensionAccounts()[0]
	var calls atomic.Int32
	host.call = func(_ context.Context, method string, scope sdk.Scope, params any, consume func(extensionhost.Event) error) (json.RawMessage, error) {
		calls.Add(1)
		request := params.(sdk.ExecuteRequest)
		if method != sdk.MethodProviderExecute || request.Model != "m1" || request.Protocol != "chat" ||
			scope.Operation == "" || scope.Operation != request.OperationID || scope.Account != "alice" || scope.Generation != 1 {
			return nil, errors.New("execution scope was not preserved")
		}
		if request.Headers.Get("Authorization") != "" || request.Credentials != nil {
			return nil, errors.New("credential escaped the auth frame")
		}
		for _, event := range []extensionhost.Event{
			{Name: "accepted", Data: json.RawMessage(`{"operationId":"` + scope.Operation + `"}`)},
			{Name: "headers", Data: json.RawMessage(`{"status":200,"headers":{"Content-Type":["application/json"]}}`)},
			{Name: "data", Data: json.RawMessage(`"eyJvayI6dHJ1ZX0="`)},
			{Name: "usage", Data: json.RawMessage(`{"inputTokens":12,"outputTokens":3}`)},
		} {
			if err := consume(event); err != nil {
				return nil, err
			}
		}
		return json.RawMessage(`{"status":200,"outcome":"completed"}`), nil
	}
	ctx, attempt := WithExtensionAttempt(context.Background())
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, provider.Chat+"/chat/completions", strings.NewReader(`{"model":"m1"}`))
	request.Header.Set("Authorization", "Bearer gateway-secret")
	response, err := provider.Do(http.DefaultClient, request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(body) != `{"ok":true}` {
		t.Fatalf("stream body: %s %v", body, err)
	}
	if totals := attempt.Usage(); totals == nil || totals.InputTokens != 12 || totals.OutputTokens != 3 {
		t.Fatalf("usage event was lost: %+v", totals)
	}
	second, _ := http.NewRequestWithContext(ctx, http.MethodPost, provider.Chat+"/chat/completions", strings.NewReader(`{"model":"m1"}`))
	if _, err := provider.Do(http.DefaultClient, second); err == nil || calls.Load() != 1 {
		t.Fatalf("accepted operation was replayed: calls=%d error=%v", calls.Load(), err)
	}
}

func TestExtensionProviderTerminalOutcomePreservesTypedError(t *testing.T) {
	for _, outcome := range []string{"accepted", "uncertain", "completed", "not-started"} {
		for _, rpc := range []bool{false, true} {
			name := outcome + "/host"
			if rpc {
				name = outcome + "/rpc"
			}
			t.Run(name, func(t *testing.T) {
				host := fixtureExtensionProvider(t, true)
				provider := extensionAccounts()[0]
				var original error = &extensionhost.OutcomeError{Outcome: outcome, Cause: io.ErrUnexpectedEOF}
				if rpc {
					original = &sdk.Error{Code: "operation_conflict", Outcome: outcome}
				}
				host.call = func(context.Context, string, sdk.Scope, any, func(extensionhost.Event) error) (json.RawMessage, error) {
					return nil, original
				}
				ctx, attempt := WithExtensionAttempt(context.Background())
				request, _ := http.NewRequestWithContext(ctx, http.MethodPost, provider.Chat+"/chat/completions", strings.NewReader(`{"model":"m1"}`))
				_, err := provider.Do(http.DefaultClient, request)
				if !errors.Is(err, original) {
					t.Fatalf("operation lost its typed error: %v", err)
				}
				terminal := outcome != "not-started"
				if got := attempt.Outcome(false); (got != nil) != terminal {
					t.Fatalf("outcome %s replay fence: %v", outcome, got)
				}
			})
		}
	}
}

func TestExtensionAuthSavesWithGenerationCAS(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	scope := sdk.Scope{Plugin: host.manifest.ID, Provider: "vendor", Account: "alice", Generation: 1}
	host.refresh = func(_ context.Context, id string, got sdk.Scope) (sdk.AuthResult, error) {
		if id != scope.Plugin || got != scope {
			t.Fatalf("refresh scope: %s %+v", id, got)
		}
		_, err := host.store.SaveAccount(extensionhost.Account{
			Plugin: scope.Plugin, Provider: scope.Provider, ID: scope.Account,
			Auth: json.RawMessage(`{"access":"new-access"}`),
		}, scope.Generation)
		return sdk.AuthResult{ID: scope.Account}, err
	}
	result, err := RefreshExtensionAuth(context.Background(), scope)
	if err != nil || result.ID != "alice" || result.Credentials != nil {
		t.Fatalf("refresh: %+v %v", result, err)
	}
	if _, err := RefreshExtensionAuth(context.Background(), scope); err == nil {
		t.Fatal("stale refresh overwrote the newer credential generation")
	}
	account, err := host.store.GetAccount(scope.Plugin, scope.Provider, scope.Account)
	if err != nil || account.Generation != 2 || string(account.Auth) != `{"access":"new-access"}` {
		t.Fatalf("saved account: %+v %v", account, err)
	}
}

func TestExtensionProviderNativeMetadataAndStableOperationIdentity(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	provider := extensionAccounts()[0]
	type captured struct {
		scope     sdk.Scope
		native    json.RawMessage
		requestID string
		callerID  string
	}
	var seen []captured
	host.call = func(_ context.Context, _ string, scope sdk.Scope, params any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		request := params.(sdk.ExecuteRequest)
		var options struct {
			Native    json.RawMessage `json:"native"`
			RequestID string          `json:"requestId"`
			CallerID  string          `json:"callerId"`
		}
		if err := json.Unmarshal(request.Options, &options); err != nil {
			return nil, err
		}
		seen = append(seen, captured{scope, options.Native, options.RequestID, options.CallerID})
		return json.RawMessage(`{"status":204,"outcome":"completed"}`), nil
	}
	send := func(plugin, requestID, callerID, session string) {
		t.Helper()
		ctx := extensionhost.WithRequestMetadata(extensionhost.WithCallerID(context.Background(), callerID), extensionhost.RequestMetadata{
			Plugin: plugin, RequestID: requestID, CallerID: callerID,
			Value: json.RawMessage(`{"nativeTag":"private-to-owner","callerId":"raw-spoofed"}`),
		})
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, provider.Chat+"/chat/completions", strings.NewReader(`{"model":"m1"}`))
		request.Header.Set(ConversationHeader, session)
		request.Header.Set(SessionToPluginHeader, "session-a")
		request.Header.Set("X-Magpie-Caller-ID", "client-spoofed")
		response, err := provider.Do(http.DefaultClient, request)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}
	send(host.manifest.ID, "native-1", "host-caller-a", "session-a")
	send(host.manifest.ID, "native-1", "host-caller-a", "session-a")
	send("another.module", "native-1", "host-caller-a", "session-a")
	send(host.manifest.ID, "", "host-caller-a", "session-a")
	send(host.manifest.ID, "", "host-caller-a", "session-a")
	if seen[0].scope.Operation != seen[1].scope.Operation || seen[0].requestID != "native-1" ||
		seen[0].scope.Session != "session-a" ||
		!strings.Contains(string(seen[0].native), "private-to-owner") {
		t.Fatalf("native request identity was not preserved: %+v", seen[:2])
	}
	if seen[2].requestID != "" || seen[2].callerID != "host-caller-a" || len(seen[2].native) != 0 || seen[2].scope.Operation == seen[0].scope.Operation {
		t.Fatalf("another module's native metadata escaped: %+v", seen[2])
	}
	if seen[3].scope.Operation == seen[4].scope.Operation {
		t.Fatal("independent calls without a native request ID reused an operation")
	}
	send(host.manifest.ID, "native-1", "host-caller-b", "session-a")
	if seen[5].scope.Operation == seen[0].scope.Operation {
		t.Fatal("different callers sharing a native request ID collided")
	}
	if seen[0].callerID != "host-caller-a" || seen[5].callerID != "host-caller-b" {
		t.Fatal("native caller options lost their trusted host identity")
	}
	send(host.manifest.ID, "native-1", "host-caller-a", "session-b")
	if seen[6].scope.Operation == seen[0].scope.Operation || seen[6].scope.Session != "session-b" {
		t.Fatal("different sessions sharing a native request ID collided")
	}
	send(host.manifest.ID, "native-1", "host-caller-a", "")
	if seen[7].scope.Operation != seen[0].scope.Operation || seen[7].scope.Session != "session-a" {
		t.Fatal("the effective session changed the native operation identity")
	}
	scope, _ := provider.ExtensionScope()
	if _, err := host.store.SaveAccount(extensionhost.Account{Plugin: scope.Plugin, Provider: scope.Provider, ID: scope.Account,
		Auth: json.RawMessage(`{"access":"rotated"}`)}, scope.Generation); err != nil {
		t.Fatal(err)
	}
	provider = extensionAccounts()[0]
	send(host.manifest.ID, "native-1", "host-caller-a", "session-a")
	if seen[8].scope.Operation != seen[0].scope.Operation || seen[8].scope.Generation == seen[0].scope.Generation {
		t.Fatal("reauthentication changed the logical native operation or lost its account generation")
	}
}

func TestExtensionProviderCacheIsolatedBetweenStores(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	first := extensionAccounts()[0].Account.extension
	if _, err := first.writeModelCatalog(t.Context(), sdk.ModelsResult{Models: []sdk.Model{
		{ID: "m1", Price: &sdk.ModelPrice{Input: 91, Output: 92}, Efforts: []string{"high"}},
	}}, extensionhost.VersionedValue{}); err != nil {
		t.Fatal(err)
	}
	if models, err := first.models(); err != nil || len(models) != 1 || models[0].Price == nil ||
		models[0].Price.Input != 91 || !slices.Equal(models[0].Efforts, []string{"high"}) {
		t.Fatalf("cached model metadata was lost: %+v %v", models, err)
	}
	root := t.TempDir()
	other := &fixtureExtensionProviderHost{manifest: host.manifest, store: extensionhost.NewStore(root), namespace: root}
	account, err := other.store.SaveAccount(extensionhost.Account{Plugin: first.scope.Plugin, Provider: first.scope.Provider,
		ID: first.scope.Account, Auth: json.RawMessage(`{"access":"private-other-store"}`)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	scope := first.scope
	scope.Generation = account.Generation
	second := &extensionAccount{host: other, manifest: host.manifest, descriptor: first.descriptor, scope: scope, modelKey: first.modelKey}
	if first.cacheKey() == second.cacheKey() {
		t.Fatal("different stores share a model-cache namespace")
	}
	models, err := second.models()
	if err != nil || len(models) != 1 || models[0].ID != "m1" || models[0].Price != nil || len(models[0].Efforts) != 0 {
		t.Fatalf("another configuration's cached models escaped: %+v %v", models, err)
	}
}

func TestExtensionProviderGenerationInvalidatesRoutingFreshness(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	provider := extensionAccounts()[0]
	UsageRead(provider.ID, "alice")
	bobReadAt := time.Now().Add(-time.Second)
	usedCache.Lock()
	if usedCache.m == nil {
		usedCache.m = map[string]map[string]Allowance{}
	}
	if usedCache.read == nil {
		usedCache.read = map[string]readState{}
	}
	usedCache.m[provider.ID] = map[string]Allowance{
		"alice": {{Used: 87}}, "bob": {{Used: 23}},
	}
	usedCache.read[provider.ID+"/alice"] = readState{at: time.Now()}
	usedCache.read[provider.ID+"/bob"] = readState{at: bobReadAt}
	usedCache.Unlock()
	scope, _ := provider.ExtensionScope()
	if _, err := host.store.SaveAccount(extensionhost.Account{Plugin: scope.Plugin, Provider: scope.Provider, ID: scope.Account,
		Auth: json.RawMessage(`{"access":"new-generation"}`)}, scope.Generation); err != nil {
		t.Fatal(err)
	}
	if _, _, known := UsageRead(provider.ID, "alice"); known {
		t.Fatal("new generation inherited old routing freshness")
	}
	if at, failed, known := UsageRead(provider.ID, "bob"); !known || failed || !at.Equal(bobReadAt) {
		t.Fatal("one account's replacement discarded another account's routing freshness")
	}
	usedCache.Lock()
	_, retained := usedCache.m[provider.ID]["alice"]
	bob := usedCache.m[provider.ID]["bob"]
	usedCache.Unlock()
	if retained {
		t.Fatal("new generation inherited the old routing allowance")
	}
	if len(bob) != 1 || bob[0].Used != 23 {
		t.Fatal("one account's replacement discarded another account's routing allowance")
	}
}

func TestExtensionProviderAccountModelUnionAndAllPaused(t *testing.T) {
	fixtureExtensionProvider(t, true)
	all, err := ExtensionProviders()
	if err != nil {
		t.Fatal(err)
	}
	for index, model := range []sdk.Model{
		{ID: "alice-only", Protocols: []protocolext.Protocol{"chat"}},
		{ID: "bob-only", Protocols: []protocolext.Protocol{"messages"}},
	} {
		if _, err := all[index].Account.extension.writeModelCatalog(t.Context(), sdk.ModelsResult{Models: []sdk.Model{model}}, extensionhost.VersionedValue{}); err != nil {
			t.Fatal(err)
		}
	}
	primary := extensionAccounts()[0]
	if models := primary.Account.models(); len(models) != 2 {
		t.Fatalf("provider did not expose the in-use accounts' union: %+v", models)
	}
	if primary.Account.Lists("bob-only") || !primary.Account.Lists("alice-only") || !primary.AlsoOn()[0].Account.Lists("bob-only") {
		t.Fatal("model union erased account-specific model restrictions")
	}
	if err := SetLoginOn(primary.ID, "alice", false); err != nil {
		t.Fatal(err)
	}
	if err := SetLoginOn(primary.ID, "bob", false); err != nil {
		t.Fatal(err)
	}
	paused := extensionAccounts()
	if len(paused) != 1 || !paused[0].OwnPaused() || len(paused[0].AlsoOn()) != 0 {
		t.Fatalf("all-paused provider remained routable or disappeared: %+v", paused)
	}
}

func TestExtensionAgentModelProtocolsAreAccountScoped(t *testing.T) {
	fixtureExtensionProvider(t, true)
	providers, err := ExtensionProviders()
	if err != nil || len(providers) != 2 {
		t.Fatalf("expected two providers, got %d: %v", len(providers), err)
	}
	if providers[0].ID != providers[1].ID || providers[0].Account.User == providers[1].Account.User {
		t.Fatal("fixture must expose two accounts under the same provider ID")
	}
	const model = "same-model"
	for index, protocol := range []protocolext.Protocol{"chat", "messages"} {
		result := sdk.ModelsResult{Models: []sdk.Model{{ID: model, Protocols: []protocolext.Protocol{protocol}}}}
		if _, err := providers[index].Account.extension.writeModelCatalog(t.Context(), result, extensionhost.VersionedValue{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, check := range []struct {
		account  int
		api      Protocol
		endpoint string
	}{
		{0, Chat, "/v1/chat/completions"},
		{1, Anthropic, "/v1/messages"},
		{0, Chat, "/v1/chat/completions"},
	} {
		account := &providers[check.account]
		api, endpoints := AgentModelProtocols(Entry{Provider: account, Model: model}, nil)
		if api != check.api || len(endpoints) != 1 || endpoints[0] != check.endpoint {
			t.Fatalf("account %q has %q %v, want %q [%s]", account.Account.User, api, endpoints, check.api, check.endpoint)
		}
	}
}

func TestExtensionProviderPartialUsageDoesNotInventZero(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	provider := extensionAccounts()[0]
	logins, _ := extensionLogins(provider.ID)
	raw := json.RawMessage(`{"usage":{},"windows":[
		{"name":"real-zero","used":0},
		{"name":"absent"},
		{"name":"null","used":null},
		{"name":"flagged","used":0,"unknown":true,"error":"unavailable\n detail","asOf":1794470340000},
		{"name":"cached","used":70,"asOf":1794470340000}
	]}`)
	host.call = func(context.Context, string, sdk.Scope, any, func(extensionhost.Event) error) (json.RawMessage, error) {
		return raw, nil
	}
	quota := extensionQuota(context.Background(), logins[0])
	if quota.Error != "" || len(quota.Windows) != 5 || quota.Windows[0].Unknown || quota.Windows[0].Text || quota.Windows[0].Used != 0 {
		t.Fatalf("real zero or partial windows changed: %+v", quota)
	}
	for _, index := range []int{1, 2, 3} {
		window := quota.Windows[index]
		if !window.Unknown || !window.Text || window.Display == "" {
			t.Fatalf("missing reading became zero percent: %+v", window)
		}
		if _, recorded := pointOf(window, time.Now(), time.Now()); recorded {
			t.Fatalf("unknown reading became history: %+v", window)
		}
	}
	if strings.Contains(quota.Windows[3].Display, "\n") || quota.Windows[3].AsOf == nil || quota.Windows[3].Error == "" {
		t.Fatalf("window error or provenance lost: %+v", quota.Windows[3])
	}
	if !quota.Windows[4].Text || quota.Windows[4].AsOf == nil || !strings.Contains(quota.Windows[4].Display, "70%") {
		t.Fatalf("cached window became a fresh percentage: %+v", quota.Windows[4])
	}
	if _, known := routedAllowance(provider.ID, "alice", quota, time.Now()); known {
		t.Fatal("an incomplete subset became an authoritative account allowance")
	}
	if state := (loginUsageEntry{read: quota, at: time.Now()}).state(); !state.failed {
		t.Fatal("partial usage became a verified fresh routing reading")
	}
	raw = json.RawMessage(`{"usage":{},"asOf":1794470400123,"readDeferred":true,"error":"partial read","windows":[{"name":"real-zero","used":0}]}`)
	deferred := extensionQuota(context.Background(), logins[0])
	if deferred.Error != "partial read" || !deferred.ReadDeferred || deferred.AsOf == nil ||
		deferred.AsOf.UnixMilli() != 1794470400123 || len(deferred.Windows) != 1 || deferred.Windows[0].Used != 0 {
		t.Fatalf("global freshness or partial data lost: %+v", deferred)
	}
	raw = json.RawMessage(`{"usage":{},"readDeferred":true,"windows":[{"name":"quota","used":90}]}`)
	deferred = readNow(extensionQuota(context.Background(), logins[0]))
	if deferred.ReadAt != nil || deferred.AsOf != nil || !deferred.ReadDeferred || deferred.Error != "" {
		t.Fatalf("deferred read acquired invented provenance: %+v", deferred)
	}
	if alerts := dueAlerts([]SubscriptionQuota{deferred}, map[string]alertMark{}, 80, 0, time.Now()); len(alerts) != 0 {
		t.Fatalf("deferred reading raised a fresh alert: %+v", alerts)
	}
}

func TestExtensionProviderUsageRejectsInvalidNumbers(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	provider := extensionAccounts()[0]
	logins, _ := extensionLogins(provider.ID)
	var raw json.RawMessage
	host.call = func(context.Context, string, sdk.Scope, any, func(extensionhost.Event) error) (json.RawMessage, error) {
		return raw, nil
	}
	for _, number := range []string{"NaN", "Infinity", "1e309", "-1", "101"} {
		raw = json.RawMessage(`{"usage":{},"windows":[{"name":"quota","used":` + number + `}]}`)
		quota := extensionQuota(context.Background(), logins[0])
		if quota.Error == "" || len(quota.Windows) != 0 {
			t.Fatalf("invalid quota %s became a usable reading: %+v", number, quota)
		}
	}
}

type discoveryExtensionHost struct {
	*fixtureExtensionProviderHost
	entries     []extensionhost.Installed
	catalogErr  error
	configError string
	listCalls   atomic.Int64
	storeCalls  atomic.Int64
}

func (host *discoveryExtensionHost) List() ([]extensionhost.Installed, error) {
	host.listCalls.Add(1)
	return host.entries, host.catalogErr
}

func (host *discoveryExtensionHost) ListContext(ctx context.Context) ([]extensionhost.Installed, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return host.List()
}

func (host *discoveryExtensionHost) ModuleConfig(_ context.Context, id string) (sdk.ConfigSnapshot, error) {
	if id == host.configError {
		return sdk.ConfigSnapshot{}, errors.New("bad configuration")
	}
	return sdk.ConfigSnapshot{Version: "0", Values: json.RawMessage(`{}`)}, nil
}

func (host *discoveryExtensionHost) Store() *extensionhost.Store {
	host.storeCalls.Add(1)
	return host.store
}

func fixtureExtensionDiscovery(t *testing.T) (*discoveryExtensionHost, string, string) {
	t.Helper()
	fixture := fixtureExtensionProvider(t, true)
	other := fixture.manifest.Clone()
	other.ID = "fixture.other"
	if _, err := fixture.store.SaveAccount(extensionhost.Account{Plugin: other.ID, Provider: "vendor", ID: "carol",
		Auth: json.RawMessage(`{}`)}, 0); err != nil {
		t.Fatal(err)
	}
	host := &discoveryExtensionHost{fixtureExtensionProviderHost: fixture, entries: []extensionhost.Installed{
		{Manifest: fixture.manifest, Revision: "fixture"}, {Manifest: other, Revision: "fixture"},
	}}
	providerExtensionHost = func() extensionProviderHost { return host }
	return host, ExtensionProviderID(fixture.manifest.ID, "vendor"), ExtensionProviderID(other.ID, "vendor")
}

func TestExtensionDiscoveryIsolatesModuleFailures(t *testing.T) {
	for _, failure := range []string{"configuration", "account store", "ambiguous IDs"} {
		t.Run(failure, func(t *testing.T) {
			host, broken, healthy := fixtureExtensionDiscovery(t)
			switch failure {
			case "configuration":
				host.configError = host.manifest.ID
			case "account store":
				path := filepath.Join(host.namespace, "private", host.manifest.ID, "accounts.json")
				if err := os.WriteFile(path, []byte(`{"broken":`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "ambiguous IDs":
				if _, err := host.store.SaveAccount(extensionhost.Account{Plugin: host.manifest.ID, Provider: "vendor", ID: "Alice",
					Auth: json.RawMessage(`{}`)}, 0); err != nil {
					t.Fatal(err)
				}
			}
			providers, err := ExtensionProviders()
			if err != nil || len(providers) != 1 || providers[0].ID != healthy {
				t.Fatalf("discovery after %s: %+v, %v", failure, providers, err)
			}
			if logins, _ := extensionLogins(broken); len(logins) != 0 {
				t.Fatalf("unavailable provider exposed logins: %+v", logins)
			}
			saved, err := readLoginsFile()
			if err != nil || len(saved) != 0 {
				t.Fatalf("discovery published bad account policy: %+v, %v", saved, err)
			}
		})
	}
}

func TestExtensionDiscoveryRejectsSharedReadFailures(t *testing.T) {
	host, _, _ := fixtureExtensionDiscovery(t)
	host.catalogErr = errors.New("bad shared catalog")
	if providers, err := ExtensionProviders(); providers != nil || !errors.Is(err, host.catalogErr) {
		t.Fatalf("shared catalog failure: %+v, %v", providers, err)
	}
	host.catalogErr = nil
	path := loginsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"broken":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if providers, err := ExtensionProviders(); providers != nil || err == nil {
		t.Fatalf("shared policy failure: %+v, %v", providers, err)
	}
}

func TestAllLoginsDiscoversExtensionProvidersOnce(t *testing.T) {
	host, first, second := fixtureExtensionDiscovery(t)
	if err := SetLoginOn(first, "alice", false); err != nil {
		t.Fatal(err)
	}
	host.listCalls.Store(0)
	logins := Logins("")
	if count := host.listCalls.Load(); count != 1 {
		t.Fatalf("listed SDK catalog %d times", count)
	}
	for _, want := range []struct {
		agent, user string
		on          bool
	}{{first, "alice", false}, {first, "bob", true}, {second, "carol", true}} {
		index := slices.IndexFunc(logins, func(login Login) bool { return login.Agent == want.agent && login.User == want.user })
		if index < 0 || logins[index].On != want.on || logins[index].Active != want.on {
			t.Fatalf("wrong login for %s: %+v", want.user, logins)
		}
	}
}

func TestExtensionDiscoveryReadsAccountsOncePerModule(t *testing.T) {
	fixture := fixtureExtensionProvider(t, true)
	other := fixture.manifest.Providers[0]
	other.ID = "other"
	fixture.manifest.Providers = append(fixture.manifest.Providers, other)
	if _, err := fixture.store.SaveAccount(extensionhost.Account{
		Plugin: fixture.manifest.ID, Provider: other.ID, ID: "carol",
		Name: "Carol's subscription", Auth: json.RawMessage(`{}`),
	}, 0); err != nil {
		t.Fatal(err)
	}
	host := &discoveryExtensionHost{fixtureExtensionProviderHost: fixture,
		entries: []extensionhost.Installed{{Manifest: fixture.manifest, Revision: "fixture"}}}
	providerExtensionHost = func() extensionProviderHost { return host }
	providers, err := ExtensionProviders()
	if err != nil || len(providers) != 3 {
		t.Fatalf("provider discovery: %+v, %v", providers, err)
	}
	index := slices.IndexFunc(providers, func(row Provider) bool { return row.Account.User == "carol" })
	if index < 0 {
		t.Fatal("other descriptor lost its account")
	}
	selected := providers[index].Account.extension
	if selected.scope.Provider != other.ID || selected.scope.Generation != 1 || selected.name != "Carol's subscription" {
		t.Fatalf("unexpected account scope or label: %+v, %q", selected.scope, selected.name)
	}
	if count := host.storeCalls.Load(); count != 2 {
		t.Fatalf("ownership and module accounts made %d store lookups, want 2", count)
	}
}

func TestSDKQuotaShowsProviderNameAndKeepsAccountID(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	scope := sdk.Scope{Plugin: host.manifest.ID, Provider: "vendor", Account: "alice", Generation: 1}
	_, err := saveExtensionAuth(t.Context(), host, scope, sdk.AuthResult{ID: "alice", Name: "reader@example.test", Credentials: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	id := ExtensionProviderID(scope.Plugin, scope.Provider)
	read := []SubscriptionQuota{{Provider: id, User: "alice"}, {Provider: id, User: "bob"}}
	got := withAccountNames(read)
	if got[0].User != "alice" || got[0].Alias != "reader@example.test" || got[0].Named || got[1].Alias != "" {
		t.Fatalf("wrong usage labels: %q %q", got[0].Alias, got[1].Alias)
	}
	if err := SetAccountName(id, "alice", "My account"); err != nil {
		t.Fatal(err)
	}
	got = withAccountNames(read)
	if got[0].User != "alice" || got[0].Alias != "My account" || !got[0].Named {
		t.Fatalf("user alias did not take precedence: %q", got[0].Alias)
	}
}
