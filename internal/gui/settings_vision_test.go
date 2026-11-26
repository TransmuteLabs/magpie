package gui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/autostart"
	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/extension/testdata/authfixture"
	"github.com/yetone/magpie/internal/proc"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/routes"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
	"github.com/yetone/magpie/pkg/protocolext"
)

type settingsContextAtDisabledHits struct {
	context.Context
	once   sync.Once
	change func()
}

func (ctx *settingsContextAtDisabledHits) Err() error {
	if pc, _, _, ok := runtime.Caller(1); ok {
		if caller := runtime.FuncForPC(pc); caller != nil &&
			caller.Name() == "github.com/yetone/magpie/internal/provider.DisabledHitsFor" {
			ctx.once.Do(ctx.change)
		}
	}
	return ctx.Context.Err()
}

func TestSettingsVisionEffectiveModel(t *testing.T) {
	sandboxHome(t)
	t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
	const id, endpoint = "eye", "http://127.0.0.1:9/v1"
	const auto, manual = id + "/seer-mini", id + "/seer-manual"
	if err := provider.Save(provider.Provider{
		ID: id, Name: "Eye", Chat: endpoint, Key: "test-key", Models: []string{"seer-mini", "seer-manual"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SaveLive(id, endpoint, []catalog.Model{
		{ID: "seer-mini", Efforts: []string{"high", "low"}},
		{ID: "seer-manual", Efforts: []string{"medium", "low"}},
	}); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(filepath.Dir(provider.Path()), "auto-picks.json")
	if err := os.WriteFile(held, []byte(`{"seeded":true,"vision":"eye"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	handler := Handler(nil, nil)
	for _, test := range []struct {
		name, picked, missing, effort string
		levels                        []string
	}{
		{name: "automatic", effort: "high", levels: []string{"low", "high"}},
		{name: "manual", picked: manual, effort: "medium", levels: []string{"low", "medium"}},
		{name: "missing", picked: "gone/eye", missing: "gone/eye", effort: "high", levels: []string{"low", "high"}},
		{name: "off", picked: "off"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := settings.Load()
			cfg.Vision, cfg.VisionEffort = test.picked, "xhigh"
			cfg.ModelImages = map[string]bool{auto: true, manual: true}
			if err := settings.Save(cfg); err != nil {
				t.Fatal(err)
			}
			read := func() {
				t.Helper()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/settings", nil)
				reply := do(handler, req)
				var got settingsJSON
				if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &got) != nil {
					t.Fatalf("GET /api/settings: %d %s", reply.Code, reply.Body)
				}
				if got.Vision != test.picked || got.VisionAuto != auto || got.VisionMissing != test.missing ||
					got.VisionEffortNow != test.effort || !slices.Equal(got.VisionEfforts, test.levels) {
					t.Fatalf("vision = %q, auto %q, missing %q, levels %q, effort %q",
						got.Vision, got.VisionAuto, got.VisionMissing, got.VisionEfforts, got.VisionEffortNow)
				}
			}
			read()
			read()
		})
	}
}

func TestSettingsVisionFollowsForeignSDKCatalog(t *testing.T) {
	const module, vendor, model = "fixture.settings-vision-models", "vendor", "peer-fixture-vision-mini"
	const peer = "settings-vision-catalog-peer"
	id := provider.ExtensionProviderID(module, vendor)
	if slices.Contains(os.Args, peer) {
		providerAuthFixtureManager(t)
		selected, err := provider.Find(id)
		if err != nil || !selected.IsExtension() || !selected.Account.Lists(model) {
			t.Fatalf("peer could not select the SDK manifest model: %v", err)
		}
		models, err := selected.Fetch(t.Context())
		if err != nil || len(models) != 0 || selected.Account.Lists(model) {
			t.Fatalf("peer did not publish the confirmed empty catalog: models=%v, err=%v", models, err)
		}
		return
	}

	t.Run("before_request", func(t *testing.T) {
		testSettingsVisionCatalogWithdrawal(t, id, module, vendor, model, peer, false)
	})
	t.Run("during_response", func(t *testing.T) {
		testSettingsVisionCatalogWithdrawal(t, id, module, vendor, model, peer, true)
	})
}

func testSettingsVisionCatalogWithdrawal(t *testing.T, id, module, vendor, model, peer string, during bool) {
	t.Helper()
	home := sandboxHome(t)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	t.Setenv("MAGPIE_PLUGIN_MARKET", "off")
	manager := providerAuthFixtureManager(t)
	manifest := authfixture.Manifest()
	manifest.ID = module
	manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.OutboundExecutor)
	manifest.Providers[0].Models = []sdk.Model{{ID: model, Vision: true, Efforts: []string{"low", "high"}}}
	installProviderAuthFixture(t, manager, &manifest)
	if _, err := manager.Store().SaveAccount(extension.Account{
		Plugin: module, Provider: vendor, ID: "fixture-account", Auth: json.RawMessage(`{"token":"fixture"}`),
	}, 0); err != nil {
		t.Fatal(err)
	}
	cfg := settings.Load()
	cfg.VisionEffort = "high"
	if err := settings.Save(cfg); err != nil {
		t.Fatal(err)
	}
	provider.Changed()
	t.Cleanup(provider.Changed)

	handler := Handler(nil, nil)
	read := func() settingsJSON {
		t.Helper()
		reply := do(handler, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/settings", nil))
		var got settingsJSON
		if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &got) != nil {
			t.Fatalf("GET /api/settings: %d %s", reply.Code, reply.Body)
		}
		return got
	}
	full := id + "/" + model
	offersModel := func(models []modelRef) bool {
		return slices.ContainsFunc(models, func(item modelRef) bool { return item.ID == full })
	}
	withdrawn := func(got settingsJSON) bool {
		return got.VisionAuto == "" && !offersModel(got.VisionModels) && !offersModel(got.TitleModels) &&
			len(got.VisionEfforts) == 0 && got.VisionEffortNow == ""
	}
	for range 2 {
		got := read()
		if got.VisionAuto != full || !offersModel(got.VisionModels) || !offersModel(got.TitleModels) ||
			got.VisionEffortNow != "high" ||
			!slices.Equal(got.VisionEfforts, []string{"low", "high"}) {
			t.Fatalf("manifest model missing from Settings: auto=%q vision=%t title=%t levels=%v effort=%q",
				got.VisionAuto, offersModel(got.VisionModels), offersModel(got.TitleModels), got.VisionEfforts, got.VisionEffortNow)
		}
	}
	publish := func() {
		t.Helper()
		stamp := provider.StampNow()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		writer := proc.CommandContext(ctx, executable,
			"-test.run=^TestSettingsVisionFollowsForeignSDKCatalog$", "-test.count=1", "--", peer,
		)
		if output, err := writer.CombinedOutput(); err != nil {
			t.Fatalf("publish models from another process: %v\n%s", err, output)
		}
		if provider.StampNow() != stamp {
			t.Fatal("peer catalog publication changed the ordinary provider stamp")
		}
	}
	started := false
	if during {
		previous := loginState
		t.Cleanup(func() { loginState = previous })
		loginState = func() autostart.State {
			if !started {
				started = true
				publish()
				if nested := read(); !withdrawn(nested) {
					t.Fatalf("overlapping Settings response still shows withdrawn catalog: auto=%q vision=%t title=%t",
						nested.VisionAuto, offersModel(nested.VisionModels), offersModel(nested.TitleModels))
				}
			}
			return autostart.Off
		}
	} else {
		publish()
	}

	got := read()
	if during && !started {
		t.Fatal("Settings did not reach the concurrent publication")
	}
	if !withdrawn(got) {
		t.Fatalf("Settings mixed SDK catalog revisions: auto=%q vision=%t title=%t levels=%v effort=%q",
			got.VisionAuto, offersModel(got.VisionModels), offersModel(got.TitleModels), got.VisionEfforts, got.VisionEffortNow)
	}
	if manager.Running(module) {
		t.Fatal("reading Settings started the SDK worker")
	}
}

func TestSettingsVisionFollowsForeignSDKModuleConfig(t *testing.T) {
	const module, vendor, model = "fixture.settings-vision-config", "vendor", "peer-config-vision-mini"
	const peer = "settings-vision-config-peer"
	if slices.Contains(os.Args, peer) {
		updated, err := providerAuthFixtureManager(t).CompareAndSwapModuleConfig(t.Context(), module, "0",
			json.RawMessage(`{"marker":"updated"}`))
		if err != nil || updated.Version != "1" {
			t.Fatalf("peer module configuration CAS: version=%q, err=%v", updated.Version, err)
		}
		return
	}

	home := sandboxHome(t)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	t.Setenv("MAGPIE_PLUGIN_MARKET", "off")
	manager := providerAuthFixtureManager(t)
	manifest := authfixture.Manifest()
	manifest.ID = module
	manifest.Contract.Capabilities = []sdk.Capability{sdk.ModuleRPC, sdk.AccountAuth, sdk.OutboundExecutor}
	manifest.Providers[0].Models = []sdk.Model{{ID: model, Vision: true, Efforts: []string{"low", "high"}}}
	installProviderAuthFixture(t, manager, &manifest)
	if _, err := manager.Store().SaveAccount(extension.Account{
		Plugin: module, Provider: vendor, ID: "fixture-account", Auth: json.RawMessage(`{"token":"fixture"}`),
	}, 0); err != nil {
		t.Fatal(err)
	}
	cfg := settings.Load()
	cfg.VisionEffort = "high"
	if err := settings.Save(cfg); err != nil {
		t.Fatal(err)
	}
	provider.Changed()
	t.Cleanup(provider.Changed)

	handler := Handler(nil, nil)
	read := func() settingsJSON {
		t.Helper()
		reply := do(handler, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/settings", nil))
		var got settingsJSON
		if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &got) != nil {
			t.Fatalf("GET /api/settings: %d %s", reply.Code, reply.Body)
		}
		return got
	}
	full := provider.ExtensionProviderID(module, vendor) + "/" + model
	offers := func(models []modelRef) bool {
		return slices.ContainsFunc(models, func(item modelRef) bool { return item.ID == full })
	}
	check := func(phase string, state settingsJSON) {
		t.Helper()
		if state.VisionAuto != full || !offers(state.VisionModels) || !offers(state.TitleModels) ||
			!slices.Equal(state.VisionEfforts, []string{"low", "high"}) || state.VisionEffortNow != "high" {
			t.Fatalf("%s: Settings SDK config projection auto=%q vision=%t title=%t levels=%v effort=%q",
				phase, state.VisionAuto, offers(state.VisionModels), offers(state.TitleModels), state.VisionEfforts, state.VisionEffortNow)
		}
	}
	check("warm", read())
	check("still warm", read())

	previous := loginState
	t.Cleanup(func() { loginState = previous })
	published := false
	loginState = func() autostart.State {
		t.Helper()
		loginState = previous
		before, err := extension.AccountStamp()
		if err != nil {
			t.Fatal(err)
		}
		stamp := provider.StampNow()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		writer := proc.CommandContext(ctx, executable,
			"-test.run=^TestSettingsVisionFollowsForeignSDKModuleConfig$", "-test.count=1", "--", peer,
		)
		if output, err := writer.CombinedOutput(); err != nil {
			t.Fatalf("publish config from another process: %v\n%s", err, output)
		}
		after, err := extension.AccountStamp()
		if err != nil || after.Equal(before) || provider.StampNow() != stamp {
			t.Fatalf("peer CAS did not change only the unobserved SDK account source: %v", err)
		}
		published = true
		return autostart.Off
	}
	during := read()
	if !published || manager.Running(module) {
		t.Fatalf("expected only the SDK configuration writer, published=%t", published)
	}
	check("next request", read())
	check("overlapping config CAS", during)

	unrelated := filepath.Join(manager.Namespace(), "private", "unreadable-namespace")
	if err := os.WriteFile(unrelated, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extension.AccountStamp(); err == nil {
		t.Fatal("fixture left SDK metadata readable")
	}
	for range 2 {
		reply := do(handler, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/settings", nil))
		if reply.Code != http.StatusServiceUnavailable {
			t.Errorf("GET with unavailable SDK account metadata = %d, want 503", reply.Code)
		}
	}
}

func TestSettingsVisionFollowsForeignSDKEnablement(t *testing.T) {
	const module, vendor, model = "fixture.settings-vision-enablement", "vendor", "peer-enabled-vision-mini"
	const account, strategyID, strategyName = "fixture-account", "peer-order", "Peer order"
	home := sandboxHome(t)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	t.Setenv("MAGPIE_PLUGIN_MARKET", "off")
	manager := providerAuthFixtureManager(t)
	manifest := authfixture.Manifest()
	manifest.ID = module
	manifest.Contract.Version.Minor = 8
	manifest.Contract.Capabilities = []sdk.Capability{sdk.ModuleRPC, sdk.AccountAuth, sdk.OutboundExecutor}
	manifest.Providers[0].Models = []sdk.Model{{ID: model, Vision: true, Efforts: []string{"low", "high"}}}
	manifest.Providers[0].Checkin = &sdk.AccountCheckinDescriptor{Action: authfixture.SettingsCheckinAction}
	manifest.Actions = []sdk.ActionDescriptor{
		{ID: authfixture.SettingsOrderAction, InputSchema: json.RawMessage(`{"type":"object"}`), Effect: "read"},
		{ID: authfixture.SettingsCheckinAction, InputSchema: json.RawMessage(`{"type":"object"}`), Effect: "write"},
	}
	manifest.RoutingStrategies = []sdk.RoutingStrategyDescriptor{{
		ID: strategyID, Name: strategyName, Action: authfixture.SettingsOrderAction,
	}}
	installProviderAuthFixture(t, manager, &manifest)
	if _, err := manager.Store().SaveAccount(extension.Account{
		Plugin: module, Provider: vendor, ID: account, Auth: json.RawMessage(`{"token":"fixture"}`),
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := provider.Save(provider.Provider{
		ID: "fixture-settings", Name: "Settings fixture",
		Chat: "http://127.0.0.1:1/v1", Key: "fixture",
		Models: []string{"fixture-text"}, ListOff: true,
	}); err != nil {
		t.Fatal(err)
	}
	cfg := settings.Load()
	cfg.VisionEffort = "high"
	cfg.DisabledModels = []string{"fixture-settings/fixture-text"}
	if err := settings.Save(cfg); err != nil {
		t.Fatal(err)
	}
	provider.Changed()
	t.Cleanup(provider.Changed)

	previousServer := served.Swap(nil)
	t.Cleanup(func() { served.Store(previousServer) })
	handler := Handler(nil, nil)
	read := func(ctx context.Context) settingsJSON {
		t.Helper()
		reply := do(handler, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/settings", nil))
		var got settingsJSON
		if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &got) != nil {
			t.Fatalf("GET /api/settings: %d %s", reply.Code, reply.Body)
		}
		return got
	}
	providerID := provider.ExtensionProviderID(module, vendor)
	full := providerID + "/" + model
	wantRoute := routes.Option{ID: module + "/" + strategyID, Name: strategyName, Plugin: module}
	offers := func(models []modelRef) bool {
		return slices.ContainsFunc(models, func(item modelRef) bool { return item.ID == full })
	}
	check := func(phase string, got settingsJSON, enabled bool) {
		t.Helper()
		wantAuto, wantEffort := "", ""
		var wantLevels []string
		if enabled {
			wantAuto, wantLevels, wantEffort = full, []string{"low", "high"}, "high"
		}
		if phase == "overlapping publication" && !enabled && offers(got.VisionModels) && offers(got.TitleModels) &&
			(got.VisionAuto == full || got.VisionAuto == "") && len(got.VisionEfforts) == 0 && got.VisionEffortNow == "" {
			t.Fatal("overlapping SDK disable left the withdrawn model in both Settings model lists")
		}
		if got.VisionAuto != wantAuto || offers(got.VisionModels) != enabled || offers(got.TitleModels) != enabled ||
			!slices.Equal(got.VisionEfforts, wantLevels) || got.VisionEffortNow != wantEffort {
			t.Fatalf("%s (enabled=%t): Settings auto=%q vision=%t title=%t levels=%v effort=%q",
				phase, enabled, got.VisionAuto, offers(got.VisionModels), offers(got.TitleModels), got.VisionEfforts, got.VisionEffortNow)
		}
		routing := slices.Contains(got.RoutingOptions, wantRoute)
		compatibility := slices.Contains(got.JSRoutings, wantRoute)
		if routing != enabled || compatibility != enabled {
			t.Errorf("%s (enabled=%t): Settings routingOptions=%t jsRoutings=%t",
				phase, enabled, routing, compatibility)
		}
		pluginCheckin := slices.ContainsFunc(got.CheckinPlugins, func(row provider.PluginCheckin) bool {
			return row.ID == providerID
		})
		accountCheckin := slices.ContainsFunc(got.CheckinAccounts, func(row provider.CheckinAccount) bool {
			return row.By == "plugin:"+providerID && row.User == account
		})
		if pluginCheckin != enabled || accountCheckin != enabled {
			t.Errorf("%s (enabled=%t): Settings check-in plugin=%t account=%t",
				phase, enabled, pluginCheckin, accountCheckin)
		}
	}
	check("warm", read(t.Context()), true)
	check("still warm", read(t.Context()), true)

	filename := extension.CatalogPath()
	fileInfo := func() os.FileInfo {
		t.Helper()
		file, err := os.Open(filename)
		if err != nil {
			t.Fatal(err)
		}
		info, statErr := file.Stat()
		closeErr := file.Close()
		if statErr != nil || closeErr != nil {
			t.Fatalf("stat catalog: %v, close: %v", statErr, closeErr)
		}
		return info
	}
	peer := extension.NewCatalog(manager.Namespace())
	previous := loginState
	t.Cleanup(func() { loginState = previous })
	for _, enabled := range []bool{false, true} {
		published := false
		loginState = func() autostart.State {
			loginState = previous
			before := fileInfo()
			stamp := provider.StampNow()
			if err := peer.SetEnabled(t.Context(), module, enabled); err != nil {
				t.Fatal(err)
			}
			if !enabled {
				body, err := os.ReadFile(filename)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filename, append(body, '\n'), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(filename, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			after := fileInfo()
			if os.SameFile(before, after) || before.Size() != after.Size() ||
				!before.ModTime().Equal(after.ModTime()) || provider.StampNow() != stamp {
				t.Fatal("expected a peer catalog replacement with the same time-and-size stamp")
			}
			published = true
			return autostart.Off
		}
		during := read(t.Context())
		if !published || manager.Running(module) {
			t.Fatalf("expected the catalog writer without SDK worker activation, published=%t", published)
		}
		changed := fileInfo().ModTime().Add(-time.Hour)
		if err := os.Chtimes(filename, changed, changed); err != nil {
			t.Fatal(err)
		}
		check("next request", read(t.Context()), enabled)
		check("overlapping publication", during, enabled)
	}

	for _, enabled := range []bool{false, true} {
		published := false
		ctx := &settingsContextAtDisabledHits{
			Context: t.Context(),
			change: func() {
				if err := peer.SetEnabled(t.Context(), module, enabled); err != nil {
					t.Fatal(err)
				}
				published = true
			},
		}
		state := read(ctx)
		if !published || manager.Running(module) {
			t.Fatalf("expected publication of enabled=%t during disabled model projection without starting the SDK: published=%t", enabled, published)
		}
		check("overlapping disabled model projection", state, enabled)
		check("after disabled model projection", read(t.Context()), enabled)
	}
}

func TestSettingsImageVideoAndSearchFollowSDKDisableAndCancel(t *testing.T) {
	home := sandboxHome(t)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
	t.Setenv("MAGPIE_PLUGIN_MARKET", "off")
	t.Setenv("MAGPIE_ADDR", "")

	const module, vendor = "fixture.settings-media", "vendor"
	const imgModel, vidModel = "peer-fixture-canvas", "peer-fixture-movie"
	providerID := provider.ExtensionProviderID(module, vendor)
	imgRef := providerID + "/" + imgModel
	vidRef := providerID + "/" + vidModel

	manifest := sdk.Manifest{
		Schema: sdk.ManifestSchema, ID: module, Version: "1.0.0", Runtime: "exec", Entry: "worker",
		Contract: sdk.Contract{
			Version:      sdk.APIVersion{Major: 1, Minor: 3},
			Capabilities: []sdk.Capability{sdk.OutboundExecutor},
		},
		Providers: []sdk.ProviderDescriptor{{
			ID: vendor, Name: "Settings media fixture", Protocols: []protocolext.Protocol{protocolext.Chat},
			Operations: []sdk.ProviderOperation{sdk.OperationImageGenerate, sdk.OperationVideoCreate},
			Models: []sdk.Model{
				{ID: imgModel, Kind: "image", OutputModalities: []string{"image"}},
				{ID: vidModel, Kind: "video", OutputModalities: []string{"video"}},
			},
		}},
	}
	source := t.TempDir()
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, sdk.ManifestFile), rawManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, manifest.Entry), []byte("settings must not execute a worker"), 0o700); err != nil {
		t.Fatal(err)
	}

	manager := extension.Default()
	peer := extension.NewCatalog(manager.Namespace())
	if _, err := peer.Install(t.Context(), source, func(context.Context, extension.Installed) error { return nil }); err != nil {
		t.Fatal(err)
	}
	const searchProvider = "fixture-search"
	if err := provider.Save(provider.Provider{
		ID: searchProvider, Name: "Settings search fixture",
		Responses: "https://api.openai.com/v1", Key: "fixture",
		Models: []string{"gpt-5-mini"}, ListOff: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := settings.Save(settings.Settings{Currency: "usd", ImageGen: imgRef, VideoGen: vidRef}); err != nil {
		t.Fatal(err)
	}
	picksPath := filepath.Join(filepath.Dir(provider.Path()), "auto-picks.json")
	if err := os.WriteFile(picksPath, []byte(`{"seeded":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	provider.Changed()
	t.Cleanup(provider.Changed)

	previousServer := served.Swap(nil)
	t.Cleanup(func() { served.Store(previousServer) })
	previousLogin := loginState
	t.Cleanup(func() { loginState = previousLogin })

	handler := Handler(nil, nil)

	// 1. Canceled request must not settle auto-picks.json.
	reqCtx, cancel := context.WithCancel(t.Context())
	loginState = func() autostart.State {
		loginState = previousLogin
		cancel()
		return autostart.Off
	}
	cancelReply := do(handler, httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/api/settings", nil))
	if cancelReply.Body.Len() != 0 {
		t.Fatalf("canceled Settings wrote body %q", cancelReply.Body.String())
	}
	picksRaw, err := os.ReadFile(picksPath)
	if err != nil {
		t.Fatal(err)
	}
	var picks struct {
		Drawer string `json:"drawer"`
		Video  string `json:"video"`
		Search string `json:"searcher"`
	}
	if err := json.Unmarshal(picksRaw, &picks); err != nil {
		t.Fatal(err)
	}
	if picks.Drawer != "" || picks.Video != "" || picks.Search != "" {
		t.Fatalf("canceled Settings persisted holds: %+v", picks)
	}

	// 2. Peer disable overlapping Settings GET must recompute and never persist the withdrawn provider.
	loginState = func() autostart.State {
		loginState = previousLogin
		if err := peer.SetEnabled(t.Context(), module, false); err != nil {
			t.Fatal(err)
		}
		return autostart.Off
	}
	disabledReply := do(handler, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/settings", nil))
	var disabled settingsJSON
	if disabledReply.Code != http.StatusOK || json.Unmarshal(disabledReply.Body.Bytes(), &disabled) != nil {
		t.Fatalf("GET /api/settings (disable): %d %s", disabledReply.Code, disabledReply.Body)
	}
	if disabled.ImageGenAuto != "" || disabled.ImageGenMissing != imgRef || len(disabled.ImageGenModels) != 0 {
		t.Fatalf("disabled ImageGen stale: auto=%q missing=%q models=%v", disabled.ImageGenAuto, disabled.ImageGenMissing, disabled.ImageGenModels)
	}
	if disabled.VideoGenAuto != "" || disabled.VideoGenMissing != vidRef || len(disabled.VideoGenModels) != 0 {
		t.Fatalf("disabled VideoGen stale: auto=%q missing=%q models=%v", disabled.VideoGenAuto, disabled.VideoGenMissing, disabled.VideoGenModels)
	}
	picksRaw, err = os.ReadFile(picksPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(picksRaw, &picks); err != nil {
		t.Fatal(err)
	}
	if picks.Drawer != "" || picks.Video != "" {
		t.Fatalf("disabled Settings persisted withdrawn holds: %+v", picks)
	}

	// 3. Peer re-enable overlapping Settings GET must restore both projections and settle holds.
	loginState = func() autostart.State {
		loginState = previousLogin
		if err := peer.SetEnabled(t.Context(), module, true); err != nil {
			t.Fatal(err)
		}
		return autostart.Off
	}
	enabledReply := do(handler, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/settings", nil))
	var enabled settingsJSON
	if enabledReply.Code != http.StatusOK || json.Unmarshal(enabledReply.Body.Bytes(), &enabled) != nil {
		t.Fatalf("GET /api/settings (enable): %d %s", enabledReply.Code, enabledReply.Body)
	}
	if enabled.ImageGenAuto != imgRef || enabled.ImageGenMissing != "" || !slices.ContainsFunc(enabled.ImageGenModels, func(m modelRef) bool { return m.ID == imgRef }) {
		t.Fatalf("enabled ImageGen mismatch: auto=%q missing=%q models=%v", enabled.ImageGenAuto, enabled.ImageGenMissing, enabled.ImageGenModels)
	}
	if enabled.VideoGenAuto != vidRef || enabled.VideoGenMissing != "" || !slices.ContainsFunc(enabled.VideoGenModels, func(m modelRef) bool { return m.ID == vidRef }) {
		t.Fatalf("enabled VideoGen mismatch: auto=%q missing=%q models=%v", enabled.VideoGenAuto, enabled.VideoGenMissing, enabled.VideoGenModels)
	}
	picksRaw, err = os.ReadFile(picksPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(picksRaw, &picks); err != nil {
		t.Fatal(err)
	}
	if picks.Drawer != providerID || picks.Video != providerID || picks.Search != searchProvider {
		t.Fatalf("enabled Settings did not settle holds: %+v", picks)
	}
	search := slices.IndexFunc(enabled.Builtins, func(row builtinJSON) bool { return row.ID == "search" })
	if search < 0 || enabled.SearchProvider == "" || !slices.Equal(enabled.Builtins[search].Searches, []string{enabled.SearchProvider}) {
		t.Fatalf("built-in search differs from the accepted Settings searcher: %q, %+v", enabled.SearchProvider, enabled.Builtins)
	}
}
