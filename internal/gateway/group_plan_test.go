package gateway

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/routes"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/usage"
)

// planTrio saves three keys, one model each, for a group editor's preview
// to plan over.
func planTrio(t *testing.T) {
	t.Helper()
	fresh(t)
	for _, id := range []string{"pa", "pb", "pc"} {
		if err := provider.Save(provider.Provider{ID: id, Name: strings.ToUpper(id), Key: "k-" + id, Chat: "http://127.0.0.1:1/v1", Models: []string{"m"}}); err != nil {
			t.Fatal(err)
		}
	}
}

func planOrder(p GroupPlan) string {
	var ids []string
	for _, r := range p.Rows {
		ids = append(ids, r.Provider)
	}
	return strings.Join(ids, " ")
}

// A group editor's preview (humorce on Discord) shows the order the next
// request would get, and moves nothing: shown again and again it is the
// same, and the request after it goes where it showed, turn after turn.
func TestGroupPlanIsTheNextRequestsOrder(t *testing.T) {
	planTrio(t)
	catalog := routes.NewCatalog()
	t.Cleanup(catalog.RegisterRotation())
	s := &Server{strategyCatalog: catalog}
	for _, routing := range []string{provider.Rotate, provider.Weighted} {
		g := provider.Group{ID: "trio-" + routing, Name: "Trio", Members: []string{"pa/m", "pb/m", "pc/m"}, Routing: routing,
			Weights: map[string]int{"pa/m": 2}}
		var firsts []string
		for range 4 {
			shown := s.PlanGroup(t.Context(), g)
			if again := planOrder(s.PlanGroup(t.Context(), g)); again != planOrder(shown) {
				t.Fatalf("%s: shown again, %q then %q: the preview moved the turn", routing, planOrder(shown), again)
			}
			cs, _ := s.planGroup(g, provider.MembersOf(g), provider.Chat)
			var went []string
			for _, c := range cs {
				went = append(went, c.p.ID)
			}
			if strings.Join(went, " ") != planOrder(shown) {
				t.Fatalf("%s: shown %q, the request went %q", routing, planOrder(shown), strings.Join(went, " "))
			}
			if shown.Rows[0].Member != shown.Rows[0].Provider+"/m" {
				t.Fatalf("%s: member %q", routing, shown.Rows[0].Member)
			}
			firsts = append(firsts, went[0])
		}
		if routing == provider.Rotate && strings.Join(firsts, " ") != "pa pb pc pa" {
			t.Fatalf("rotate's turns: %v", firsts)
		}
		if routing == provider.Weighted {
			share := map[string]float64{}
			for _, r := range s.PlanGroup(t.Context(), g).Rows {
				share[r.Member] = r.Share
			}
			if share["pa/m"] != 0.5 || share["pb/m"] != 0.25 || share["pc/m"] != 0.25 {
				t.Fatalf("weight shares 2:1:1: %v", share)
			}
		}
	}
}

