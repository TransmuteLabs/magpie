package library

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/yetone/magpie/internal/gateway"
)

func TestCanonicalMCPPathClassification(t *testing.T) {
	cases := []struct {
		name         string
		server       Server
		settings     bool
		hereOnly     bool
		keepsSession bool
		router       bool
		bridge       bool
		routerHeader bool
	}{
		{
			name:     "settings double slash",
			server:   Server{Name: "s1", Transport: "http", URL: "http://127.0.0.1:3425//mcp/magpie/settings"},
			settings: true, hereOnly: true,
		},
		{
			name:     "settings dot segment",
			server:   Server{Name: "s2", Transport: "http", URL: "http://127.0.0.1:3425/mcp/magpie/./settings"},
			settings: true, hereOnly: true,
		},
		{
			name:     "settings parent segment",
			server:   Server{Name: "s3", Transport: "http", URL: "http://127.0.0.1:3425/mcp/magpie/x/../settings"},
			settings: true, hereOnly: true,
		},
		{
			name:     "settings trailing slash",
			server:   Server{Name: "s4", Transport: "http", URL: "http://127.0.0.1:3425/mcp/magpie/settings/"},
			settings: true, hereOnly: true,
		},
		{
			name:     "settings percent encoded",
			server:   Server{Name: "s5", Transport: "http", URL: "http://127.0.0.1:3425/%6dcp/magpie/%2fsettings"},
			settings: true, hereOnly: true,
		},
		{
			name:     "memory dot segment",
			server:   Server{Name: "m1", Transport: "http", URL: "http://127.0.0.1:3425/mcp/magpie/./memory"},
			hereOnly: true,
		},
		{
			name:     "sessions double slash",
			server:   Server{Name: "ses1", Transport: "http", URL: "http://127.0.0.1:3425//mcp/magpie/sessions"},
			hereOnly: true,
		},
		{
			name:     "image parent segment",
			server:   Server{Name: "img1", Transport: "http", URL: "http://127.0.0.1:3425/mcp/magpie/a/../image"},
			hereOnly: true,
		},
		{
			name:     "browser trailing slash",
			server:   Server{Name: "br1", Transport: "http", URL: "http://127.0.0.1:3425/mcp/magpie/browser/"},
			hereOnly: true,
		},
		{
			name:     "hub double slash",
			server:   Server{Name: "h1", Transport: "http", URL: "http://peer.example:3425//mcp/magpie/hub"},
			hereOnly: true, keepsSession: true, router: true, bridge: true, routerHeader: true,
		},
		{
			name:     "hub dot segment with agent",
			server:   Server{Name: "h2", Transport: "http", URL: "http://peer.example:3425/mcp/magpie/./hub/claude"},
			hereOnly: true, keepsSession: true, router: true, bridge: true, routerHeader: true,
		},
		{
			name:     "hub trailing slash",
			server:   Server{Name: "h3", Transport: "http", URL: "http://peer.example:3425/mcp/magpie/hub/"},
			hereOnly: true, keepsSession: true, router: true, bridge: true, routerHeader: true,
		},
		{
			name:     "hub sse transport",
			server:   Server{Name: "h4", Transport: "sse", URL: "http://peer.example:3425//mcp/magpie/hub"},
			hereOnly: true, keepsSession: true, router: false, bridge: true, routerHeader: true,
		},
		{
			name:   "hub lookalike prefix",
			server: Server{Name: "o1", Transport: "http", URL: "http://peer.example:3425/mcp/magpie/hub-other"},
		},
		{
			name:   "settings lookalike prefix",
			server: Server{Name: "o2", Transport: "http", URL: "http://127.0.0.1:3425/mcp/magpie/settings-other"},
		},
		{
			name:   "ordinary remote server",
			server: Server{Name: "o3", Transport: "http", URL: "https://mcp.example.com/v1/mcp"},
		},
		{
			name:   "plugin server stays non-hub",
			server: Server{Name: "p1", Plugin: "notes", Transport: "http", URL: "http://127.0.0.1:1//mcp/magpie/settings"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.server
			if got := isSettings(&s); got != tc.settings {
				t.Errorf("isSettings = %v, want %v", got, tc.settings)
			}
			if got := hereOnly(&s); got != tc.hereOnly {
				t.Errorf("hereOnly = %v, want %v", got, tc.hereOnly)
			}
			if got := keepsSession(&s); got != tc.keepsSession {
				t.Errorf("keepsSession = %v, want %v", got, tc.keepsSession)
			}
			if got := isRouter(&s); got != tc.router {
				t.Errorf("isRouter = %v, want %v", got, tc.router)
			}
			if got := hubBridge(&s); got != tc.bridge {
				t.Errorf("hubBridge = %v, want %v", got, tc.bridge)
			}
			hs := hubServerOf(&s)
			if hs.Settings != tc.settings || hs.HereOnly != tc.hereOnly || hs.Bridge != tc.bridge {
				t.Errorf("hubServerOf = %+v, want Settings=%v HereOnly=%v Bridge=%v", hs, tc.settings, tc.hereOnly, tc.bridge)
			}
			if tc.settings {
				if (gateway.HubVisitor{Held: true}).Gives(hs) || (gateway.HubVisitor{Away: true}).Gives(hs) || !(gateway.HubVisitor{}).Gives(hs) {
					t.Errorf("visitor policy mismatch for settings server %+v", hs)
				}
			}
			if tc.hereOnly {
				if (gateway.HubVisitor{Away: true}).Gives(hs) {
					t.Errorf("away visitor unexpectedly allowed for hereOnly server %+v", hs)
				}
			}
			hdr, bad := remoteHeaders(context.Background(), &s)
			if bad != nil {
				t.Fatalf("remoteHeaders returned error health: %+v", bad)
			}
			if got := hdr.Get(gateway.RouterHeader) != ""; got != tc.routerHeader {
				t.Errorf("RouterHeader present = %v, want %v", got, tc.routerHeader)
			}
		})
	}

	if !routerAt("http://peer.example:3425//mcp/magpie/./hub/claude", "http://peer.example:3425") {
		t.Error("routerAt missed non-canonical hub URL")
	}
	if routerAt("http://peer.example:3425/mcp/magpie/hub-other", "http://peer.example:3425") {
		t.Error("routerAt matched lookalike hub prefix")
	}
}

