package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/agentenv"
	"github.com/yetone/magpie/internal/autostart"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/masking"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/redact"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
)

func TestSettingsSaveKeepsCorruptFile(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/api/settings", `{"theme":"light"}`},
		{"/api/settings/quota-left", `{"on":true}`},
		{"/api/settings/panel-art", `{"hidden":true}`},
		{"/api/settings/page-reader", `{"vendor":""}`},
		{"/api/settings/savings", `{"on":false}`},
		{"/api/settings/claude-code-download", `{"on":false}`},
		{"/api/plugin-pages/fold", `{"folded":true}`},
		{"/api/nav/fold", `{"group":"models","folded":true}`},
		{"/api/providers/groups", `{"groups":[{"id":"g1","name":"Relays","members":["relay"]}]}`},
		{"/api/providers/groups/fold", `{"id":"g1","folded":true}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			h := t.TempDir()
			t.Setenv("HOME", h)
			t.Setenv("USERPROFILE", h)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, ".config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(h, ".cache"))
			t.Setenv("APPDATA", filepath.Join(h, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(h, "AppData", "Local"))
			for _, v := range agentenv.Vars {
				t.Setenv(v, "")
			}
			if err := os.MkdirAll(settings.Dir(), 0o755); err != nil {
				t.Fatal(err)
			}
			const token = "SYNTHETIC_PRIVATE_TOKEN"
			original := []byte(`{"theme":"dark","githubToken":"` + token + `"`)
			if err := os.WriteFile(settings.Path(), original, 0o600); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			Handler(nil, nil).ServeHTTP(rec, httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body)))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("save returned %d, want a settings error", rec.Code)
			}
			if strings.Contains(rec.Body.String(), token) {
				t.Error("the error response exposed the settings contents")
			}
			if after, err := os.ReadFile(settings.Path()); err != nil || !bytes.Equal(after, original) {
				t.Errorf("the request overwrote the corrupt settings: %v", err)
			}
		})
	}
}

// What the models' page keeps in settings — names, levels, whether a model
// takes images — outlives a save of the Settings page, which never sends it.
func TestSettingsSaveKeepsModelChoices(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(h, ".cache"))
	if err := settings.Save(settings.Settings{
		ModelNames:   map[string]string{"p/m": "Mine"},
		ModelEfforts: map[string][]string{"p/m": {"low"}},
		ModelImages:  map[string]bool{"p/m": true},
	}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	Handler(nil, nil).ServeHTTP(rec, httptest.NewRequest("POST", "/api/settings", strings.NewReader(`{"theme":"dark","lang":"en"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s := settings.Load()
	if s.Theme != "dark" || s.ModelNames["p/m"] != "Mine" || len(s.ModelEfforts["p/m"]) != 1 || !s.ModelImages["p/m"] {
		t.Fatalf("theme %q names %v efforts %v images %v", s.Theme, s.ModelNames, s.ModelEfforts, s.ModelImages)
	}
}

func TestSettingsSaveAcknowledgesUnavailableProjection(t *testing.T) {
	sandboxHome(t)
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
	handler := Handler(nil, nil)
	request := func(method, body string) *httptest.ResponseRecorder {
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, httptest.NewRequestWithContext(t.Context(), method, "/api/settings", strings.NewReader(body)))
		return reply
	}
	saved := request(http.MethodPost, `{"theme":"dark"}`)
	if got := settings.Load().Theme; got != "dark" {
		t.Fatalf("persisted theme = %q, want dark", got)
	}
	var ack map[string]bool
	if saved.Code != http.StatusOK || json.Unmarshal(saved.Body.Bytes(), &ack) != nil || len(ack) != 1 || !ack["saved"] {
		t.Errorf("POST after successful persistence = %d %s, want saved acknowledgment", saved.Code, saved.Body)
	}
	if unavailable := request(http.MethodGet, ""); unavailable.Code != http.StatusServiceUnavailable {
		t.Errorf("GET without account authority = %d, want 503", unavailable.Code)
	}
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	recovered := request(http.MethodGet, "")
	var state settingsJSON
	if recovered.Code != http.StatusOK || json.Unmarshal(recovered.Body.Bytes(), &state) != nil || state.Theme != "dark" || state.Version != Version {
		t.Fatalf("recovered Settings = %d %s, want enriched saved theme", recovered.Code, recovered.Body)
	}
}

// Settings offers the languages settings.Save takes, in its order: one
// the window offers and the save refuses can't be picked.
func TestLocalesAreLangs(t *testing.T) {
	js, err := os.ReadFile("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	_, list, _ := strings.Cut(string(js), "\nconst LOCALES = [")
	list, _, _ = strings.Cut(list, "];\n")
	var got []string
	for _, m := range regexp.MustCompile(`\["([\w-]+)", "[^"]+"\]`).FindAllStringSubmatch(list, -1) {
		got = append(got, m[1])
	}
	if !reflect.DeepEqual(got, settings.Langs) {
		t.Fatalf("app.js LOCALES: %v\nsettings.Langs: %v", got, settings.Langs)
	}
}

// Everything in settings the Settings page doesn't send — the models hidden
// from an agent one by one among it — outlives a save of that page: each
// field prefsKeep leaves out is set here, and must be as it was after a
// save of the theme alone. A field added to settings is either sent by the
// page or has to be set here, and kept by the handler.
func TestSettingsSaveKeepsWhatItDoesNotSend(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(h, ".cache"))
	js, err := os.ReadFile("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	_, fn, _ := strings.Cut(string(js), "\nfunction prefsKeep(s) {")
	fn, _, _ = strings.Cut(fn, "\n}\n")
	sent := map[string]bool{}
	for _, m := range regexp.MustCompile(`(\w+):`).FindAllStringSubmatch(fn, -1) {
		sent[m[1]] = true
	}
	if !sent["theme"] || !sent["proxy"] {
		t.Fatalf("prefsKeep not read from app.js: %v", sent)
	}
	one, two := 1.0, 2.0
	was := settings.Settings{
		AgentOrder:              []string{"codex"},
		AgentsHidden:            []string{"goose"},
		AgentsShown:             []string{"pi"},
		AgentsHere:              []string{"codex"},
		Visible:                 map[string][]string{"claude": {"anthropic"}},
		HiddenModels:            map[string][]string{"claude": {"p/m"}, "codex": {"p/n", "group/g"}},
		DisabledModels:          []string{"*fable*", "p/m"},
		PickedModels:            map[string][]string{"opencode": {"p/m"}},
		OwnModelsHidden:         []string{"dsh"},
		OwnModelsShown:          []string{"codex"},
		PickerTiersHidden:       []string{"claude"},
		PicksJoin:               []string{"opencode"},
		OrderedModels:           map[string][]string{"codex": {"group/g", "p/n"}},
		FastPicks:               map[string][]string{"codex": {"p/n"}},
		UltraPicks:              map[string][]string{"codex": {"p/n"}},
		AgentEfforts:            map[string]string{"cursor-local": "high"},
		PluginCheckins:          map[string]bool{"fakeco": true},
		RelayCheckins:           map[string]bool{"relay": true},
		CheckinAtOf:             map[string]string{"relay:relay": "07:30"},
		PluginOptions:           map[string]map[string]bool{"fakeco": {"auto": true}},
		CheckinOff:              []string{"workbuddy|u1"},
		CheckinAllOff:           []string{"trae|u2"},
		CheckinAllOffBy:         []string{"plugin:fakeco"},
		ModelNames:              map[string]string{"p/m": "Mine"},
		ModelEfforts:            map[string][]string{"p/m": {"low"}},
		ModelReasonless:         map[string]bool{"p/n": true},
		ModelImages:             map[string]bool{"p/m": true},
		ModelOutputs:            map[string]int{"p/m": 131072},
		ModelCompacts:           map[string]int{"p/*": 500000},
		CompactAt:               400000,
		AgentCompacts:           map[string]settings.AgentCompact{"claude": {At: 600000}},
		AgentCompactPcts:        map[string]int{"claude": 65},
		AgentContexts:           map[string]map[string]int{"dsh": {"p/m": 400000}},
		ModelPrices:             map[string]settings.ModelPrice{"p/m": {Input: &one, Output: &two}},
		ModelWires:              map[string]string{"p/m": "vendor-c/m"},
		ModelAPIs:               map[string]string{"p/m": "anthropic"},
		ModelSameAs:             map[string]string{"p/m": "deepseek-v4.1-flash"},
		ModelIDs:                map[string]string{"p/flash": "deepseek-v4.1-flash-1017"},
		UsageAliases:            map[string]string{"deepseek-v4.1-flash": "deepseek-flash"},
		UsageCleared:            []settings.UsageClear{{Provider: "p", Model: "m", At: 1761600000000}},
		ModelKinds:              map[string]string{"p/m": "video"},
		ModelHeaders:            map[string]map[string]string{"p/m": {"X-Endpoint": "ep-1"}},
		ModelSystemPrompts:      map[string]string{"p/m": "Answer in Chinese."},
		ModelTiers:              map[string]string{"p/m": "ultrafast"},
		ModelUpstreams:          map[string]string{"p/m": "deepinfra/fp4"},
		ModelProxies:            map[string]string{"p/m": "direct"},
		ModelEffortOverrides:    map[string][]string{"p/m": {"low", "high"}},
		ModelEffortDeciders:     map[string]string{"p/m": "ts/jev-latest"},
		ModelFastOffered:        map[string]bool{"p/m": true},
		RedactRules:             []redact.Rule{{Kind: "prefix", Prefix: "oc_sk_"}},
		RedactActions:           map[string]string{"API_KEY": "block", "EMAIL": "warn"},
		RedactAllow:             []string{"team@kelvarn.io"},
		LAN:                     true,
		LANKey:                  "sk-lan",
		LANKeyID:                "lan-key-id",
		Port:                    3591,
		CORSOrigins:             []string{"http://localhost:3000"},
		AllowIPs:                []string{"203.0.113.7"},
		FetchPrivate:            []string{"nas.lan"},
		GitHubToken:             "ghp_kept",
		HideRequestText:         true,
		ShowRequestText:         true,
		RequestArchive:          true,
		RequestArchiveMaxMB:     64,
		RequestArchiveMB:        2048,
		GatewayConversations:    true,
		QuotaLeft:               true,
		NoSavings:               true,
		UsageOrder:              []string{"kimi", "codex"},
		PluginPageOrder:         []string{"plugin-b", "plugin-a"},
		PluginPagesFolded:       true,
		NavFolded:               []string{"insights", "work"},
		ProviderGroups:          []settings.ProviderGroup{{ID: "g1", Name: "Relays", Members: []string{"relay"}, Folded: true}},
		ProviderUngroupedAt:     new(0),
		ProviderUngroupedFolded: true,
		PanelUsageHidden:        []string{"deepseek"},
		UsageAgentsHidden:       []string{"curl"},
		UsageCardsHidden:        []string{"stepfun|balance"},
		UsageWindowsHidden:      []string{"antigravity|Claude & GPT"},
		ClientAgents:            map[string]string{"hermes-codex-thread-bridge": "codex"},
		ClientLooks:             map[string]settings.ClientLook{"extension-bpoadfkc": {Name: "Translator"}},
		UsageBound:              map[string]string{"relay-quota": "relay"},
		PlainNames:              true,
		PlainOwnNames:           true,
		IDNames:                 true,
		ProviderFirst:           true,
		AgentSuffix:             map[string]string{"pi": "off"},
		BareModelIDs:            true,
		CodexAgentsV1:           true,
		CodexTitles:             "off",
		CodexDescriptions:       "fake/m1",
		CodexPredictions:        "off",
		CodexSuggestions:        "fake/m1",
		CodexAutoReview:         "fake/m1",
		CodexImages:             "session",
		CodexSubagentModel:      "codex/gpt-6-astra",
		CodexServiceTier:        "priority",
		CodexClient:             "desktop",
		CodexOpen:               "terminal",
		DesktopSubagentModel:    "fake/m2",
		AgySubagentModel:        "fake/m2",
		DesktopGateway:          "https://192.168.1.20:3425",
		DshCompactModel:         "fake/m1",
		CodexCompactModel:       "fake/m1",
		ChinaMirror:             true,
		NPMRegistry:             "https://npm.corp.example",
		CodexAutoReset:          []string{"me@example.com"},
		CodexAutoResetOnly:      map[string]string{"me@example.com": "expiring"},
		CodexResetLead:          180,
		CodexResetDaysLeast:     1,
		CodexResetDaysMost:      7,
		CodexResetWait:          24,
		CodexNoCredits:          []string{"me@example.com"},
		CodexCreditsLast:        []string{"two@example.com"},
		CodexCreditsFirst:       []string{"three@example.com"},
		CodexWarmAtOf:           map[string]string{"me@example.com": "09:00"},
		ClaudeWarmAtOf:          map[string]string{"me@example.com": "11:00"},
		TextSize:                125,
		UpdateSkip:              "0.1.500",
		UpdateMirror:            "https://mirror.example/",
		Window:                  []int{900, 700},
		WindowMaximised:         true,
		WindowAt:                []int{-1440, 120},
		FullContext:             true,
		DefaultWindow:           true, // Long conversations' Default window, settings/full-context
		DesktopLongest:          true,
		DesktopIsolated:         true,
		GuideHidden:             true,
		PanelArtHidden:          true,
		UseFor:                  []string{"own", "route"},
		UseForChosen:            true,
		UseForShown:             []string{"usage"},
		UseForHintOff:           true,
		GatewayMode:             "off",
		QuotaReads:              "asked",
		SearchAll:               true,
		SearchFetch:             true,
		SearchCount:             9,
		PageReader:              "crawl-search:crawl",
		NoAccountDiscovery:      true,
		AgentTelemetryOff:       true,
		RedactModel:             true,
		RedactModelName:         "astrlink-guard",
		RedactModelScore:        map[string]float64{"astrlink-guard": 0.9},
		RedactRouteTo:           "fake/m1",
	}
	was.RedactModelOff, was.RedactModelAuto = true, true
	was.RedactModelDir = filepath.Join(h, "redact-models")
	was.DesktopSubagentEffort = "high"
	was.DesktopIsolatedClaude, was.DesktopIsolatedClaudeChosen = true, true
	was.ReplyModel = settings.ReplyMember // memberModel, its mirror, is kept with it
	was.CodexAsyncCompact, was.CodexAsyncCompactPercent = true, 70
	was.OrcaCodexAsTUI = true // Orca's Advanced › Send Codex requests as Codex TUI, set by its own row alone
	was.ClaudeRunsMost = 3
	was.RequestArchiveLocal, was.RequestArchiveLocalMB = true, 256
	was.ProxyCustom = "http://me:secret@proxy.example:8080"
	was.PluginProxyCustom = "http://me:secret@plugins.example:8080"
	was.UpdateProxyCustom = "http://me:secret@updates.example:8080"
	was.SyncProxyCustom = "http://me:secret@sync.example:8080"
	was.SyncProxy = "direct" // Sync and backup's own row sends it alone
	was.PanelShortcut = "Ctrl+Alt+K"
	was.Proxies = []settings.NamedProxy{{ID: "p1", Name: "Office", URL: "http://proxy.example:8080"}} // their own routes, /api/proxies/*
	was.ProxyNames = map[string]string{"p1": "Office"}
	was.ContextCap = 200000                           // its own route, POST /api/settings/context-cap
	was.ContextCapAll = true                          // its own route, POST /api/settings/context-cap-mode
	was.BareModelIDsOnly = true                       // its own route, POST /api/settings/bare-ids
	was.SearcherThen = []string{"fake/m1", "fake/m2"} // set in its own row
	was.Fallback = []string{"fake/m2", "group/g"}     // Settings › Models › Routing's Fallback models, sent by that row alone
	was.RouterNote = "Los Angeles"                    // the Library's servers/hub-note
	was.RouterAllTools = true                         // the Library's servers/hub-tools
	was.RouterNoCode = true                           // the Library's servers/hub-code
	was.MCPTelemetry = true                           // the Library's servers/no-track
	was.BusyLoad = 150                                // the Routing page's busy-load
	was.MTLS = true                                   // Network and sharing's settings/mtls
	was.Wallpaper = 1700000000000                     // Settings > General's Background image, appearance/wallpaper
	was.WallpaperShow = 28                            // and how much of it shows, the same route
	was.Contrast = settings.ContrastMore              // Settings > General's Increase contrast, sent by its own row alone
	was.HTTPS = true                                  // Network and sharing's settings/https
	was.OnTop = true                                  // the title bar's pin, window/ontop
	was.ImageResolution = "4K"                        // Settings > Images' Resolution row, sent by that row alone
	was.Translate = "p/m"                             // Settings > Models' Advanced › Translation, sent by that row alone
	was.GroupDraft = "p/d"                            // Settings > Models' Advanced › Group drafting and Smart create's "Drafted by", sent by those alone
	was.RedactModelDir = "/Volumes/models"            // Privacy's Advanced › models folder, moved by its own route
	was.RedactModelDevice = "1"                       // Privacy's Advanced › the GPU the model runs on, set by its own route
	was.ImageReaderSystem = true                      // Privacy's Advanced › Read images with a local model turned off, image-reader
	was.Name = "Tokyo box"                            // Network and sharing's Advanced › Name, sent by its own row alone
	was.Tunnels = true                                // Network and sharing's Advanced › Answer tunnels on this computer, settings/tunnels
	was.LocalKey = true                               // Network and sharing's Advanced › Require a key on this computer, settings/localkey
	was.TimeZone = "Asia/Tokyo"                       // Settings > Usage's Advanced › Time zone, sent by its own row alone
	was.QuotaEvery = 15                               // Settings > Usage's Advanced › Background refresh, settings/quota-every
	// Privacy's Advanced › how long and how much recorded gateway
	// conversations are kept, each sent by its own row alone (wangdepan on X)
	was.GatewayKeepDays, was.GatewayKeepMB = 45, 2048
	gpuOn := true
	was.GPURendering = &gpuOn // Settings > General's Advanced › GPU rendering, sent by that row alone
	// Settings > Usage's Bark row has its own route (settings/bark)
	was.BarkServer, was.BarkKey, was.BarkDaily = "https://bark.example.com", "kept", "21:30"
	// the zones Bark's and an account's own time were set in, by their own
	// routes (plugins#1346); a theme save sends the browser's zone and
	// changes neither time
	was.ClockZones = map[string]string{settings.ClockBarkDaily: "Asia/Tokyo", settings.ClockCodexWarmOf("me@example.com"): "America/New_York"}
	// and Telegram, Discord, Pushover, DingTalk and ServerChan theirs
	// (settings/alert-channels)
	was.TelegramToken, was.TelegramChat, was.DiscordWebhook = "1:kept", "12345", "https://discord.com/api/webhooks/1/kept"
	was.PushoverToken, was.PushoverUser = "aKeptPushoverTokenForTests0001", "uKeptPushoverUserKeyForTest001"
	was.DingTalkWebhook, was.DingTalkSecret, was.ServerChanKey = "https://oapi.dingtalk.com/robot/send?access_token=kept", "SECkept", "SCT1TkeptSendKey"
	was.TelegramAPI = "https://tg.example.com/bot-api"
	// and the update webhook a container calls, its own (settings/update-hook)
	was.UpdateHook, was.UpdateHookToken = "http://watchtower:8080/v1/update?key=kept", "kept-watchtower-token"
	// the Routing groups page's defaults for every group (groups/defaults)
	was.GroupSink, was.GroupFirstToken, was.GroupPatience = true, 30, 120
	was.ConciseOutput = true  // Settings › Models › Replies' Concise output, drawn by the gateway settings plugin, sent by its own row alone
	was.NoSavingsCard = true  // a small savings card's ×, settings/savings
	was.NoSavingsPanel = true // the Routing groups page's panel's Hide, settings/savings
	was.NoGroupSavings = true // a group's saving line's Hide this line, settings/savings
	was.NoGroupTokens = true  // a group's Tokens row's Hide this line, settings/group-tokens
	was.OpenInTray = true     // General's Advanced Show window when magpie opens, settings/open-window
	was.NoNameLinks = true    // General's Advanced Names open their settings, settings/name-links
	was.TranslateOK = true    // the listings' Translate, and Translation's Automatic, each sent alone (freefcw on X)
	// the Claude subscription's Advanced › Download Claude Code automatically, settings/claude-code-download
	was.ClaudeCodeNoDownload = true
	retries := 3
	was.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxRetries: &retries}}
	was.GatewayBudgetPolicy = "fixture.budget/limit"
	was.RedactRuleSet = "fixture.mask/team"
	if err := settings.SaveForm(was, true); err != nil {
		t.Fatal(err)
	}
	if err := settings.SetGatewayConversations(true); err != nil {
		t.Fatal(err)
	}
	// only SetSessionReads writes the agents whose sessions are read
	if err := settings.SetSessionReads(func(*settings.SessionReads) *settings.SessionReads {
		return &settings.SessionReads{Asked: true, Agents: map[string]bool{"claude": true, "codex": false}}
	}); err != nil {
		t.Fatal(err)
	}
	was = settings.Load()
	rec := httptest.NewRecorder()
	Handler(nil, nil).ServeHTTP(rec, httptest.NewRequest("POST", "/api/settings", strings.NewReader(`{"theme":"dark"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	now := settings.Load()
	if now.Theme != "dark" {
		t.Fatalf("theme %q", now.Theme)
	}
	wv, nv, typ := reflect.ValueOf(was), reflect.ValueOf(now), reflect.TypeOf(was)
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if sent[name] {
			continue
		}
		if wv.Field(i).IsZero() {
			t.Errorf("%s: not sent by the Settings page; set it in this test and keep it in POST /api/settings", typ.Field(i).Name)
			continue
		}
		if !reflect.DeepEqual(wv.Field(i).Interface(), nv.Field(i).Interface()) {
			t.Errorf("%s: %v after a save of the Settings page, was %v", typ.Field(i).Name, nv.Field(i).Interface(), wv.Field(i).Interface())
		}
	}
}

// The Update pill hidden for one version stays hidden for it through a save
// of the Settings page, which doesn't send it, and comes back once cleared.
func TestUpdateSkip(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(h, ".cache"))
	post := func(path, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		Handler(nil, nil).ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	post("/api/settings/update-skip", `{"version":"0.1.501"}`)
	if s := settings.Load(); s.UpdateSkip != "0.1.501" {
		t.Fatalf("skip %q", s.UpdateSkip)
	}
	post("/api/settings", `{"theme":"dark","noUpdatePill":true}`)
	if s := settings.Load(); s.UpdateSkip != "0.1.501" || !s.NoUpdatePill || s.Theme != "dark" {
		t.Fatalf("after a save: skip %q pill off %v theme %q", s.UpdateSkip, s.NoUpdatePill, s.Theme)
	}
	post("/api/settings/update-skip", `{"version":""}`)
	if s := settings.Load(); s.UpdateSkip != "" || !s.NoUpdatePill {
		t.Fatalf("cleared: skip %q pill off %v", s.UpdateSkip, s.NoUpdatePill)
	}
}

// A browser served by the desktop app shares its process and settings file,
// but only the desktop window gets the WebKit environment or sets its preference.
func TestGPURenderingSettingsAreDesktopOnly(t *testing.T) {
	onePortHome(t)
	oldRun := webkitRun
	webkitRun = &webkitRunInfo{Auto: false, GPU: true, User: []string{"WEBKIT_DISABLE_COMPOSITING_MODE=0"}}
	t.Cleanup(func() { webkitRun = oldRun })
	desktop := Handler(nil, nil)
	browser := Handler(appWebHost{webHost{}, nil}, nil)
	call := func(h http.Handler, method, path, body string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	const env = "WEBKIT_DISABLE_COMPOSITING_MODE=0"
	call(desktop, "POST", "/api/settings", `{"theme":"dark","gpuRendering":true}`)
	if saved := settings.Load().GPURendering; saved == nil || !*saved {
		t.Fatalf("desktop choice: %v", saved)
	}
	for _, path := range []string{"/api/settings", "/boot.js"} {
		if body := call(desktop, "GET", path, ""); !strings.Contains(body, env) {
			t.Errorf("desktop GET %s omitted its WebKit environment", path)
		}
		if body := call(browser, "GET", path, ""); strings.Contains(body, env) || strings.Contains(body, `"gpuRendering"`) {
			t.Errorf("browser GET %s exposed desktop GPU settings", path)
		}
	}
	for _, tc := range []struct{ theme, value string }{{"light", "false"}, {"dark", "null"}} {
		body := call(browser, "POST", "/api/settings", `{"theme":"`+tc.theme+`","gpuRendering":`+tc.value+`}`)
		if strings.Contains(body, env) || strings.Contains(body, `"gpuRendering"`) {
			t.Errorf("browser POST exposed desktop GPU settings")
		}
		if saved := settings.Load(); saved.Theme != tc.theme || saved.GPURendering == nil || !*saved.GPURendering {
			t.Fatalf("browser POST with gpuRendering=%s did not save the theme alone", tc.value)
		}
	}
	call(desktop, "POST", "/api/settings", `{"theme":"light","gpuRendering":null}`)
	if settings.Load().GPURendering != nil {
		t.Fatal("desktop reset did not clear the choice")
	}
}

func TestSettingsSpecializedEndpointsFollowPublicationContract(t *testing.T) {
	maskingBody, err := json.Marshal(map[string]string{
		"text": masking.ExportText(settings.Settings{RedactWords: []string{"fixture-mask"}}),
	})
	if err != nil {
		t.Fatal(err)
	}
	maskSaved := func(s settings.Settings) bool { return reflect.DeepEqual(s.RedactWords, []string{"fixture-mask"}) }
	cases := []struct {
		name  string
		path  string
		body  string
		proxy string
		saved func(settings.Settings) bool
		shown func(settingsJSON) bool
	}{
		{
			name:  "masking-import",
			path:  "/api/masking/import",
			body:  string(maskingBody),
			saved: maskSaved,
			shown: func(s settingsJSON) bool {
				return maskSaved(s.Settings) && strings.Contains(s.MaskingSet, "fixture-mask")
			},
		},
		{
			name:  "wallpaper-opacity",
			path:  "/api/appearance/wallpaper",
			body:  `{"show":28}`,
			saved: func(s settings.Settings) bool { return s.WallpaperShow == 28 },
			shown: func(s settingsJSON) bool { return s.WallpaperShow == 28 },
		},
		{
			name:  "agent-compact-pct",
			path:  "/api/settings/agent-compact-pct",
			body:  `{"agent":"codex","pct":85}`,
			saved: func(s settings.Settings) bool { return s.AgentCompactPcts["codex"] == 85 },
			shown: func(s settingsJSON) bool { return s.AgentCompactPcts["codex"] == 85 },
		},
		{
			name:  "codex-reset-days",
			path:  "/api/settings/codex-reset-days",
			body:  `{"least":2,"most":10}`,
			saved: func(s settings.Settings) bool { return s.CodexResetDaysLeast == 2 && s.CodexResetDaysMost == 10 },
			shown: func(s settingsJSON) bool { return s.CodexResetDaysLeast == 2 && s.CodexResetDaysMost == 10 },
		},
		{
			name:  "codex-reset-wait",
			path:  "/api/settings/codex-reset-wait",
			body:  `{"hours":12}`,
			saved: func(s settings.Settings) bool { return s.CodexResetWait == 12 },
			shown: func(s settingsJSON) bool { return s.CodexResetWait == 12 },
		},
		{
			name: "alert-channels",
			path: "/api/settings/alert-channels",
			body: `{"discordWebhook":"https://discord.com/api/webhooks/1/fixture"}`,
			saved: func(s settings.Settings) bool {
				return s.DiscordWebhook == "https://discord.com/api/webhooks/1/fixture"
			},
			shown: func(s settingsJSON) bool { return s.DiscordSet && s.DiscordWebhook == "" },
		},
		{
			name: "update-hook",
			path: "/api/settings/update-hook",
			body: `{"hook":"https://watchtower.example/fixture","token":"fixture-hook-token"}`,
			saved: func(s settings.Settings) bool {
				return s.UpdateHook == "https://watchtower.example/fixture" && s.UpdateHookToken == "fixture-hook-token"
			},
			shown: func(s settingsJSON) bool {
				return s.UpdateHookHost == "watchtower.example" && s.UpdateHookTokenSet && s.UpdateHook == "" && s.UpdateHookToken == ""
			},
		},
		{
			name: "disabled-models",
			path: "/api/settings/disabled-models",
			body: `{"models":["*fixture-disabled*"]}`,
			saved: func(s settings.Settings) bool {
				return reflect.DeepEqual(s.DisabledModels, []string{"*fixture-disabled*"})
			},
			shown: func(s settingsJSON) bool { return reflect.DeepEqual(s.DisabledModels, []string{"*fixture-disabled*"}) },
		},
		{
			name:  "proxies-save",
			path:  "/api/proxies/save",
			body:  `{"id":"pxfixture","name":"Office","url":"127.0.0.1:7890"}`,
			proxy: "pxfixture",
			saved: func(s settings.Settings) bool {
				return len(s.Proxies) == 1 && s.Proxies[0].ID == "pxfixture" && s.Proxies[0].URL == "127.0.0.1:7890"
			},
			shown: func(s settingsJSON) bool {
				return len(s.SavedProxies) == 1 && s.SavedProxies[0].ID == "pxfixture" && s.SavedProxies[0].URL == "127.0.0.1:7890"
			},
		},
	}

	const env = "WEBKIT_DISABLE_COMPOSITING_MODE=0"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			t.Cleanup(func() { loginState = previousLogin })
			oldRun := webkitRun
			webkitRun = &webkitRunInfo{Auto: false, GPU: true, User: []string{env}}
			t.Cleanup(func() { webkitRun = oldRun })

			desktop := Handler(nil, nil)
			browser := Handler(appWebHost{webHost{}, nil}, nil)

			// 1. Canceled request skips response body and auto-picks settlement while keeping saved state.
			reqCtx, cancel := context.WithCancel(t.Context())
			loginState = func() autostart.State {
				loginState = previousLogin
				cancel()
				return autostart.Off
			}
			canceled := do(desktop, httptest.NewRequestWithContext(reqCtx, http.MethodPost, tc.path, strings.NewReader(tc.body)))
			if canceled.Body.Len() != 0 {
				t.Fatalf("canceled POST %s wrote body %q", tc.path, canceled.Body.String())
			}
			if !tc.saved(settings.Load()) {
				t.Fatalf("canceled POST %s did not persist setting", tc.path)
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
				t.Fatalf("canceled POST %s settled auto-picks: %+v", tc.path, picks)
			}

			// 2. Unavailable account authority acknowledges persistence without publishing an unchecked snapshot.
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
			ackReply := do(desktop, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body)))
			var ack map[string]bool
			if ackReply.Code != http.StatusOK || json.Unmarshal(ackReply.Body.Bytes(), &ack) != nil || len(ack) != 1 || !ack["saved"] {
				t.Fatalf("POST %s without account authority = %d %s, want saved acknowledgment", tc.path, ackReply.Code, ackReply.Body)
			}
			if tc.proxy != "" && ackReply.Header().Get("X-Magpie-Proxy") != tc.proxy {
				t.Fatalf("POST %s without account authority X-Magpie-Proxy = %q, want %q", tc.path, ackReply.Header().Get("X-Magpie-Proxy"), tc.proxy)
			}
			picksRaw, err = os.ReadFile(picksPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(picksRaw, &picks); err != nil {
				t.Fatal(err)
			}
			if picks.Search != "" {
				t.Fatalf("unavailable-authority POST %s settled auto-picks: %+v", tc.path, picks)
			}
			if err := os.Remove(private); err != nil {
				t.Fatal(err)
			}

			// 3. Browser requests omit desktop GPU settings while desktop requests keep them.
			gpuOn := true
			cur := settings.Load()
			cur.GPURendering = &gpuOn
			if err := settings.Save(cur); err != nil {
				t.Fatal(err)
			}
			webReply := do(browser, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body)))
			var webGot settingsJSON
			if webReply.Code != http.StatusOK || json.Unmarshal(webReply.Body.Bytes(), &webGot) != nil {
				t.Fatalf("browser POST %s: %d %s", tc.path, webReply.Code, webReply.Body)
			}
			if tc.proxy != "" && webReply.Header().Get("X-Magpie-Proxy") != tc.proxy {
				t.Fatalf("browser POST %s X-Magpie-Proxy = %q, want %q", tc.path, webReply.Header().Get("X-Magpie-Proxy"), tc.proxy)
			}
			if !tc.shown(webGot) {
				t.Fatalf("browser POST %s did not return saved state: %s", tc.path, webReply.Body)
			}
			if strings.Contains(webReply.Body.String(), env) || strings.Contains(webReply.Body.String(), `"gpuRendering"`) {
				t.Fatalf("browser POST %s exposed desktop GPU settings: %s", tc.path, webReply.Body)
			}
			deskReply := do(desktop, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body)))
			var deskGot settingsJSON
			if deskReply.Code != http.StatusOK || json.Unmarshal(deskReply.Body.Bytes(), &deskGot) != nil {
				t.Fatalf("desktop POST %s: %d %s", tc.path, deskReply.Code, deskReply.Body)
			}
			if tc.proxy != "" && deskReply.Header().Get("X-Magpie-Proxy") != tc.proxy {
				t.Fatalf("desktop POST %s X-Magpie-Proxy = %q, want %q", tc.path, deskReply.Header().Get("X-Magpie-Proxy"), tc.proxy)
			}
			if !tc.shown(deskGot) || !strings.Contains(deskReply.Body.String(), env) || !strings.Contains(deskReply.Body.String(), `"gpuRendering":true`) {
				t.Fatalf("desktop POST %s omitted desktop GPU settings: %s", tc.path, deskReply.Body)
			}
		})
	}
}

func TestSettingsSpecializedEnvelopeEndpointsFollowPublicationContract(t *testing.T) {
	var rekeyCalls int
	cases := []struct {
		name       string
		path       string
		setup      func(*testing.T, string)
		body       func(string) string
		checkSaved func(*testing.T, string)
		checkAck   func(*testing.T, []byte)
		checkFull  func(*testing.T, string, []byte)
	}{
		{
			name: "agent-telemetry",
			path: "/api/settings/agent-telemetry",
			setup: func(t *testing.T, home string) {
				codexDir := filepath.Join(home, ".codex")
				if err := os.MkdirAll(filepath.Join(codexDir, "packages", "standalone"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte("[analytics]\nenabled = true\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			body: func(string) string { return `{"off":true}` },
			checkSaved: func(t *testing.T, phase string) {
				if !settings.Load().AgentTelemetryOff {
					t.Fatalf("phase %s did not persist agentTelemetryOff", phase)
				}
			},
			checkAck: func(t *testing.T, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("decode ack: %v (%s)", err, body)
				}
				refused, _ := raw["refused"].(string)
				if len(raw) != 2 || raw["saved"] != true || !strings.Contains(refused, "Codex") {
					t.Fatalf("agent-telemetry ack = %s, want saved + Codex refusal only", body)
				}
			},
			checkFull: func(t *testing.T, phase string, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("phase %s decode raw: %v (%s)", phase, err, body)
				}
				if _, hasSaved := raw["saved"]; hasSaved {
					t.Fatalf("phase %s full reply leaked saved key: %s", phase, body)
				}
				var got struct {
					settingsJSON
					Refused string `json:"refused"`
				}
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatalf("phase %s decode full: %v (%s)", phase, err, body)
				}
				if !got.AgentTelemetryOff || !strings.Contains(got.Refused, "Codex") {
					t.Fatalf("phase %s full reply = %s, want agentTelemetryOff + Codex refusal", phase, body)
				}
			},
		},
		{
			name: "lan",
			path: "/api/settings/lan",
			setup: func(t *testing.T, _ string) {
				rekeyCalls = 0
				previousRekey := rekeyAgents
				rekeyAgents = func([]*agent.Agent) ([]string, error) {
					rekeyCalls++
					return nil, errors.New("fixture rekey refused")
				}
				t.Cleanup(func() { rekeyAgents = previousRekey })
			},
			body: func(phase string) string {
				if phase == "canceled" || phase == "web" {
					return `{"on":true}`
				}
				return `{"on":false}`
			},
			checkSaved: func(t *testing.T, phase string) {
				wantOn := phase == "canceled" || phase == "web"
				wantCalls := map[string]int{"canceled": 1, "ack": 2, "web": 3, "desktop": 4}[phase]
				if got := settings.Load().LAN; got != wantOn {
					t.Fatalf("phase %s persisted lan = %v, want %v", phase, got, wantOn)
				}
				if rekeyCalls != wantCalls {
					t.Fatalf("phase %s rekey calls = %d, want %d", phase, rekeyCalls, wantCalls)
				}
			},
			checkAck: func(t *testing.T, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("decode ack: %v (%s)", err, body)
				}
				if len(raw) != 2 || raw["saved"] != true || raw["rekeyed"] != "fixture rekey refused" {
					t.Fatalf("lan ack = %s, want saved + rekeyed only", body)
				}
			},
			checkFull: func(t *testing.T, phase string, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("phase %s decode raw: %v (%s)", phase, err, body)
				}
				if _, hasSaved := raw["saved"]; hasSaved {
					t.Fatalf("phase %s full reply leaked saved key: %s", phase, body)
				}
				var got settingsJSON
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatalf("phase %s decode full: %v (%s)", phase, err, body)
				}
				wantOn := phase == "web"
				if got.LAN != wantOn || got.Rekeyed != "fixture rekey refused" {
					t.Fatalf("phase %s full reply = %s, want lan=%v + rekeyed diagnostic", phase, body, wantOn)
				}
			},
		},
		{
			name: "mtls/issue",
			path: "/api/settings/mtls/issue",
			setup: func(t *testing.T, home string) {
				if err := os.MkdirAll(filepath.Join(home, "Downloads"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := settings.SetMTLS(true); err != nil {
					t.Fatal(err)
				}
			},
			body: func(phase string) string { return `{"name":"` + phase + `-dev"}` },
			checkSaved: func(t *testing.T, phase string) {
				wantName := phase + "-dev"
				list, err := gateway.MTLSStore().List()
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range list {
					if c.Name == wantName {
						return
					}
				}
				t.Fatalf("phase %s did not persist client cert %q: %+v", phase, wantName, list)
			},
			checkAck: func(t *testing.T, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("decode ack: %v (%s)", err, body)
				}
				savedPath, _ := raw["mtlsSaved"].(string)
				if len(raw) != 2 || raw["saved"] != true || !strings.Contains(savedPath, "magpie-ack-dev") {
					t.Fatalf("mtls/issue ack = %s, want saved + mtlsSaved only", body)
				}
			},
			checkFull: func(t *testing.T, phase string, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("phase %s decode raw: %v (%s)", phase, err, body)
				}
				if _, hasSaved := raw["saved"]; hasSaved {
					t.Fatalf("phase %s full reply leaked saved key: %s", phase, body)
				}
				var got settingsJSON
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatalf("phase %s decode full: %v (%s)", phase, err, body)
				}
				wantName := phase + "-dev"
				found := false
				for _, c := range got.MTLSCerts {
					if c.Name == wantName {
						found = true
						break
					}
				}
				if !found || !strings.Contains(got.MTLSSaved, "magpie-"+wantName) {
					t.Fatalf("phase %s full reply = %s, want issued cert %q + mtlsSaved", phase, body, wantName)
				}
			},
		},
		{
			name: "port",
			path: "/api/settings/port",
			body: func(phase string) string {
				if phase == "canceled" || phase == "web" {
					return `{"port":3425}`
				}
				return `{"port":0}`
			},
			checkSaved: func(t *testing.T, phase string) {
				wantPort := 0
				if phase == "canceled" || phase == "web" {
					wantPort = settings.DefaultPort
				}
				if got := settings.Load().Port; got != wantPort {
					t.Fatalf("phase %s persisted port = %d, want %d", phase, got, wantPort)
				}
			},
			checkAck: func(t *testing.T, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("decode ack: %v (%s)", err, body)
				}
				if _, hasSettings := raw["settings"]; hasSettings || len(raw) != 2 || raw["saved"] != true {
					t.Fatalf("port ack = %s, want saved + port without settings", body)
				}
				var got struct {
					Saved bool     `json:"saved"`
					Port  portJSON `json:"port"`
				}
				if err := json.Unmarshal(body, &got); err != nil || !got.Saved || got.Port.Port != settings.DefaultPort {
					t.Fatalf("port ack payload = %s, want saved + port %d", body, settings.DefaultPort)
				}
			},
			checkFull: func(t *testing.T, phase string, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("phase %s decode raw: %v (%s)", phase, err, body)
				}
				if _, hasSaved := raw["saved"]; hasSaved || len(raw) != 2 {
					t.Fatalf("phase %s full reply = %s, want settings + port only", phase, body)
				}
				var got struct {
					Settings settingsJSON `json:"settings"`
					Port     portJSON     `json:"port"`
				}
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatalf("phase %s decode full: %v (%s)", phase, err, body)
				}
				wantPort := 0
				if phase == "web" {
					wantPort = settings.DefaultPort
				}
				if got.Port.Port != settings.DefaultPort || got.Settings.Port != wantPort {
					t.Fatalf("phase %s full reply = %s, want port=%d settings.port=%d", phase, body, settings.DefaultPort, wantPort)
				}
			},
		},
		{
			name: "search-keys",
			path: "/api/settings/search-keys",
			setup: func(t *testing.T, _ string) {
				if err := provider.SetSearchAPI(provider.SearchAPI{Vendor: "tavily", Key: "tvly-seed"}); err != nil {
					t.Fatal(err)
				}
			},
			body: func(phase string) string {
				return `{"vendor":"tavily","add":"tvly-seed\ntvly-` + phase + `"}`
			},
			checkSaved: func(t *testing.T, phase string) {
				wantKeys := map[string]int{"canceled": 2, "ack": 3, "web": 4, "desktop": 5}[phase]
				gotKeys := 0
				for _, a := range provider.StoredSearchAPIs() {
					if a.Vendor == "tavily" {
						gotKeys = len(a.Keys())
					}
				}
				if gotKeys != wantKeys {
					t.Fatalf("phase %s persisted %d tavily keys, want %d", phase, gotKeys, wantKeys)
				}
			},
			checkAck: func(t *testing.T, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("decode ack: %v (%s)", err, body)
				}
				if _, hasSettings := raw["settings"]; hasSettings || len(raw) != 3 || raw["saved"] != true {
					t.Fatalf("search-keys ack = %s, want saved + added + had without settings", body)
				}
				var got struct {
					Saved      bool `json:"saved"`
					Added, Had int
				}
				if err := json.Unmarshal(body, &got); err != nil || !got.Saved || got.Added != 1 || got.Had != 1 {
					t.Fatalf("search-keys ack payload = %s, want saved + added=1 had=1", body)
				}
			},
			checkFull: func(t *testing.T, phase string, body []byte) {
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("phase %s decode raw: %v (%s)", phase, err, body)
				}
				if _, hasSaved := raw["saved"]; hasSaved || len(raw) != 3 {
					t.Fatalf("phase %s full reply = %s, want settings + added + had only", phase, body)
				}
				var got struct {
					Settings   settingsJSON `json:"settings"`
					Added, Had int
				}
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatalf("phase %s decode full: %v (%s)", phase, err, body)
				}
				wantKeys := map[string]int{"web": 4, "desktop": 5}[phase]
				gotKeys := 0
				for _, a := range got.Settings.SearchAPIs {
					if a.Vendor == "tavily" {
						gotKeys = a.Keys
					}
				}
				if got.Added != 1 || got.Had != 1 || gotKeys != wantKeys {
					t.Fatalf("phase %s full reply = %s, want added=1 had=1 keys=%d", phase, body, wantKeys)
				}
			},
		},
	}

	const env = "WEBKIT_DISABLE_COMPOSITING_MODE=0"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := sandboxHome(t)
			t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
			t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
			t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
			t.Setenv("MAGPIE_PLUGIN_MARKET", "off")
			t.Setenv("MAGPIE_ADDR", "")
			t.Setenv("CODEX_HOME", "")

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
			if tc.setup != nil {
				tc.setup(t, home)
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
			oldRun := webkitRun
			webkitRun = &webkitRunInfo{Auto: false, GPU: true, User: []string{env}}
			t.Cleanup(func() { webkitRun = oldRun })

			desktop := Handler(folderOnly{}, nil)
			browser := Handler(appWebHost{webHost{}, nil}, nil)

			// 1. Canceled request skips response body and auto-picks settlement while keeping persisted state.
			reqCtx, cancel := context.WithCancel(t.Context())
			loginState = func() autostart.State {
				loginState = previousLogin
				cancel()
				return autostart.Off
			}
			canceled := do(desktop, httptest.NewRequestWithContext(reqCtx, http.MethodPost, tc.path, strings.NewReader(tc.body("canceled"))))
			if canceled.Body.Len() != 0 {
				t.Fatalf("canceled POST %s wrote body %q", tc.path, canceled.Body.String())
			}
			tc.checkSaved(t, "canceled")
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
				t.Fatalf("canceled POST %s settled auto-picks: %+v", tc.path, picks)
			}

			// 2. Unavailable account authority returns the specialized acknowledgment without publishing an unchecked snapshot.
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
			ackReply := do(desktop, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body("ack"))))
			if ackReply.Code != http.StatusOK {
				t.Fatalf("POST %s without account authority = %d %s, want 200", tc.path, ackReply.Code, ackReply.Body)
			}
			tc.checkSaved(t, "ack")
			tc.checkAck(t, ackReply.Body.Bytes())
			picksRaw, err = os.ReadFile(picksPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(picksRaw, &picks); err != nil {
				t.Fatal(err)
			}
			if picks.Search != "" {
				t.Fatalf("unavailable-authority POST %s settled auto-picks: %+v", tc.path, picks)
			}
			if err := os.Remove(private); err != nil {
				t.Fatal(err)
			}

			// 3. Browser responses omit desktop GPU settings while desktop responses keep them.
			gpuOn := true
			cur := settings.Load()
			cur.GPURendering = &gpuOn
			if err := settings.Save(cur); err != nil {
				t.Fatal(err)
			}
			webReply := do(browser, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body("web"))))
			if webReply.Code != http.StatusOK {
				t.Fatalf("browser POST %s: %d %s", tc.path, webReply.Code, webReply.Body)
			}
			tc.checkSaved(t, "web")
			tc.checkFull(t, "web", webReply.Body.Bytes())
			if strings.Contains(webReply.Body.String(), env) || strings.Contains(webReply.Body.String(), `"gpuRendering"`) {
				t.Fatalf("browser POST %s exposed desktop GPU settings: %s", tc.path, webReply.Body)
			}
			deskReply := do(desktop, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body("desktop"))))
			if deskReply.Code != http.StatusOK {
				t.Fatalf("desktop POST %s: %d %s", tc.path, deskReply.Code, deskReply.Body)
			}
			tc.checkSaved(t, "desktop")
			tc.checkFull(t, "desktop", deskReply.Body.Bytes())
			if !strings.Contains(deskReply.Body.String(), env) || !strings.Contains(deskReply.Body.String(), `"gpuRendering":true`) {
				t.Fatalf("desktop POST %s omitted desktop GPU settings: %s", tc.path, deskReply.Body)
			}
		})
	}
}

// The tray panel's newest artifacts hidden from the section's menu stay
// hidden through a save of the Settings page, which never sends it, and
// Settings › General's Show brings them back (Phoen1xCode on Discord).
// The answer is the settings, so the page that asked draws from it.
func TestPanelArtHidden(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(h, ".cache"))
	post := func(path, body string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		Handler(nil, nil).ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	if settings.Load().PanelArtHidden {
		t.Fatal("hidden before anyone hid it")
	}
	if body := post("/api/settings/panel-art", `{"hidden":true}`); !strings.Contains(body, `"panelArtHidden":true`) {
		t.Fatalf("the answer doesn't say it is hidden: %s", body)
	}
	if !settings.Load().PanelArtHidden {
		t.Fatal("not kept hidden")
	}
	post("/api/settings", `{"theme":"dark"}`)
	if s := settings.Load(); !s.PanelArtHidden || s.Theme != "dark" {
		t.Fatalf("after a save of the Settings page: hidden %v theme %q", s.PanelArtHidden, s.Theme)
	}
	if body := post("/api/settings/panel-art", `{"hidden":false}`); strings.Contains(body, `"panelArtHidden"`) {
		t.Fatalf("still said hidden: %s", body)
	}
	if s := settings.Load(); s.PanelArtHidden || s.Theme != "dark" {
		t.Fatalf("shown again: hidden %v theme %q", s.PanelArtHidden, s.Theme)
	}
}
