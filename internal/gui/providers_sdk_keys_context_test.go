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

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/extension/testdata/authfixture"
	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type providersCtxMarkerKey struct{}

type recordingExtensionOptionHost struct {
	base  extensionOptionHost
	mu    sync.Mutex
	calls []context.Context
}

func (h *recordingExtensionOptionHost) ProviderOptions(ctx context.Context, module, providerID string) (*extension.ProviderOptionsSnapshot, error) {
	h.mu.Lock()
	h.calls = append(h.calls, ctx)
	h.mu.Unlock()
	return h.base.ProviderOptions(ctx, module, providerID)
}

func (h *recordingExtensionOptionHost) CompareAndSwapProviderOptions(ctx context.Context, module, providerID, revision, expected string, values map[string]bool, confirmed []string) (sdk.ConfigSnapshot, error) {
	return h.base.CompareAndSwapProviderOptions(ctx, module, providerID, revision, expected, values, confirmed)
}

func (h *recordingExtensionOptionHost) snapshot() []context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

func (h *recordingExtensionOptionHost) reset() {
	h.mu.Lock()
	h.calls = nil
	h.mu.Unlock()
}

func setupOwnedDevinAndCommunityFixture(t *testing.T) (*extension.Manager, sdk.Manifest, *recordingExtensionOptionHost) {
	t.Helper()
	sandboxHome(t)
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	t.Cleanup(func() {
		plugin.UseCached(nil)
		provider.Changed()
	})

	manager := extension.Default()
	manifest := authfixture.Manifest()
	if runtime.GOOS == "windows" {
		manifest.Entry += ".exe"
	}
	manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.OutboundExecutor)
	manifest.Providers[0].ID = "devin"
	manifest.Providers[0].Name = "Devin"
	manifest.Providers[0].Models = []sdk.Model{{ID: "swe-1", Name: "SWE-1"}}
	manifest.AuthBindings[0].Provider = "devin"

	source := t.TempDir()
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		sdk.ManifestFile: body,
		manifest.Entry:   []byte("discovery must not execute this file"),
		"package.json":   []byte(`{"name":"devin-sdk-fixture","magpie":{"page":{"title":"Devin SDK","file":"index.html"}}}`),
		"index.html":     []byte(`<!doctype html>`),
	} {
		if err := os.WriteFile(filepath.Join(source, name), data, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := extension.NewCatalog(manager.Namespace()).Install(t.Context(), source, func(context.Context, extension.Installed) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := extension.NewStore(manager.Namespace()).SaveAccount(extension.Account{
		Plugin:   manifest.ID,
		Provider: "devin",
		ID:       "alice",
		Name:     "alice@example.com",
		Auth:     json.RawMessage(`{"key":"sdk-key"}`),
	}, 0); err != nil {
		t.Fatal(err)
	}
	writeGUISubscriptionOwner(t, manager.Namespace(), manifest.ID, "devin", "devin", "rev-devin-active-1", true, false)

	if err := os.MkdirAll(filepath.Dir(plugin.ListPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plugin.ListPath(), []byte(`{"plugins":[{"spec":"@magpie-community/opencode-devin-auth"},{"spec":"api-only-fixture"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(plugin.AuthPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plugin.AuthPath(), []byte(`{"devin":{"type":"api","key":"community-key"},"api-only-fixture#0":{"type":"api","key":"fixture-api-credential"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin.UseCached([]plugin.Provider{
		{ID: "devin", Name: "Devin", Spec: "@magpie-community/opencode-devin-auth", Methods: []plugin.Method{{Type: "api"}}},
		{ID: "api-only-fixture", Name: "API Fixture", Spec: "api-only-fixture", Methods: []plugin.Method{{Type: "api"}}},
	})
	provider.Changed()

	previous := extensionProviderOptions
	spy := &recordingExtensionOptionHost{base: previous()}
	extensionProviderOptions = func() extensionOptionHost { return spy }
	t.Cleanup(func() { extensionProviderOptions = previous })

	return manager, manifest, spy
}

func TestProvidersStateContextPropagationAndSDKKeysBoundary(t *testing.T) {
	manager, manifest, spy := setupOwnedDevinAndCommunityFixture(t)

	mux := http.NewServeMux()
	providerRoutes(mux, nil)

	liveCtx := context.WithValue(t.Context(), providersCtxMarkerKey{}, "live-request-context")
	req := httptest.NewRequest(http.MethodGet, "/api/providers", nil).WithContext(liveCtx)
	resp := do(mux, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /api/providers status = %d, want 200", resp.Code)
	}

	calls := spy.snapshot()
	if len(calls) != 1 {
		t.Fatalf("ProviderOptions calls = %d, want 1", len(calls))
	}
	if got := calls[0].Value(providersCtxMarkerKey{}); got != "live-request-context" {
		t.Fatalf("ProviderOptions received ctx marker = %v, want live-request-context", got)
	}

	var payload struct {
		Providers             []map[string]any `json:"providers"`
		Plugins               []map[string]any `json:"plugins"`
		SDKOwnedSubscriptions []string         `json:"sdkOwnedSubscriptions"`
		SDKSubscriptions      []map[string]any `json:"sdkSubscriptions"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("GET /api/providers invalid JSON: %v", err)
	}

	foundProviderDevin := false
	for _, row := range payload.Providers {
		if row["id"] == "devin" {
			foundProviderDevin = true
			break
		}
	}
	if !foundProviderDevin {
		t.Fatalf("SDK-owned devin missing from providers: %+v", payload.Providers)
	}

	if !slices.Contains(payload.SDKOwnedSubscriptions, "devin") {
		t.Fatalf("sdkOwnedSubscriptions = %v, want devin", payload.SDKOwnedSubscriptions)
	}

	foundFixturePlugin := false
	for _, row := range payload.Plugins {
		if row["pid"] == "devin" {
			t.Fatalf("SDK-owned devin leaked into plugins: %+v", row)
		}
		if row["pid"] == "api-only-fixture" {
			foundFixturePlugin = true
			if keys, ok := row["keys"].(bool); !ok || !keys {
				t.Fatalf("api-only-fixture keys = %v (present=%v), want true", row["keys"], ok)
			}
		}
	}
	if !foundFixturePlugin {
		t.Fatalf("api-only-fixture missing from plugins: %+v", payload.Plugins)
	}

	foundSDKDevin := false
	for _, row := range payload.SDKSubscriptions {
		if row["id"] == "devin" {
			foundSDKDevin = true
			if _, hasKeys := row["keys"]; hasKeys {
				t.Fatalf("untyped SDK subscription devin must not advertise keys: %+v", row)
			}
		}
	}
	if !foundSDKDevin {
		t.Fatalf("SDK-owned devin missing from sdkSubscriptions: %+v", payload.SDKSubscriptions)
	}

	spy.reset()
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	canceledReq := httptest.NewRequest(http.MethodGet, "/api/providers", nil).WithContext(canceledCtx)
	canceledResp := do(mux, canceledReq)
	if canceledResp.Body.Len() != 0 {
		t.Fatalf("canceled GET /api/providers wrote %d bytes, want 0", canceledResp.Body.Len())
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("canceled GET /api/providers invoked ProviderOptions %d times, want 0", got)
	}

	if _, ownerRev, visible := provider.ExtensionPublicProviderContext(canceledCtx, manifest.ID, "devin"); visible || ownerRev != "" {
		t.Fatalf("canceled ExtensionPublicProviderContext = (%q, %v), want empty/false", ownerRev, visible)
	}
	if got := pluginSubsContext(canceledCtx); len(got) != 0 {
		t.Fatalf("canceled pluginSubsContext returned %d rows, want 0", len(got))
	}
	if got := extensionSubscriptionsContext(canceledCtx); len(got) != 0 {
		t.Fatalf("canceled extensionSubscriptionsContext returned %d rows, want 0", len(got))
	}
	if got := sdkProviderIconContext(canceledCtx, manifest.ID); got != "generic" {
		t.Fatalf("canceled sdkProviderIconContext = %q, want generic", got)
	}
	if got := provider.HiddenContext(canceledCtx); len(got) != 0 {
		t.Fatalf("canceled HiddenContext returned %d rows, want 0", len(got))
	}
	if groups, count := provider.CatalogGroupsContext(canceledCtx); len(groups) != 0 || count != 0 {
		t.Fatalf("canceled CatalogGroupsContext = (%d, %d), want (0, 0)", len(groups), count)
	}
	if got := provider.GroupKeptContext(canceledCtx); len(got) != 0 {
		t.Fatalf("canceled GroupKeptContext returned %d entries, want 0", len(got))
	}
	if manager.Running(manifest.ID) {
		t.Fatal("/api/providers started the SDK worker")
	}
}

func TestProviderInfoWithLoginsContextPropagatesRequestContext(t *testing.T) {
	manager, manifest, spy := setupOwnedDevinAndCommunityFixture(t)

	liveCtx := context.WithValue(t.Context(), providersCtxMarkerKey{}, "direct-provider-info")
	devin, err := provider.FindContext(liveCtx, "devin")
	if err != nil {
		t.Fatalf("provider.FindContext(devin) error = %v", err)
	}

	emptyLogins := func(string) []provider.Login { return nil }
	providerInfoWithLoginsContext(liveCtx, *devin, provider.Listing{}, nil, nil, emptyLogins)

	calls := spy.snapshot()
	if len(calls) != 1 {
		t.Fatalf("live providerInfoWithLoginsContext ProviderOptions calls = %d, want 1", len(calls))
	}
	if got := calls[0].Value(providersCtxMarkerKey{}); got != "direct-provider-info" {
		t.Fatalf("live providerInfoWithLoginsContext ctx marker = %v, want direct-provider-info", got)
	}

	spy.reset()
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	providerInfoWithLoginsContext(canceledCtx, *devin, provider.Listing{}, nil, nil, emptyLogins)
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("canceled providerInfoWithLoginsContext ProviderOptions calls = %d, want 0", got)
	}
	if manager.Running(manifest.ID) {
		t.Fatal("providerInfoWithLoginsContext started the SDK worker")
	}
}