func TestCheckClientRedirectPolicy(t *testing.T) {
	req := func(raw string) *http.Request {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, raw, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", raw, err)
		}
		return r
	}

	allowed := [][2]string{
		{"https://mcp.example.com/v1", "https://mcp.example.com/v2"},
		{"http://mcp.example.com/mcp", "https://mcp.example.com/mcp"},
		{"http://127.0.0.1:3425//mcp/magpie/settings", "http://127.0.0.1:3425/mcp/magpie/settings"},
		{"http://peer.example:3425/mcp/magpie/hub", "http://peer.example:3425/mcp/magpie/hub/"},
	}
	for _, pair := range allowed {
		if err := checkClientRedirect(req(pair[1]), []*http.Request{req(pair[0])}); err != nil {
			t.Errorf("redirect %s -> %s unexpectedly blocked: %v", pair[0], pair[1], err)
		}
	}

	blocked := [][2]string{
		{"https://untrusted.example/mcp", "http://127.0.0.1:3425/mcp/magpie/settings"},
		{"https://untrusted.example/mcp", "http://127.0.0.1:3425/mcp/magpie/hub"},
		{"http://127.0.0.1:3425/other", "http://127.0.0.1:3425/mcp/magpie/settings"},
		{"http://127.0.0.1:3425/other", "http://127.0.0.1:3425//mcp/magpie/settings"},
		{"http://127.0.0.1:3425/other", "http://127.0.0.1:3425/mcp/magpie/./memory"},
		{"http://127.0.0.1:3425/other", "http://127.0.0.1:3425/mcp/magpie/sessions"},
		{"http://127.0.0.1:3425/other", "http://127.0.0.1:3425/mcp/magpie/image"},
		{"http://127.0.0.1:3425/other", "http://127.0.0.1:3425/mcp/magpie/browser"},
		{"http://127.0.0.1:3425/other", "http://127.0.0.1:3425/mcp/magpie/hub"},
		{"http://127.0.0.1:3425/mcp/magpie/image", "http://127.0.0.1:3425/mcp/magpie/settings"},
		{"http://127.0.0.1:3425/mcp/magpie/memory", "http://127.0.0.1:3425/mcp/magpie/sessions"},
		{"http://127.0.0.1:3425/mcp/magpie/hub", "http://127.0.0.1:3425/mcp/magpie/settings"},
		{"http://127.0.0.1:3425/mcp/magpie/hub/claude", "http://127.0.0.1:3425/mcp/magpie/hub/codex"},
	}
	for _, pair := range blocked {
		if err := checkClientRedirect(req(pair[1]), []*http.Request{req(pair[0])}); !errors.Is(err, http.ErrUseLastResponse) {
			t.Errorf("redirect %s -> %s = %v, want http.ErrUseLastResponse", pair[0], pair[1], err)
		}
	}

	via := make([]*http.Request, 10)
	for i := range via {
		via[i] = req("https://mcp.example.com/v1")
	}
	if err := checkClientRedirect(req("https://mcp.example.com/v2"), via); err == nil {
		t.Error("expected 10-hop redirect limit error")
	}
}

func TestManualRouterHubBridgeTwinFiltering(t *testing.T) {
	fs := &Server{Name: "fs", Transport: "stdio", Command: "npx", Args: []string{"fs"}}
	manualPeer := &Server{Name: "peer", Transport: "http", URL: "http://peer.example:3425//mcp/magpie/hub"}
	remoteBridge := &Server{Name: "home", Transport: "http", URL: "http://home.example:3425/mcp/magpie/hub", Bridge: "home-id"}
	ss := []*Server{fs, manualPeer, remoteBridge}

	if got := ownPrefixes(ss, nil, nil); !slices.Equal(got, []string{"fs__"}) {
		t.Fatalf("ownPrefixes = %v, want [fs__]", got)
	}

	lists := [][]gateway.HubTool{
		{{Server: "fs", Tool: "read"}},
		{{Server: "peer", Tool: "fs__read"}, {Server: "peer", Tool: "remote__search"}},
		{{Server: "home", Tool: "fs__read"}, {Server: "home", Tool: "peer__extra"}},
	}
	merged := mergeHubTools(ss, []bool{true, true, true}, lists, nil)
	var got []string
	for _, item := range merged {
		got = append(got, item.Server+"/"+item.Tool)
	}
	want := []string{"fs/read", "peer/remote__search", "home/peer__extra"}
	if !slices.Equal(got, want) {
		t.Fatalf("mergeHubTools = %v, want %v", got, want)
	}

	notes := hubNotes(ss, nil)
	if len(notes) != 3 || notes[0].Bridge || !notes[1].Bridge || !notes[2].Bridge {
		t.Fatalf("hubNotes Bridge flags = %+v, want [false true true]", notes)
	}
}
