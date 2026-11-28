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
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/extension/testdata/authfixture"
	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func writeGUISubscriptionOwner(t *testing.T, namespace, module, providerID, publicID, revision string, active, pending bool) {
	t.Helper()
	path := filepath.Join(namespace, "private", ".saved-signins", "subscription-owners.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	row := struct {
		extension.SubscriptionOwner
		GrantRevision string            `json:"grantRevision"`
		Digests       map[string]string `json:"digests"`
		Tickets       []string          `json:"tickets"`
	}{
		SubscriptionOwner: extension.SubscriptionOwner{
			Module:   module,
			Provider: providerID,
			PublicID: publicID,
			Revision: revision,
			Active:   active,
			Pending:  pending,
			Accounts: []extension.SubscriptionAccount{{Key: "devin", ID: "alice", User: "alice@example.com", LoginID: "login-a"}},
		},
		GrantRevision: strings.Repeat("a", 64),
		Digests:       map[string]string{"devin": strings.Repeat("b", 64)},
		Tickets:       []string{"ticket-a"},
	}
	raw, err := json.Marshal([]any{row})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func seedLegacyDevinAccount(t *testing.T, home string) {
	t.Helper()
	devinHome := filepath.Join(home, "legacy-devin")
	credPath := filepath.Join(devinHome, "devin", "credentials.toml")
	if err := os.MkdirAll(filepath.Dir(credPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credPath, []byte("windsurf_api_key = \"legacy-key\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loginsPath := filepath.Join(filepath.Dir(provider.Path()), "logins.json")
	if err := os.MkdirAll(filepath.Dir(loginsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([]map[string]any{{
		"agent": "devin",
		"user":  "legacy@example.com",
		"home":  devinHome,
		"on":    true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loginsPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readPluginsStateHTTP(t *testing.T, handler http.Handler) pluginsJSON {
	t.Helper()
	resp := do(handler, httptest.NewRequest(http.MethodGet, "/api/plugins", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("/api/plugins returned %d: %s", resp.Code, resp.Body.String())
	}
	var state pluginsJSON
	if err := json.Unmarshal(resp.Body.Bytes(), &state); err != nil {
		t.Fatalf("/api/plugins returned invalid json: %v", err)
	}
	return state
}

func TestSDKAdoptedRetiredSubscriptionGUIAndMoveEndpoints(t *testing.T) {
	home := sandboxHome(t)
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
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
	seedLegacyDevinAccount(t, home)
	if err := os.MkdirAll(filepath.Dir(plugin.AuthPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plugin.AuthPath(), []byte(`{"devin":{"type":"api","key":"community-key"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	oldMove, oldAdopt := moveProvider, adoptProvider
	t.Cleanup(func() { moveProvider, adoptProvider = oldMove, oldAdopt })
	var moveCalls, adoptCalls int
	moveProvider = func(context.Context, string) error { moveCalls++; return nil }
	adoptProvider = func(context.Context, string) error { adoptCalls++; return nil }

	mux := http.NewServeMux()
	providerRoutes(mux, nil)

	// Active SDK ownership: SDK provider row must not carry Community move metadata,
	// /api/plugins must omit devin from Movable, and move/adopt endpoints must fail closed
	// before mutating saved model picks.
	writeGUISubscriptionOwner(t, manager.Namespace(), manifest.ID, "devin", "devin", "rev-devin-active-1", true, false)
	provider.Changed()
	if err := provider.SetModels("devin", []string{"swe-1"}); err != nil {
		t.Fatal(err)
	}

	provState := readProviderSignInState(t, mux)
	var devinRow *providerSignInRow
	for i := range provState.Providers {
		if provState.Providers[i].ID == "devin" {
			devinRow = &provState.Providers[i]
			break
		}
	}
	if devinRow == nil {
		t.Fatal("active SDK devin provider row missing from /api/providers")
	}
	if devinRow.Move != nil {
		t.Fatalf("active SDK devin row still labeled with Community move: %+v", devinRow.Move)
	}
	if !slices.Contains(provState.SDKOwnedSubscriptions, "devin") {
		t.Fatalf("SDKOwnedSubscriptions missing devin: %+v", provState.SDKOwnedSubscriptions)
	}
	if slices.ContainsFunc(provState.Unmoved, func(c provider.MoveCandidate) bool { return c.ID == "devin" }) {
		t.Fatalf("Unmoved still contains SDK-owned devin: %+v", provState.Unmoved)
	}
	plugState := readPluginsStateHTTP(t, mux)
	if slices.ContainsFunc(plugState.Movable, func(c provider.MoveCandidate) bool { return c.ID == "devin" }) {
		t.Fatalf("/api/plugins Movable still contains SDK-owned devin: %+v", plugState.Movable)
	}

	wMove := do(mux, httptest.NewRequest(http.MethodPost, "/api/provider/move", strings.NewReader(`{"id":"devin","models":["other"]}`)))
	wAdopt := do(mux, httptest.NewRequest(http.MethodPost, "/api/provider/adopt", strings.NewReader(`{"id":"devin"}`)))
	if wMove.Code != http.StatusBadRequest || wAdopt.Code != http.StatusBadRequest {
		t.Fatalf("active SDK move/adopt status = %d/%d, want 400/400", wMove.Code, wAdopt.Code)
	}
	if moveCalls != 0 || adoptCalls != 0 {
		t.Fatalf("active SDK invoked legacy move=%d adopt=%d", moveCalls, adoptCalls)
	}
	if p, err := provider.Find("devin"); err != nil || !slices.Equal(p.Models, []string{"swe-1"}) {
		t.Fatalf("active SDK move mutated picks: err=%v models=%v", err, p.Models)
	}

	// Pending transfer: /api/plugins omits devin from Movable and endpoints stay blocked
	// while non-extension row retains its Community move metadata.
	writeGUISubscriptionOwner(t, manager.Namespace(), manifest.ID, "devin", "devin", "rev-devin-pending-22", false, true)
	provider.Changed()
	plugState = readPluginsStateHTTP(t, mux)
	if slices.ContainsFunc(plugState.Movable, func(c provider.MoveCandidate) bool { return c.ID == "devin" }) {
		t.Fatalf("/api/plugins Movable exposed devin during pending transfer: %+v", plugState.Movable)
	}
	wMove = do(mux, httptest.NewRequest(http.MethodPost, "/api/provider/move", strings.NewReader(`{"id":"devin","models":["other"]}`)))
	wAdopt = do(mux, httptest.NewRequest(http.MethodPost, "/api/provider/adopt", strings.NewReader(`{"id":"devin"}`)))
	if wMove.Code != http.StatusBadRequest || wAdopt.Code != http.StatusBadRequest || moveCalls != 0 || adoptCalls != 0 {
		t.Fatalf("pending move/adopt = %d/%d calls=%d/%d", wMove.Code, wAdopt.Code, moveCalls, adoptCalls)
	}
	legacyInfo := providerInfoWithLogins(provider.Provider{ID: "devin", Name: "Devin"}, provider.Listing{}, nil, nil, provider.Logins)
	if legacyInfo.Move == nil || legacyInfo.Move.State != provider.MovePlugin {
		t.Fatalf("pending non-extension devin lost Community move metadata: %+v", legacyInfo.Move)
	}

	// Rolled back (Active: false, Pending: false): restores MoveCandidates and /api/plugins Movable,
	// preserves in-flight exclusive lock refusal on POST /api/provider/move, and allows move/adopt after unlock.
	writeGUISubscriptionOwner(t, manager.Namespace(), manifest.ID, "devin", "devin", "rev-devin-rolledback-333", false, false)
	provider.Changed()
	plugState = readPluginsStateHTTP(t, mux)
	if !slices.ContainsFunc(plugState.Movable, func(c provider.MoveCandidate) bool { return c.ID == "devin" }) {
		t.Fatalf("/api/plugins Movable did not restore devin after rollback: %+v", plugState.Movable)
	}
	// Canceled context fails closed in pluginsState.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledPlugins := pluginsState(canceledCtx, nil)
	if slices.ContainsFunc(canceledPlugins.Movable, func(c provider.MoveCandidate) bool { return c.ID == "devin" }) {
		t.Fatalf("pluginsState with canceled ctx exposed devin: %+v", canceledPlugins.Movable)
	}
	if err := plugin.WithSavedAuths(t.Context(), "devin", func(map[string]extension.SavedSignInRecord) error {
		wBusy := do(mux, httptest.NewRequest(http.MethodPost, "/api/provider/move", strings.NewReader(`{"id":"devin","models":["other"]}`)))
		if wBusy.Code != http.StatusBadRequest || !strings.Contains(wBusy.Body.String(), "busy") || moveCalls != 0 {
			t.Fatalf("in-flight lock move = %d %s calls=%d", wBusy.Code, wBusy.Body.String(), moveCalls)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wMove = do(mux, httptest.NewRequest(http.MethodPost, "/api/provider/move", strings.NewReader(`{"id":"devin"}`)))
	wAdopt = do(mux, httptest.NewRequest(http.MethodPost, "/api/provider/adopt", strings.NewReader(`{"id":"devin"}`)))
	if wMove.Code != http.StatusOK || wAdopt.Code != http.StatusOK || moveCalls != 1 || adoptCalls != 1 {
		t.Fatalf("post-rollback move/adopt = %d/%d calls=%d/%d", wMove.Code, wAdopt.Code, moveCalls, adoptCalls)
	}
}
