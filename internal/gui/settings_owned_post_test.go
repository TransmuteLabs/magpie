package gui

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/autostart"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

func setupOwnedSettingsPost(t *testing.T) (http.Handler, string, *int) {
	t.Helper()
	home := sandboxHome(t)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
	t.Setenv("MAGPIE_PLUGIN_MARKET", "off")
	t.Setenv("MAGPIE_ADDR", "")

	if err := provider.Save(provider.Provider{
		ID:        "fixture-search",
		Name:      "Settings search fixture",
		Responses: "https://api.openai.com/v1",
		Key:       "fixture",
		Models:    []string{"gpt-5-mini"},
		ListOff:   true,
	}); err != nil {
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
	loginCalls := 0
	loginState = func() autostart.State {
		loginCalls++
		return autostart.Off
	}
	t.Cleanup(func() { loginState = previousLogin })
	previousTrayUsage := onTrayUsage
	onTrayUsage = nil
	t.Cleanup(func() { onTrayUsage = previousTrayUsage })

	return Handler(nil, nil), picksPath, &loginCalls
}

func assertNoFullSettingsProjection(t *testing.T, where string, loginCalls *int, picksPath string) {
	t.Helper()
	if *loginCalls != 0 {
		t.Fatalf("%s invoked loginState %d times via full settings projection", where, *loginCalls)
	}
	picksRaw, err := os.ReadFile(picksPath)
	if err != nil {
		t.Fatal(err)
	}
	var picks struct {
		Search string `json:"searcher"`
	}
	if err := json.Unmarshal(picksRaw, &picks); err != nil {
		t.Fatal(err)
	}
	if picks.Search != "" {
		t.Fatalf("%s settled auto-picks via full settings projection: %+v", where, picks)
	}
}

func assertExactOwnedJSON(t *testing.T, where string, rec *httptest.ResponseRecorder, wantJSON string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d body %q", where, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s: content-type %q, want application/json", where, ct)
	}
	var got, want map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%s: decode body %q: %v", where, rec.Body.String(), err)
	}
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatalf("%s: decode expected %q: %v", where, wantJSON, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: json = %s, want %s", where, strings.TrimSpace(rec.Body.String()), wantJSON)
	}
}

