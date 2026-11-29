package provider

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/catalog"
	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/plugin"
)

func relistOwnerProvider(id string, fellBack bool, models ...string) plugin.Provider {
	p := plugin.Provider{ID: id, Spec: "@x/opencode-" + id + "-auth", Name: id, NPM: "@ai-sdk/openai-compatible", FellBack: fellBack}
	for _, m := range models {
		p.Models = append(p.Models, plugin.Model{ID: m, Name: m, NPM: "@ai-sdk/openai-compatible"})
	}
	return p
}

func assertStoredPicks(t *testing.T, id string, wantModels, wantDelisted []string) {
	t.Helper()
	ps, err := Stored()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == id {
			if !slices.Equal(p.Models, wantModels) || !slices.Equal(p.Delisted, wantDelisted) {
				t.Fatalf("stored %q: models=%v delisted=%v, want models=%v delisted=%v", id, p.Models, p.Delisted, wantModels, wantDelisted)
			}
			return
		}
	}
	t.Fatalf("stored provider %q not found", id)
}

func TestPluginRelistPreservesSDKOwnedPicks(t *testing.T) {
	cases := []struct {
		name           string
		sourceID       string
		publicID       string
		customConflict bool
		rawOwners      []byte
		blocksNeighbor bool
	}{
		{
			name:      "active",
			sourceID:  "foo",
			publicID:  "foo",
			rawOwners: marshalMigrateSubscriptionOwner(t, "foo", "foo", "foo", "rev-1", true, false),
		},
		{
			name:      "pending",
			sourceID:  "foo",
			publicID:  "foo",
			rawOwners: marshalMigrateSubscriptionOwner(t, "foo", "foo", "foo", "rev-1", false, true),
		},
		{
			name:      "renamed_commandcode",
			sourceID:  "commandcode-plan",
			publicID:  "commandcode-plan",
			rawOwners: marshalMigrateSubscriptionOwner(t, "protocol-commandcode", "commandcode-native", "commandcode-plan", "rev-1", true, false),
		},
		{
			name:           "public_id_alias",
			sourceID:       "zap",
			publicID:       "zap-plugin",
			customConflict: true,
			rawOwners:      marshalMigrateSubscriptionOwner(t, "zap", "zap", "zap-plugin", "rev-1", true, false),
		},
		{
			name:           "corrupt",
			sourceID:       "foo",
			publicID:       "foo",
			rawOwners:      []byte("{corrupt"),
			blocksNeighbor: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claudeHome(t)
			t.Setenv("MAGPIE_BUN", "")
			ps := []Provider{
				{ID: tc.publicID, Models: []string{"m-keep", "m-gone"}, Delisted: []string{"m-back"}},
				{ID: "neighbor", Models: []string{"n-keep", "n-gone"}, Delisted: []string{"n-back"}},
			}
			if tc.customConflict {
				ps = append(ps, Provider{ID: tc.sourceID, Name: "Custom", Chat: "https://custom.example/v1", Key: "sk-custom"})
			}
			writeProviders(t, ps)
			writeMigrateSubscriptionOwners(t, tc.rawOwners)

			before := []plugin.Provider{
				relistOwnerProvider(tc.sourceID, false, "m-keep", "m-gone"),
				relistOwnerProvider("neighbor", false, "n-keep", "n-gone"),
			}
			now := []plugin.Provider{
				relistOwnerProvider(tc.sourceID, false, "m-keep", "m-back"),
				relistOwnerProvider("neighbor", false, "n-keep", "n-back"),
			}

			got := dropGonePluginPicks(before, now)
			if len(got[tc.publicID]) != 0 {
				t.Fatalf("protected provider %q reported dropped picks %v", tc.publicID, got[tc.publicID])
			}
			assertStoredPicks(t, tc.publicID, []string{"m-keep", "m-gone"}, []string{"m-back"})
			if tc.blocksNeighbor {
				if len(got) != 0 {
					t.Fatalf("corrupt ownership store still reported drops: %v", got)
				}
				assertStoredPicks(t, "neighbor", []string{"n-keep", "n-gone"}, []string{"n-back"})
				return
			}
			if !slices.Equal(got["neighbor"], []string{"n-gone"}) {
				t.Fatalf("neighbor dropped = %v, want [n-gone]", got["neighbor"])
			}
			assertStoredPicks(t, "neighbor", []string{"n-keep", "n-back"}, []string{"n-gone"})
		})
	}

	t.Run("rolled_back_resumes_relist", func(t *testing.T) {
		claudeHome(t)
		t.Setenv("MAGPIE_BUN", "")
		writeProviders(t, []Provider{{ID: "foo", Models: []string{"m-keep", "m-gone"}, Delisted: []string{"m-back"}}})
		writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "foo", "foo", "foo", "rev-1", false, false))

		before := []plugin.Provider{relistOwnerProvider("foo", false, "m-keep", "m-gone")}
		now := []plugin.Provider{relistOwnerProvider("foo", false, "m-keep", "m-back")}
		got := dropGonePluginPicks(before, now)
		if !slices.Equal(got["foo"], []string{"m-gone"}) {
			t.Fatalf("rolled back provider dropped = %v, want [m-gone]", got["foo"])
		}
		assertStoredPicks(t, "foo", []string{"m-keep", "m-back"}, []string{"m-gone"})
	})
}