func TestGroupPlanFiltersRootHeldSeatsAndTheirCaps(t *testing.T) {
	fresh(t)
	set := settings.Load()
	set.ModelPrices = map[string]settings.ModelPrice{
		"relay/m": {Input: new(1.0), Output: new(1.0), CacheRead: new(0.0), CacheWrite: new(0.0)},
	}
	if err := settings.Save(set); err != nil {
		t.Fatal(err)
	}
	allowed, capped := provider.KeyID("sk-allowed"), provider.KeyID("sk-capped")
	hiddenCap := provider.KeyID("sk-hidden-cap")
	now := time.Now()
	limit := provider.SpendCap{USD: 5, Period: provider.SpendTotal, Since: now.Add(-time.Hour)}
	if err := provider.Save(provider.Provider{
		ID: "relay", Name: "Relay", Chat: "http://127.0.0.1:1/v1", Models: []string{"m"},
		Key: "sk-allowed", Keys: []provider.KeyAccount{{Key: "sk-hidden"}, {Key: "sk-capped"}, {Key: "sk-hidden-cap"}},
		KeySpendCaps: map[string]provider.SpendCap{capped: limit, hiddenCap: limit},
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{capped, hiddenCap} {
		usage.Append(usage.Record{Time: now.Add(-time.Minute), Agent: "codex", Provider: "relay",
			Model: "m", ProviderKeyID: id, Input: 6e6, Status: 200})
	}
	s := &Server{strategyCatalog: routes.NewCatalog()}
	g := provider.Group{ID: "draft", Name: "Draft", Members: []string{"relay/m"}, Routing: provider.Ordered}
	if open := s.PlanGroup(t.Context(), g); len(open.Rows) != 2 || len(open.Out) != 2 {
		t.Fatalf("unrestricted fixture should have two ready and two capped seats: %+v", open)
	}
	g.Accounts = []string{"relay/" + allowed, "relay/" + capped}
	got := s.PlanGroup(t.Context(), g)
	if len(got.Rows) != 1 || got.Rows[0].ID != "relay#"+allowed ||
		len(got.Out) != 1 || got.Out[0].ID != "relay#"+capped || got.Out[0].Capped == 0 {
		t.Fatalf("root account hold exposed a held key or its spending: %+v", got)
	}
}

func TestGroupPlanOmitsWeightSharesWhenRootHoldFiltersARound(t *testing.T) {
	planTrio(t)
	p, err := provider.Find("pa")
	if err != nil {
		t.Fatal(err)
	}
	const disabled = "k-pa-disabled"
	p.Keys = []provider.KeyAccount{{Key: disabled, Off: true}}
	if err := provider.Save(*p); err != nil {
		t.Fatal(err)
	}
	catalog := routes.NewCatalog()
	t.Cleanup(catalog.RegisterRotation())
	s := &Server{strategyCatalog: catalog}
	g := provider.Group{ID: "draft", Members: []string{"pa/m", "pb/m", "pc/m"},
		Routing: provider.Weighted, Accounts: []string{"pa/" + provider.KeyID(disabled)}}
	preview := s.PlanGroup(t.Context(), g)
	if planOrder(preview) != "pb pc" {
		t.Fatalf("preview with a held first member: %+v", preview)
	}

	// The weighted round includes pa. Its turn falls through to pb,
	// which also has a turn of its own.
	who := (access.Identity{}).HeldToGroup(g.ID, g.Accounts)
	members := provider.MembersOf(g)
	var firsts []string
	for range 3 {
		cs, pl := s.planGroup(g, members, provider.Chat)
		allowed, _, _ := allowedCandidates(t.Context(), who, cs, pl, nil)
		if len(allowed) == 0 {
			t.Fatal("no candidate passed the root hold")
		}
		firsts = append(firsts, allowed[0].p.ID)
	}
	if wanted := []string{"pb", "pb", "pc"}; !slices.Equal(firsts, wanted) {
		t.Fatalf("serving turns %v, want %v", firsts, wanted)
	}
	for _, row := range preview.Rows {
		if row.Share != 0 {
			t.Fatalf("preview reported a share after filtering a weighted round: %+v", preview)
		}
	}
}

func TestGroupPlanUsesOnlyCachedRemoteAccountHoldSupport(t *testing.T) {
	fresh(t)
	var reads atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != provider.RemoteAccountsPath {
			http.NotFound(w, r)
			return
		}
		reads.Add(1)
		w.Header().Set(provider.RemoteHoldsHeader, "1")
		_, _ = w.Write([]byte(`{"data":[{"provider":"vendor","id":"allowed"}]}`))
	}))
	t.Cleanup(remote.Close)
	if err := provider.Save(provider.Provider{
		ID: "office", Name: "Office", Preset: provider.RemoteMagpiePreset,
		Chat: remote.URL, Key: "sk-fixture", Models: []string{"vendor/m"},
	}); err != nil {
		t.Fatal(err)
	}
	s := &Server{strategyCatalog: routes.NewCatalog()}
	g := provider.Group{ID: "draft", Members: []string{"office/vendor/m"},
		Accounts: []string{"office/vendor/allowed"}, Routing: provider.Ordered}
	cold := s.PlanGroup(t.Context(), g)
	if reads.Load() != 0 || len(cold.Rows) != 0 || len(cold.Out) != 0 {
		t.Fatalf("cold preview used a remote account hold without cached evidence: %+v, reads=%d", cold, reads.Load())
	}
	p, err := provider.Find("office")
	if err != nil {
		t.Fatal(err)
	}
	if _, holds, err := provider.RemoteAccounts(t.Context(), *p); err != nil || !holds {
		t.Fatalf("prepare remote account hold evidence: holds=%v, err=%v", holds, err)
	}
	warm := s.PlanGroup(t.Context(), g)
	if reads.Load() != 1 || planOrder(warm) != "office" {
		t.Fatalf("preview missed cached remote account hold support: %+v, reads=%d", warm, reads.Load())
	}
}