func TestOwnedSettingsPostsSkipFullProjection(t *testing.T) {
	cases := []struct {
		name           string
		path           string
		populatedBody  string
		populatedWant  string
		emptyBody      string
		authorityBody  string
		authorityWant  string
		canceledBody   string
		checkPopulated func(settings.Settings) bool
		checkEmpty     func(settings.Settings) bool
		checkAuthority func(settings.Settings) bool
		checkCanceled  func(settings.Settings) bool
	}{
		{
			name:          "agents_arrange",
			path:          "/api/agents/arrange",
			populatedBody: `{"order":[" codex ","codex","claude"],"hidden":[" pi","pi"],"shown":[" zed",""]}`,
			populatedWant: `{"agentOrder":["codex","claude"],"agentsHidden":["pi"],"agentsShown":["zed"]}`,
			emptyBody:     `{"order":[],"hidden":[],"shown":[]}`,
			authorityBody: `{"order":["claude"],"hidden":[],"shown":[]}`,
			authorityWant: `{"agentOrder":["claude"]}`,
			canceledBody:  `{"order":["pi"],"hidden":["zed"],"shown":[]}`,
			checkPopulated: func(s settings.Settings) bool {
				return slices.Equal(s.AgentOrder, []string{"codex", "claude"}) &&
					slices.Equal(s.AgentsHidden, []string{"pi"}) &&
					slices.Equal(s.AgentsShown, []string{"zed"})
			},
			checkEmpty: func(s settings.Settings) bool {
				return len(s.AgentOrder) == 0 && len(s.AgentsHidden) == 0 && len(s.AgentsShown) == 0
			},
			checkAuthority: func(s settings.Settings) bool {
				return slices.Equal(s.AgentOrder, []string{"claude"}) && len(s.AgentsHidden) == 0 && len(s.AgentsShown) == 0
			},
			checkCanceled: func(s settings.Settings) bool {
				return slices.Equal(s.AgentOrder, []string{"pi"}) &&
					slices.Equal(s.AgentsHidden, []string{"zed"}) &&
					len(s.AgentsShown) == 0
			},
		},
		{
			name:          "agents_here",
			path:          "/api/agents/here",
			populatedBody: `{"agent":" codex ","on":true}`,
			populatedWant: `{"agentsHere":["codex"]}`,
			emptyBody:     `{"agent":"codex","on":false}`,
			authorityBody: `{"agent":"claude","on":true}`,
			authorityWant: `{"agentsHere":["claude"]}`,
			canceledBody:  `{"agent":"pi","on":true}`,
			checkPopulated: func(s settings.Settings) bool {
				return slices.Equal(s.AgentsHere, []string{"codex"})
			},
			checkEmpty: func(s settings.Settings) bool {
				return len(s.AgentsHere) == 0
			},
			checkAuthority: func(s settings.Settings) bool {
				return slices.Equal(s.AgentsHere, []string{"claude"})
			},
			checkCanceled: func(s settings.Settings) bool {
				return slices.Equal(s.AgentsHere, []string{"claude", "pi"})
			},
		},
		{
			name:          "usage_arrange",
			path:          "/api/usage/arrange",
			populatedBody: `{"order":[" claude","claude"],"panelHidden":[" kimi","kimi"],"agentsHidden":[" curl","curl"],"cardsHidden":[" deepseek|balance","deepseek|balance"],"windowsHidden":[" claude|5-hour","claude|5-hour"],"count":{"client":" My-Bridge ","as":"codex"}}`,
			populatedWant: `{"usageOrder":["claude"],"panelUsageHidden":["kimi"],"usageAgentsHidden":["curl"],"usageCardsHidden":["deepseek|balance"],"usageWindowsHidden":["claude|5-hour"],"clientAgents":{"my-bridge":"codex"}}`,
			emptyBody:     `{"order":[],"panelHidden":[],"agentsHidden":[],"cardsHidden":[],"windowsHidden":[],"count":{"client":"My-Bridge","as":""}}`,
			authorityBody: `{"order":["kimi"]}`,
			authorityWant: `{"usageOrder":["kimi"]}`,
			canceledBody:  `{"cardsHidden":["stepfun|balance"]}`,
			checkPopulated: func(s settings.Settings) bool {
				return slices.Equal(s.UsageOrder, []string{"claude"}) &&
					slices.Equal(s.PanelUsageHidden, []string{"kimi"}) &&
					slices.Equal(s.UsageAgentsHidden, []string{"curl"}) &&
					slices.Equal(s.UsageCardsHidden, []string{"deepseek|balance"}) &&
					slices.Equal(s.UsageWindowsHidden, []string{"claude|5-hour"}) &&
					maps.Equal(s.ClientAgents, map[string]string{"my-bridge": "codex"})
			},
			checkEmpty: func(s settings.Settings) bool {
				return len(s.UsageOrder) == 0 &&
					len(s.PanelUsageHidden) == 0 &&
					len(s.UsageAgentsHidden) == 0 &&
					len(s.UsageCardsHidden) == 0 &&
					len(s.UsageWindowsHidden) == 0 &&
					len(s.ClientAgents) == 0
			},
			checkAuthority: func(s settings.Settings) bool {
				return slices.Equal(s.UsageOrder, []string{"kimi"}) &&
					len(s.PanelUsageHidden) == 0 &&
					len(s.UsageAgentsHidden) == 0 &&
					len(s.UsageCardsHidden) == 0 &&
					len(s.UsageWindowsHidden) == 0 &&
					len(s.ClientAgents) == 0
			},
			checkCanceled: func(s settings.Settings) bool {
				return slices.Equal(s.UsageOrder, []string{"kimi"}) &&
					slices.Equal(s.UsageCardsHidden, []string{"stepfun|balance"})
			},
		},
		{
			name:          "plugin_pages_arrange",
			path:          "/api/plugin-pages/arrange",
			populatedBody: `{"order":[" plugin-b ","plugin-b","plugin-a"]}`,
			populatedWant: `{"pluginPageOrder":["plugin-b","plugin-a"]}`,
			emptyBody:     `{"order":[]}`,
			authorityBody: `{"order":["fixture"]}`,
			authorityWant: `{"pluginPageOrder":["fixture"]}`,
			canceledBody:  `{"order":["plugin-c"]}`,
			checkPopulated: func(s settings.Settings) bool {
				return slices.Equal(s.PluginPageOrder, []string{"plugin-b", "plugin-a"})
			},
			checkEmpty: func(s settings.Settings) bool {
				return len(s.PluginPageOrder) == 0
			},
			checkAuthority: func(s settings.Settings) bool {
				return slices.Equal(s.PluginPageOrder, []string{"fixture"})
			},
			checkCanceled: func(s settings.Settings) bool {
				return slices.Equal(s.PluginPageOrder, []string{"plugin-c"})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, picksPath, loginCalls := setupOwnedSettingsPost(t)

			populated := do(h, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.populatedBody)))
			assertNoFullSettingsProjection(t, "populated POST "+tc.path, loginCalls, picksPath)
			assertExactOwnedJSON(t, "populated POST "+tc.path, populated, tc.populatedWant)
			if !tc.checkPopulated(settings.Load()) {
				t.Fatalf("populated POST %s did not persist normalized state: %+v", tc.path, settings.Load())
			}

			empty := do(h, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.emptyBody)))
			assertNoFullSettingsProjection(t, "empty POST "+tc.path, loginCalls, picksPath)
			assertExactOwnedJSON(t, "empty POST "+tc.path, empty, `{}`)
			if !tc.checkEmpty(settings.Load()) {
				t.Fatalf("empty POST %s did not clear owned state: %+v", tc.path, settings.Load())
			}

			catalog := extension.CatalogPath()
			if err := os.MkdirAll(filepath.Dir(catalog), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(catalog, []byte(`[]`), 0o600); err != nil {
				t.Fatal(err)
			}
			private := filepath.Join(filepath.Dir(catalog), "private")
			if err := os.WriteFile(private, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			authority := do(h, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.authorityBody)))
			assertNoFullSettingsProjection(t, "unavailable-authority POST "+tc.path, loginCalls, picksPath)
			assertExactOwnedJSON(t, "unavailable-authority POST "+tc.path, authority, tc.authorityWant)
			if !tc.checkAuthority(settings.Load()) {
				t.Fatalf("unavailable-authority POST %s did not persist owned state: %+v", tc.path, settings.Load())
			}
			if err := os.Remove(private); err != nil {
				t.Fatal(err)
			}

			reqCtx, cancel := context.WithCancel(t.Context())
			cancel()
			canceled := do(h, httptest.NewRequestWithContext(reqCtx, http.MethodPost, tc.path, strings.NewReader(tc.canceledBody)))
			assertNoFullSettingsProjection(t, "canceled POST "+tc.path, loginCalls, picksPath)
			if canceled.Body.Len() != 0 {
				t.Fatalf("canceled POST %s wrote body %q", tc.path, canceled.Body.String())
			}
			if !tc.checkCanceled(settings.Load()) {
				t.Fatalf("canceled POST %s did not persist owned state: %+v", tc.path, settings.Load())
			}
		})
	}
}

