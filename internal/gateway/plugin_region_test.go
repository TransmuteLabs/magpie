package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

// Kiro lists by where it is asked from: from China, no Claude model. A
// relist made while ajyxqo8's VPN was off set the Claude pick aside, and
// with the VPN on again Claude Code was refused "unknown model" until the
// models were fetched by hand (Discord). A request for a model the
// plugin's list left out now has the list read again, through the
// plugin's models hook, and is served once the vendor lists it; while it
// still doesn't, the list isn't read again for every request.
func TestPluginListReadAgainForALeftModel(t *testing.T) {
	dir := t.TempDir()
	region := filepath.Join(dir, "region")
	asks := filepath.Join(dir, "asks")
	at := func(r string) {
		t.Helper()
		if err := os.WriteFile(region, []byte(r), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	at("us")
	t.Setenv("FAKE_REGION", region)
	t.Setenv("FAKE_MODELS_LOG", asks)
	var served atomic.Int64
	pid := besideFake(t, "regionco", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		served.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, anthropicSSE("hi"))
	}))
	if err := provider.Save(provider.Provider{ID: pid, Models: []string{"fake-claude", "fake-1"}}); err != nil {
		t.Fatal(err)
	}
	p, err := provider.Find(pid)
	if err != nil {
		t.Fatal(err)
	}
	accounts := p.AccountIDs()
	if len(accounts) != 1 {
		t.Fatalf("expected one fixture account, got %d", len(accounts))
	}
	member := pid + "/fake-claude"
	for _, group := range []provider.Group{
		{ID: "catalog-held", Name: "Catalog held", Members: []string{member}, Accounts: []string{pid + "/" + accounts[0].ID}},
		{ID: "catalog-pinned", Name: "Catalog pinned", Members: []string{provider.WithMemberAccount(member, accounts[0].ID)}},
		{ID: "catalog-nested", Name: "Catalog nested", Members: []string{member, "group/catalog-held"}},
		{ID: "catalog-disabled", Name: "Catalog disabled", Members: []string{member}, Accounts: []string{pid + "/" + accounts[0].ID}, Former: []string{"catalog-former"}, Disabled: true},
		{ID: "catalog-open", Name: "Catalog open", Members: []string{member}},
	} {
		if err := provider.SaveGroup(group); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(path, model string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		body := `{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("anthropic-version", "2023-06-01")
		New().Handler().ServeHTTP(rec, req)
		return rec
	}
	hooked := func() int {
		b, _ := os.ReadFile(asks)
		return strings.Count(string(b), "asked ")
	}
	refetch := func() {
		t.Helper()
		p, err := provider.Find(pid)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, _, err := p.Refetch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if rec := ask("/v1/messages", "fake-claude"); rec.Code != 200 {
		t.Fatalf("before the list shrank: %d %s", rec.Code, rec.Body)
	}

	// the VPN off: the list read from China leaves Claude out
	at("cn")
	refetch()
	if p, _ := provider.Find(pid); !slices.Equal(p.Delisted, []string{"fake-claude"}) {
		t.Fatalf("picks %v, set aside %v", p.Models, p.Delisted)
	}
	noGroupRelist := func(t *testing.T, model string) {
		t.Helper()
		for _, route := range []struct{ name, path string }{
			{"inference", "/v1/messages"},
			{"count_tokens", "/v1/messages/count_tokens"},
		} {
			t.Run(model+"/"+route.name, func(t *testing.T) {
				provider.MissingReadSoonForTest(pid)
				before := hooked()
				ask(route.path, model)
				if got := hooked() - before; got != 0 {
					t.Fatalf("unavailable or account-scoped group triggered %d catalog reads, want 0", got)
				}
			})
		}
	}
	for _, model := range []string{"group/catalog-held", "group/catalog-pinned", "group/catalog-nested"} {
		if _, members, ok := provider.FindGroup(model); !ok || len(members) != 0 {
			t.Fatalf("expected %s to have a saved route and no live member", model)
		}
		noGroupRelist(t, model)
	}
	noGroupRelist(t, "group/catalog-disabled")
	noGroupRelist(t, "group/catalog-former:high")
	t.Run("groups-off", func(t *testing.T) {
		withoutGroups(t)
		noGroupRelist(t, "group/catalog-held")
		noGroupRelist(t, "group/catalog-open")
	})
	for _, model := range []string{"group/catalog-open", "group/" + provider.AutoGroupID("fake-claude")} {
		provider.MissingReadSoonForTest(pid)
		before := hooked()
		rec := ask("/v1/messages", model)
		if got := hooked() - before; got != 1 {
			t.Fatalf("%s triggered %d catalog reads, want 1 (%d %s)", model, got, rec.Code, rec.Body)
		}
	}
	provider.MissingReadSoonForTest(pid)
	n := served.Load()
	before := hooked()
	if rec := ask("/v1/messages", "fake-claude"); rec.Code != 404 {
		t.Fatalf("served while the list leaves it out: %d %s", rec.Code, rec.Body)
	}
	if hooked() != before+1 {
		t.Fatalf("the models hook was asked %d times for a left model, want 1", hooked()-before)
	}
	// still out: not read again within its gap
	if rec := ask("/v1/messages", "fake-claude"); rec.Code != 404 || hooked() != before+1 {
		t.Fatalf("%d, the hook asked %d times", rec.Code, hooked()-before)
	}

	// the VPN on again: the list read for the request has it, and it is
	// served
	at("us")
	provider.MissingReadSoonForTest(pid)
	if rec := ask("/v1/messages", "fake-claude"); rec.Code != 200 {
		t.Fatalf("after the VPN came back: %d %s", rec.Code, rec.Body)
	}
	if served.Load() != n+1 || hooked() != before+2 {
		t.Fatalf("the vendor served %d, the hook asked %d times", served.Load()-n, hooked()-before)
	}
	if p, _ := provider.Find(pid); !slices.Contains(p.Models, "fake-claude") || len(p.Delisted) != 0 {
		t.Fatalf("the pick didn't come back: picks %v, set aside %v", p.Models, p.Delisted)
	}

	// Claude Code counts tokens before it asks: the count reads the list
	// again too
	at("cn")
	refetch()
	at("us")
	provider.MissingReadSoonForTest(pid)
	before = hooked()
	rec := ask("/v1/messages/count_tokens", "fake-claude")
	if hooked() != before+1 {
		t.Fatalf("count_tokens: the models hook was asked %d times, want 1 (%d %s)", hooked()-before, rec.Code, rec.Body)
	}
	if p, _ := provider.Find(pid); !slices.Contains(p.Models, "fake-claude") {
		t.Fatalf("count_tokens: the pick didn't come back: picks %v, set aside %v", p.Models, p.Delisted)
	}
}