func TestGroupPlanAdvancesRepeatedPoolsOnlyWithinThePreview(t *testing.T) {
	fresh(t)
	const id = "relay"
	a, b, c := "sk-first", "sk-second", "sk-third"
	if err := provider.Save(provider.Provider{
		ID: id, Name: "Relay", Chat: "http://127.0.0.1:1/v1", Models: []string{"one", "two"},
		Key: a, Keys: []provider.KeyAccount{{Key: b}, {Key: c}}, Routing: provider.Rotate,
	}); err != nil {
		t.Fatal(err)
	}
	catalog := routes.NewCatalog()
	t.Cleanup(catalog.RegisterRotation())
	s := &Server{strategyCatalog: catalog}
	g := provider.Group{ID: "draft", Members: []string{"relay/one", "relay/two"}, Routing: provider.Ordered}
	want := []string{a, b, c, b, c, a}
	wantIDs := make([]string, 0, len(want))
	for _, key := range want {
		wantIDs = append(wantIDs, id+"#"+provider.KeyID(key))
	}
	for range 2 {
		p := s.PlanGroup(t.Context(), g)
		var shown []string
		for _, row := range p.Rows {
			shown = append(shown, row.ID)
		}
		if !slices.Equal(shown, wantIDs) {
			t.Fatalf("preview of two rotations on one pool = %v, want %v", shown, wantIDs)
		}
	}
	cs, _ := s.planGroup(g, provider.MembersOf(g), provider.Chat)
	var actual []string
	for _, c := range cs {
		actual = append(actual, c.p.Key)
	}
	if !slices.Equal(actual, want) {
		t.Fatalf("preview advanced the live pool: %v, want %v", actual, want)
	}
}

func TestGroupPlanMarksUnavailableGatewayState(t *testing.T) {
	planTrio(t)
	g := provider.Group{ID: "draft", Members: []string{"pa/m"}, Routing: provider.Ordered}
	var absent *Server
	if got := absent.PlanGroup(t.Context(), g); !got.Approximate || len(got.Rows) != 1 {
		t.Fatalf("preview without a serving gateway: %+v", got)
	}
	present := &Server{strategyCatalog: routes.NewCatalog()}
	if got := present.PlanGroup(t.Context(), g); got.Approximate || len(got.Rows) != 1 {
		t.Fatalf("preview with a serving gateway: %+v", got)
	}
}

// What else decides is said, not made up: the request's length (Small
// context first), the member picked (Manual), a plugin's routing — which
// isn't run for a preview, as it may keep state of its own.
func TestGroupPlanSaysWhatDecides(t *testing.T) {
	planTrio(t)
	members := []string{"pa/m", "pb/m", "pc/m"}
	catalog := routes.NewCatalog()
	t.Cleanup(catalog.RegisterRotation())
	s := &Server{strategyCatalog: catalog}
	plan := func(g provider.Group) GroupPlan { return s.PlanGroup(t.Context(), g) }

	if got := plan(provider.Group{ID: "fit", Members: members, Routing: provider.SmallFirst}); got.Depends != "fit" || len(got.Rows) != 3 {
		t.Fatalf("fit: %+v", got)
	}
	got := plan(provider.Group{ID: "man", Members: members, Routing: provider.Manual, Pick: "pb/m"})
	if got.Depends != "manual" || planOrder(got) != "pb" {
		t.Fatalf("manual: %q %+v", got.Depends, got.Rows)
	}

	asked := 0
	strategy := routes.Strategy{Order: func(pool string, seats []routes.Seat) []int {
		asked++
		out := make([]int, len(seats))
		for i := range out {
			out[i] = len(seats) - 1 - i
		}
		return out
	}}
	s.strategyCatalog = catalog.WithSource(routes.Source{Find: func(id string) (routes.Strategy, bool) {
		return strategy, id == "planplug/rev"
	}})
	got = plan(provider.Group{ID: "plug", Members: members, Routing: "planplug/rev"})
	if got.Depends != "plugin" || planOrder(got) != "pa pb pc" || asked != 0 {
		t.Fatalf("plugin: %q %q, its strategy asked %d times", got.Depends, planOrder(got), asked)
	}
	if got := plan(provider.Group{ID: "ord", Members: members, Routing: provider.Ordered}); got.Depends != "" || planOrder(got) != "pa pb pc" {
		t.Fatalf("in order: %+v", got)
	}
	t.Cleanup(catalog.Register(routes.Option{ID: provider.Weighted}, strategy))
	got = plan(provider.Group{ID: "weights", Members: members, Routing: provider.Weighted})
	if got.Depends != "plugin" || got.Routing != provider.Ordered || planOrder(got) != "pa pb pc" || asked != 0 {
		t.Fatalf("weighted override ran or leaked its facts: %+v, calls=%d", got, asked)
	}
	for _, row := range got.Rows {
		if row.Share != 0 || row.Turn {
			t.Fatalf("weighted override produced a built-in routing fact: %+v", row)
		}
	}
}