func TestUsageArrangePreservesUnmodifiedFieldsAndCancelWindow(t *testing.T) {
	h, picksPath, loginCalls := setupOwnedSettingsPost(t)
	trayWakes := 0
	onTrayUsage = func() { trayWakes++ }

	seed := do(h, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/usage/arrange",
		strings.NewReader(`{"order":["claude"],"agentsHidden":["curl"],"cardsHidden":["deepseek|balance"],"windowsHidden":["claude|5-hour"],"count":{"client":"my-bridge","as":"codex"}}`),
	))
	assertNoFullSettingsProjection(t, "seed POST /api/usage/arrange", loginCalls, picksPath)
	assertExactOwnedJSON(
		t,
		"seed POST /api/usage/arrange",
		seed,
		`{"usageOrder":["claude"],"usageAgentsHidden":["curl"],"usageCardsHidden":["deepseek|balance"],"usageWindowsHidden":["claude|5-hour"],"clientAgents":{"my-bridge":"codex"}}`,
	)
	if trayWakes != 1 {
		t.Fatalf("seed POST /api/usage/arrange tray wakes = %d, want 1", trayWakes)
	}

	partial := do(h, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/usage/arrange",
		strings.NewReader(`{"panelHidden":["kimi"]}`),
	))
	assertNoFullSettingsProjection(t, "partial POST /api/usage/arrange", loginCalls, picksPath)
	assertExactOwnedJSON(
		t,
		"partial POST /api/usage/arrange",
		partial,
		`{"usageOrder":["claude"],"panelUsageHidden":["kimi"],"usageAgentsHidden":["curl"],"usageCardsHidden":["deepseek|balance"],"usageWindowsHidden":["claude|5-hour"],"clientAgents":{"my-bridge":"codex"}}`,
	)
	if trayWakes != 1 {
		t.Fatalf("panelHidden-only POST /api/usage/arrange tray wakes = %d, want 1", trayWakes)
	}

	reqCtx, cancel := context.WithCancel(t.Context())
	onTrayUsage = func() {
		trayWakes++
		cancel()
	}
	canceled := do(h, httptest.NewRequestWithContext(
		reqCtx,
		http.MethodPost,
		"/api/usage/arrange",
		strings.NewReader(`{"cardsHidden":["stepfun|balance"]}`),
	))
	assertNoFullSettingsProjection(t, "in-handler canceled POST /api/usage/arrange", loginCalls, picksPath)
	if trayWakes != 2 {
		t.Fatalf("in-handler canceled POST /api/usage/arrange tray wakes = %d, want 2", trayWakes)
	}
	if canceled.Body.Len() != 0 {
		t.Fatalf("in-handler canceled POST /api/usage/arrange wrote body %q", canceled.Body.String())
	}
	got := settings.Load()
	if !slices.Equal(got.UsageCardsHidden, []string{"stepfun|balance"}) || !slices.Equal(got.PanelUsageHidden, []string{"kimi"}) {
		t.Fatalf("in-handler canceled POST /api/usage/arrange persisted cards=%v panel=%v", got.UsageCardsHidden, got.PanelUsageHidden)
	}
}