func TestPluginRelistEntryPointsProtectSDKOwnedPicks(t *testing.T) {
	seed := func(t *testing.T) ([]plugin.Provider, []plugin.Provider) {
		t.Helper()
		claudeHome(t)
		t.Setenv("MAGPIE_BUN", "")
		fooSpec, barSpec := leftPlugins(t)
		writeProviders(t, []Provider{
			{ID: "foo", Models: []string{"m-keep", "m-gone"}, Delisted: []string{"m-back"}},
			{ID: "bar", Models: []string{"b-keep", "b-gone"}, Delisted: []string{"b-back"}},
		})
		writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "foo", "foo", "foo", "rev-1", true, false))
		before := []plugin.Provider{
			relistOwnerProvider("foo", false, "m-keep", "m-gone"),
			relistOwnerProvider("bar", false, "b-keep", "b-gone"),
		}
		now := []plugin.Provider{
			relistOwnerProvider("foo", false, "m-keep", "m-back"),
			relistOwnerProvider("bar", false, "b-keep", "b-back"),
		}
		before[0].Spec, before[1].Spec = fooSpec, barSpec
		now[0].Spec, now[1].Spec = fooSpec, barSpec
		plugin.UseCached(before)
		return before, now
	}

	t.Run("KeepPluginsListed", func(t *testing.T) {
		_, now := seed(t)
		answers := make(chan []plugin.Provider)
		asked := make(chan struct{})
		oldList, oldFirst, oldEvery, oldSoon := relistPlugins, relistFirst, relistEvery, relistSoon
		relistPlugins = func(ctx context.Context) ([]plugin.Provider, error) {
			select {
			case asked <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case ps := <-answers:
				plugin.UseCached(ps)
				return ps, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		relistFirst, relistEvery, relistSoon = time.Millisecond, time.Millisecond, time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-done
			relistPlugins, relistFirst, relistEvery, relistSoon = oldList, oldFirst, oldEvery, oldSoon
		})
		go func() { defer close(done); KeepPluginsListed(ctx) }()

		wait := func(msg string) {
			t.Helper()
			select {
			case <-asked:
			case <-time.After(10 * time.Second):
				t.Fatal(msg)
			}
		}
		wait("KeepPluginsListed did not start initial ask")
		select {
		case answers <- now:
		case <-time.After(10 * time.Second):
			t.Fatal("KeepPluginsListed did not read relist answer")
		}
		wait("KeepPluginsListed did not finish first relist pass")

		assertStoredPicks(t, "foo", []string{"m-keep", "m-gone"}, []string{"m-back"})
		assertStoredPicks(t, "bar", []string{"b-keep", "b-back"}, []string{"b-gone"})
	})

	t.Run("ProviderRefetch", func(t *testing.T) {
		before, now := seed(t)
		bar := PluginForTest("bar", "bar")
		bar.Account.fetch = func(context.Context) ([]catalog.Model, error) {
			plugin.UseCached(now)
			return []catalog.Model{{ID: "b-keep"}, {ID: "b-back"}}, nil
		}
		_, dropped, err := bar.Refetch(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(dropped, []string{"b-gone"}) {
			t.Fatalf("bar.Refetch dropped = %v, want [b-gone]", dropped)
		}
		assertStoredPicks(t, "foo", []string{"m-keep", "m-gone"}, []string{"m-back"})
		assertStoredPicks(t, "bar", []string{"b-keep", "b-back"}, []string{"b-gone"})

		plugin.UseCached(before)
		staleFoo := PluginForTest("foo", "foo")
		staleFoo.Account.fetch = func(context.Context) ([]catalog.Model, error) {
			plugin.UseCached(now)
			return []catalog.Model{{ID: "m-keep"}, {ID: "m-back"}}, nil
		}
		_, dropped, err = staleFoo.Refetch(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(dropped) != 0 {
			t.Fatalf("stale foo.Refetch reported dropped %v", dropped)
		}
		assertStoredPicks(t, "foo", []string{"m-keep", "m-gone"}, []string{"m-back"})
	})
}

func TestDropGonePluginPicksReadsOwnersOncePerPass(t *testing.T) {
	claudeHome(t)
	t.Setenv("MAGPIE_BUN", "")
	writeProviders(t, []Provider{
		{ID: "foo", Models: []string{"m-keep", "m-gone"}, Delisted: []string{"m-back"}},
		{ID: "c1", Models: []string{"c1-a"}},
		{ID: "c2", Models: []string{"c2-a"}},
		{ID: "c3", Models: []string{"c3-a"}},
	})
	writeMigrateSubscriptionOwners(t, marshalMigrateSubscriptionOwner(t, "foo", "foo", "foo", "rev-1", true, false))

	host := &allowanceOwnerReadHost{Manager: extensionhost.Default()}
	prevHost := providerExtensionHost
	providerExtensionHost = func() extensionProviderHost { return host }
	t.Cleanup(func() { providerExtensionHost = prevHost })

	before := []plugin.Provider{
		relistOwnerProvider("foo", false, "m-keep", "m-gone"),
		relistOwnerProvider("c1", false, "c1-a"),
		relistOwnerProvider("c2", false, "c2-a"),
		relistOwnerProvider("c3", false, "c3-a"),
	}
	fellBack := []plugin.Provider{relistOwnerProvider("foo", true, "m-keep")}

	dropGonePluginPicksContext(context.Background(), before, nil)
	dropGonePluginPicksContext(context.Background(), before, fellBack)
	if reads := host.reads.Load(); reads != 0 {
		t.Fatalf("empty/fallback relist opened ownership store %d times, want 0", reads)
	}

	now := []plugin.Provider{
		relistOwnerProvider("foo", false, "m-keep", "m-back"),
		relistOwnerProvider("c1", false, "c1-a"),
		relistOwnerProvider("c2", false, "c2-a"),
		relistOwnerProvider("c3", false, "c3-a"),
	}
	if got := dropGonePluginPicksContext(context.Background(), before, now); len(got) != 0 {
		t.Fatalf("unexpected dropped picks: %v", got)
	}
	if reads := host.reads.Load(); reads != 1 {
		t.Fatalf("relist across 4 providers opened ownership store %d times, want 1", reads)
	}
}

func TestPluginRelistLateOwnershipFence(t *testing.T) {
	t.Run("inflight_transfer_lock_blocks_without_owner_record", func(t *testing.T) {
		claudeHome(t)
		t.Setenv("MAGPIE_BUN", "")
		writeMigrateTestPluginAuth(t, "foo")
		writeProviders(t, []Provider{
			{ID: "foo", Models: []string{"m-keep", "m-gone"}, Delisted: []string{"m-back"}},
			{ID: "bar", Models: []string{"b-keep", "b-gone"}},
		})

		before := []plugin.Provider{
			relistOwnerProvider("foo", false, "m-keep", "m-gone"),
			relistOwnerProvider("bar", false, "b-keep", "b-gone"),
		}
		now := []plugin.Provider{
			relistOwnerProvider("foo", false, "m-keep", "m-back"),
			relistOwnerProvider("bar", false, "b-keep"),
		}

		var got map[string][]string
		err := plugin.WithSavedAuths(context.Background(), "foo", func(map[string]extensionhost.SavedSignInRecord) error {
			got = dropGonePluginPicksContext(context.Background(), before, now)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got["foo"]) != 0 {
			t.Fatalf("in-flight transfer lock allowed drop report for foo: %v", got["foo"])
		}
		assertStoredPicks(t, "foo", []string{"m-keep", "m-gone"}, []string{"m-back"})
		if !slices.Equal(got["bar"], []string{"b-gone"}) {
			t.Fatalf("unrelated bar dropped = %v, want [b-gone]", got["bar"])
		}
		assertStoredPicks(t, "bar", []string{"b-keep"}, []string{"b-gone"})
	})

	lateCases := []struct {
		name      string
		rawOwners []byte
	}{
		{name: "late_active", rawOwners: marshalMigrateSubscriptionOwner(t, "foo", "foo", "foo", "rev-1", true, false)},
		{name: "late_pending", rawOwners: marshalMigrateSubscriptionOwner(t, "foo", "foo", "foo", "rev-1", false, true)},
		{name: "late_corrupt", rawOwners: []byte("{corrupt")},
		{name: "late_public_id_owner", rawOwners: marshalMigrateSubscriptionOwner(t, "sdk-other", "sdk-other", "foo", "rev-1", true, false)},
	}

	for _, tc := range lateCases {
		t.Run(tc.name, func(t *testing.T) {
			claudeHome(t)
			t.Setenv("MAGPIE_BUN", "")
			writeProviders(t, []Provider{{ID: "foo", Models: []string{"m-keep", "m-gone"}, Delisted: []string{"m-back"}}})

			before := []plugin.Provider{relistOwnerProvider("foo", false, "m-keep", "m-gone")}
			now := []plugin.Provider{relistOwnerProvider("foo", false, "m-keep", "m-back")}

			hookCalls := 0
			prevHook := beforePluginPickCommit
			beforePluginPickCommit = func(publicID string) {
				if publicID == "foo" {
					hookCalls++
					writeMigrateSubscriptionOwners(t, tc.rawOwners)
				}
			}
			t.Cleanup(func() { beforePluginPickCommit = prevHook })

			got := dropGonePluginPicksContext(context.Background(), before, now)
			if hookCalls != 1 {
				t.Fatalf("beforePluginPickCommit calls = %d, want 1", hookCalls)
			}
			if len(got["foo"]) != 0 {
				t.Fatalf("late ownership transition reported dropped picks %v", got["foo"])
			}
			assertStoredPicks(t, "foo", []string{"m-keep", "m-gone"}, []string{"m-back"})
		})
	}
}