func TestGroupPlanReportsNestedPluginAlongsideManualPick(t *testing.T) {
	planTrio(t)
	const strategy = "planplug/rev"
	if err := provider.SaveGroup(provider.Group{
		ID: "inner", Name: "Inner", Members: []string{"pa/m", "pb/m"}, Routing: strategy,
	}); err != nil {
		t.Fatal(err)
	}
	catalog := routes.NewCatalog()
	t.Cleanup(catalog.RegisterRotation())
	calls := 0
	t.Cleanup(catalog.Register(routes.Option{ID: strategy}, routes.Strategy{Order: func(string, []routes.Seat) []int {
		calls++
		return []int{1, 0}
	}}))
	s := &Server{strategyCatalog: catalog}
	g := provider.Group{ID: "outer", Members: []string{"group/inner", "pc/m"}, Routing: provider.Manual, Pick: "group/inner"}
	got := s.PlanGroup(t.Context(), g)
	if got.Depends != "manual" || !got.PluginOrder || calls != 0 || planOrder(got) != "pa pb" {
		t.Fatalf("nested plugin dependency: %+v, strategy ran %d times", got, calls)
	}
	g.Routing = provider.Ordered
	got = s.PlanGroup(t.Context(), g)
	if got.Depends != "plugin" || got.PluginOrder || calls != 0 || planOrder(got) != "pa pb pc" {
		t.Fatalf("nested plugin under a static order: %+v, strategy ran %d times", got, calls)
	}
}

// Cheapest first shows each member's price, the cheapest first.
func TestGroupPlanCheapest(t *testing.T) {
	planTrio(t)
	f := func(v float64) *float64 { return &v }
	if err := settings.Save(settings.Settings{ModelPrices: map[string]settings.ModelPrice{
		"pa/m": {Input: f(3), Output: f(15), CacheRead: f(0.3), CacheWrite: f(0)},
		"pb/m": {Input: f(0.5), Output: f(1), CacheRead: f(0.05), CacheWrite: f(0)},
		"pc/m": {Input: f(1), Output: f(4), CacheRead: f(0.1), CacheWrite: f(0)},
	}}); err != nil {
		t.Fatal(err)
	}
	catalog := routes.NewCatalog()
	t.Cleanup(catalog.RegisterRotation())
	s := &Server{strategyCatalog: catalog}
	got := s.PlanGroup(t.Context(), provider.Group{ID: "cheap", Members: []string{"pa/m", "pb/m", "pc/m"}, Routing: provider.Cheapest})
	if planOrder(got) != "pb pc pa" {
		t.Fatalf("cheapest: %q", planOrder(got))
	}
	if p := got.Rows[0].Price; p == nil || p.Input != 0.5 || p.Output != 1 {
		t.Fatalf("price: %+v", got.Rows[0].Price)
	}
	if slices.ContainsFunc(got.Rows, func(r PlanRow) bool { return r.Price == nil }) {
		t.Fatalf("a row without its price: %+v", got.Rows)
	}
}
