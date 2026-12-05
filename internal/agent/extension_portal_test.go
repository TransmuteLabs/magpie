package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestExtensionPortalRequiresLegacyTeardownBeforeStockBinding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture checks POSIX shell ownership and permissions")
	}
	t.Setenv("MAGPIE_ADDR", "127.0.0.1:3425")
	legacy := launchAgentDescriptor()
	legacy.ID = "devin-native"
	legacy.Profile = &sdk.AgentProfile{Target: "devin"}
	legacy.Bin = "devin"
	host, home := launchAgentFixture(t, legacy)
	old, err := Find(legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Native.Connect(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "bin", "magpie")
	if err := os.Symlink("magpie-installed", link); err != nil {
		t.Fatal(err)
	}
	oldOwner := portalFixtureRecord(t, home, legacy.ID)
	if len(oldOwner.Shells) == 0 || old.Start().Err != nil {
		t.Fatal("fixture did not install a working legacy shell owner")
	}

	stock := legacy.Clone()
	stock.Launch = nil
	stock.ConfigFiles = []string{".local/share/devin/credentials.toml", ".local/share/devin/.magpie-cli-credentials.toml"}
	stock.Fields = []sdk.AgentField{{Key: "model", Label: "Model"}}
	stock.Portal = &sdk.AgentPortal{
		Service: "portal", Endpoint: "native", ConfigureAction: "portal.configure", KeyPrefix: "sk-magpie-fixture-",
	}
	credentialPath := filepath.Join(home, stock.ConfigFiles[0])
	if err := os.MkdirAll(filepath.Dir(credentialPath), 0o700); err != nil {
		t.Fatal(err)
	}
	const original = "original private profile"
	if err := os.WriteFile(credentialPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	installPortalFixtureReplacement(t, host, stock)

	inherited := Starter(legacy.ID)
	if inherited == nil || !extensionBindingSameDescriptor(inherited.extensionMetadata.descriptor, legacy) ||
		inherited.Start().Err == nil {
		t.Fatal("old ownership was displaced or an inherited launcher could start it")
	}
	if _, err := findAgentPortal(t.Context(), home, stock.ID); err == nil {
		t.Fatal("portal took ownership before explicit stock connect")
	}
	if err := inherited.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if prepared, err := PrepareExtensionStart(t.Context(), inherited); err == nil || prepared != nil {
		t.Fatal("stale legacy starter became a plain PATH launch after disconnect")
	}
	for _, shell := range oldOwner.Shells {
		raw, err := os.ReadFile(shell.Path)
		if err != nil || strings.Contains(string(raw), legacy.ID+" run") || !strings.Contains(string(raw), "# personal") {
			t.Fatalf("legacy shell file not restored: %s, %v", shell.Path, err)
		}
	}

	if target, err := os.Readlink(link); err != nil || target != "magpie-installed" {
		t.Fatal("restoring agent shell functions changed the separate Magpie command symlink", err)
	}
	assertLegacyRunRefused := func() {
		t.Helper()
		direct := Starter(stock.ID)
		if direct == nil {
			t.Fatal("inherited command has no explicit refusal")
		}
		prepared, err := PrepareExtensionStart(t.Context(), direct)
		if err != nil || prepared != nil {
			t.Fatal("inherited command produced an SDK launch", err)
		}
		start := direct.Start()
		if start.Err == nil || start.Active || start.Path != "" ||
			!strings.Contains(start.Err.Error(), "unfunction devin") {
			t.Fatal("inherited command was not refused with shell cleanup guidance")
		}
	}
	direct := Starter(stock.ID)
	assertLegacyRunRefused()
	if err := provider.Save(provider.Provider{ID: "portal-test", Name: "Portal test", Chat: "http://127.0.0.1:1/v1", Key: "fixture", Models: []string{"m"}}); err != nil {
		t.Fatal(err)
	}
	if err := provider.SaveGroup(provider.Group{ID: "fixture", Name: "Fixture", Members: []string{"portal-test/m"}}); err != nil {
		t.Fatal(err)
	}
	if err := direct.Pick("model", "magpie/group/fixture"); err != nil {
		t.Fatal("first model pick could not connect stock CLI", err)
	}
	connected := portalFixtureRecord(t, home, stock.ID)
	if connected.Revision <= oldOwner.Revision || connected.Phase != "owned" ||
		!validAgentPortalKey(stock.Portal.KeyPrefix, connected.PortalKey) || len(connected.Shells) != 0 ||
		connected.Values["model"] != "group/fixture" {
		t.Fatal("stock connect lost its checked binding or recreated shell ownership")
	}
	owner := newExtensionController(home, host, ExtensionAgent{Plugin: connected.Plugin, Agent: stock}, nil)
	backend, err := access.AgentKey(owner.managedProfileOwner())
	if err != nil || backend == connected.PortalKey {
		t.Fatal("portal did not receive separate backend authority", err)
	}
	if connected.PortalBackendDigest != portalBackendDigest(backend) {
		t.Fatal("first connect did not publish backend authority")
	}
	assertLegacyRunRefused()
	handler := gateway.New().Handler()
	endpoint, err := gateway.AgentPortalEndpoint(gateway.URL(), stock.ID)
	if err != nil {
		t.Fatal(err)
	}
	requestPortal := func(key string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, endpoint+"/exa.Service/Method", strings.NewReader("native request"))
		// An actual HTTP server receives an origin-form URL from the CLI.
		request.URL.Scheme, request.URL.Host, request.RemoteAddr = "", "", "127.0.0.1:4100"
		request.RequestURI = request.URL.RequestURI()
		request.Header.Set("Authorization", "Bearer "+key)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	concurrentPortal := func(key, model string) {
		t.Helper()
		const requests = 8
		start := make(chan struct{})
		replies := make(chan *httptest.ResponseRecorder, requests)
		for range requests {
			go func() {
				<-start
				replies <- requestPortal(key)
			}()
		}
		close(start)
		for range requests {
			reply := <-replies
			if reply.Code != http.StatusOK || reply.Body.String() != model ||
				reply.Header().Get(sdk.HeaderComponentInstance) != "" {
				t.Errorf("concurrent portal admission: %d %q", reply.Code, reply.Body.String())
			}
		}
	}
	concurrentPortal(connected.PortalKey, "group/fixture")
	if reply := requestPortal(backend); reply.Code != http.StatusUnauthorized {
		t.Fatalf("backend credential crossed the native client boundary: %d", reply.Code)
	}
	if reply := requestPortal(connected.PortalKey); reply.Code != http.StatusOK || reply.Body.String() != "group/fixture" ||
		reply.Header().Get(sdk.HeaderComponentInstance) != "" {
		t.Fatalf("owned portal did not relay native input through the verified component: %d %q", reply.Code, reply.Body.String())
	}
	if err := direct.Sync(); err != nil {
		t.Fatal(err)
	}
	synced := portalFixtureRecord(t, home, stock.ID)
	if synced.PortalKey != connected.PortalKey || synced.Revision != connected.Revision {
		t.Fatal("unchanged sync rotated portal authority")
	}
	if err := direct.Native.Apply("model", "group/other"); err != nil {
		t.Fatal(err)
	}
	selected := portalFixtureRecord(t, home, stock.ID)
	if selected.Values["model"] != "group/other" || selected.PortalKey != connected.PortalKey || selected.Revision <= synced.Revision {
		t.Fatal("binding model update dropped group identity or rotated the portal key")
	}
	if reply := requestPortal(selected.PortalKey); reply.Code != http.StatusOK || reply.Body.String() != "group/other" {
		t.Fatalf("portal did not apply the current binding revision: %d %q", reply.Code, reply.Body.String())
	}
	rotatedKey, err := access.Update("rotate-key", access.Change{Key: "agent-" + owner.managedProfileOwner()})
	if err != nil || rotatedKey == backend {
		t.Fatal("could not rotate through access API", err)
	}
	concurrentPortal(selected.PortalKey, "group/other")
	if err := owner.advancePortalBackend(t.Context(), selected); err != nil {
		t.Fatal("a second refresher that observed the old revision did not converge", err)
	}
	rotated := portalFixtureRecord(t, home, stock.ID)
	if rotated.Revision != selected.Revision+1 || rotated.PortalKey != selected.PortalKey ||
		rotated.PortalBackendDigest != portalBackendDigest(rotatedKey) {
		t.Fatal("backend rotation failed to advance only the backend authority")
	}
	assertRestored := func() {
		t.Helper()
		raw, err := os.ReadFile(credentialPath)
		if err != nil || string(raw) != original {
			t.Fatal("disconnect failed to restore original credential file", err)
		}
		if _, err := os.Stat(filepath.Join(home, stock.ConfigFiles[1])); !os.IsNotExist(err) {
			t.Fatal("prior missing file was not restored", err)
		}
		if _, err := access.AgentKey(owner.managedProfileOwner()); err == nil {
			t.Fatal("disconnect did not revoke the backend key")
		}
		assertLegacyRunRefused()
	}
	if err := direct.Disconnect(); err != nil {
		t.Fatal(err)
	}
	assertRestored()
	disconnected := portalFixtureRecord(t, home, stock.ID)
	if reply := requestPortal(connected.PortalKey); reply.Code != http.StatusServiceUnavailable {
		t.Fatalf("disconnected portal admitted its former front credential: %d", reply.Code)
	}
	if disconnected.Phase != "disconnected" || disconnected.PortalKey != "" || len(disconnected.Applied) != len(stock.ConfigFiles) {
		t.Fatal("disconnect did not retain inactive file history")
	}

	if err := direct.Pick("model", "magpie/group/fixture"); err != nil {
		t.Fatal("model pick could not reconnect the disconnected stock CLI", err)
	}
	reconnected := portalFixtureRecord(t, home, stock.ID)
	if reconnected.Phase != "owned" || reconnected.Revision <= disconnected.Revision ||
		reconnected.Values["model"] != "group/fixture" || reconnected.PortalKey == connected.PortalKey ||
		!validAgentPortalKey(stock.Portal.KeyPrefix, reconnected.PortalKey) {
		t.Fatal("reconnect did not publish a new checked portal binding")
	}
	for _, path := range stock.ConfigFiles {
		raw, err := os.ReadFile(filepath.Join(home, path))
		if err != nil || !strings.Contains(string(raw), reconnected.PortalKey) || !strings.Contains(string(raw), endpoint) {
			t.Fatalf("reconnect did not write current portal credentials to %s: %v", path, err)
		}
	}
	if reply := requestPortal(connected.PortalKey); reply.Code != http.StatusUnauthorized {
		t.Fatalf("reconnected portal admitted the former credential: %d", reply.Code)
	}
	if reply := requestPortal(reconnected.PortalKey); reply.Code != http.StatusOK || reply.Body.String() != "group/fixture" {
		t.Fatalf("reconnected portal did not serve the selected group: %d %q", reply.Code, reply.Body.String())
	}
	if err := direct.Disconnect(); err != nil {
		t.Fatal("disconnect after reconnect:", err)
	}
	assertRestored()
	if final := portalFixtureRecord(t, home, stock.ID); final.Phase != "disconnected" || final.PortalKey != "" || final.Revision <= reconnected.Revision {
		t.Fatal("repeat disconnect retained active portal ownership")
	}
}

func portalFixtureRecord(t *testing.T, home, id string) extensionBindingRecord {
	t.Helper()
	ledger, err := extensionBindingRead()
	if err != nil {
		t.Fatal(err)
	}
	return ledger.Records[extensionBindingKey(home, "fixture.agent", id)]
}

func installPortalFixtureReplacement(t *testing.T, host *extension.Manager, stock sdk.AgentDescriptor) {
	t.Helper()
	entries, err := host.List()
	if err != nil || len(entries) != 1 {
		t.Fatal(err)
	}
	source := t.TempDir()
	installed := filepath.Join(filepath.Dir(extensionBindingPath()), "extensions", filepath.FromSlash(entries[0].Directory))
	if err := os.CopyFS(source, os.DirFS(installed)); err != nil {
		t.Fatal(err)
	}
	manifest := entries[0].Manifest.Clone()
	manifest.Version, manifest.Agents = "2.0.0", []sdk.AgentDescriptor{stock}
	manifest.Contract.Version.Minor = sdk.AgentPortalAPIMinor
	manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.ModuleRPC)
	manifest.Services = []sdk.ServiceDescriptor{{
		ID: "portal", Runtime: "exec", Entry: manifest.Entry, Args: []string{"--portal-service"}, Start: "lazy", Contract: sdk.ServiceContract{ID: "portal", Version: 1},
		Methods: []string{"portal.configure"}, Ready: sdk.ServiceReady{HTTPEndpoints: []string{"native"}},
	}}
	manifest.Actions = []sdk.ActionDescriptor{{
		ID: "portal.configure", Component: "portal", Effect: "read", InputSchema: json.RawMessage(`{"type":"object"}`),
	}}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, sdk.ManifestFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Install(t.Context(), source); err != nil {
		t.Fatal(err)
	}
}
