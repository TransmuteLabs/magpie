package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/filelock"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestKeptQuotaSnapshotChecksEachAccountAndModule(t *testing.T) {
	fixture := keepAliveUsageFixture(t, "synthetic-allowed")
	store := fixture.manager.Store()
	add := func(module, provider, user string) {
		t.Helper()
		if _, err := store.SaveAccount(extensionhost.Account{
			Plugin: module, Provider: provider, ID: user,
			Auth: json.RawMessage(`{"token":"synthetic-allowed"}`), ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		}, 0); err != nil {
			t.Fatal(err)
		}
	}
	add(fixture.scope.Plugin, fixture.scope.Provider, "second")
	other, err := fixture.manager.Manifest(fixture.scope.Plugin)
	if err != nil {
		t.Fatal(err)
	}
	other.ID = "other.usage-fixture"
	other.Providers[0].ID = "other-vendor"
	otherDir := t.TempDir()
	worker, err := os.ReadFile(filepath.Join(fixture.directory, other.Entry))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, other.Entry), worker, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, sdk.ManifestFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.Install(t.Context(), otherDir); err != nil {
		t.Fatal(err)
	}
	add(other.ID, "other-vendor", "third")
	firstID := ExtensionProviderID(fixture.scope.Plugin, fixture.scope.Provider)
	otherID := ExtensionProviderID(other.ID, "other-vendor")
	first := usageTestRead(t, firstID, fixture.scope.Account, 12)
	second := usageTestRead(t, firstID, "second", 12)
	third := usageTestRead(t, otherID, "third", 12)
	legacy := SubscriptionQuota{Provider: "legacy-subscription", User: "legacy", Windows: []QuotaWindow{{Used: 12}}}
	warmSubscriptionUsageForTest(t, first, second, third, legacy)
	assertCards := func(cards []SubscriptionQuota, deferred ...bool) {
		t.Helper()
		for index, expected := range []SubscriptionQuota{first, second, third, legacy} {
			current := cardOf(cards, expected.Provider, expected.User)
			if current == nil || current.ReadDeferred != deferred[index] {
				t.Fatalf("card %s/%s = %+v, want deferred=%t", expected.Provider, expected.User, current, deferred[index])
			}
			if current.ReadDeferred && len(current.Windows) != 0 || !current.ReadDeferred && (len(current.Windows) != 1 || current.Windows[0].Used != 12) {
				t.Fatalf("card %s/%s has unexpected windows: %+v", expected.Provider, expected.User, current)
			}
		}
	}
	check := func(deferred ...bool) {
		t.Helper()
		assertCards(CachedCardsContext(t.Context(), time.Now()), deferred...)
	}
	check(false, false, false, false)
	if _, err := store.InvalidateUsage(second.extensionUsage.stamp.Scope); err != nil {
		t.Fatal(err)
	}
	check(false, true, false, false)
	if _, err := extensionhost.NewStore(fixture.manager.Namespace()).StateCAS(
		sdk.Scope{Plugin: fixture.scope.Plugin}, "module.config", 0, json.RawMessage(`{"changed":true}`),
	); err != nil {
		t.Fatal(err)
	}
	check(true, true, false, false)
	catalog := extensionhost.NewCatalog(fixture.manager.Namespace())
	for _, enabled := range []bool{false, true} {
		if err := catalog.SetEnabled(t.Context(), other.ID, enabled); err != nil {
			t.Fatal(err)
		}
	}
	check(true, true, true, false)
}

func TestQuotaSnapshotDefersAtStoreDeadline(t *testing.T) {
	fixture := keepAliveUsageFixture(t, "synthetic-allowed")
	id := ExtensionProviderID(fixture.scope.Plugin, fixture.scope.Provider)
	card := usageTestRead(t, id, fixture.scope.Account, 12)
	unlock, ok := filelock.Lock(filepath.Join(fixture.manager.Namespace(), "private", ".lock"), time.Second)
	if !ok {
		t.Fatal("could not hold SDK Store writer")
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	kept := []SubscriptionQuota{card, {Provider: "key", Kind: "plan"}, {Provider: "remote", From: "elsewhere"}}
	checked := ValidateSubscriptionQuotas(ctx, kept)
	if !checked[0].ReadDeferred || checked[0].Error != context.DeadlineExceeded.Error() || len(checked[0].Windows) != 0 {
		t.Fatalf("held Store result = %+v", checked[0])
	}
	if kept[0].ReadDeferred || len(kept[0].Windows) != 1 || checked[1].ReadDeferred || checked[2].ReadDeferred {
		t.Fatal("validation modified the kept reading or deferred a key/remote card")
	}
}

func TestCachedExtensionUsageTracksPrivateStateVersion(t *testing.T) {
	for _, test := range []struct {
		name, token string
		version     uint64
		statusFirst bool
	}{
		{name: "initially absent", token: "synthetic-versioned-usage"},
		{name: "committed by usage", token: "synthetic-cas-usage", version: 1, statusFirst: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := keepAliveUsageFixtureAt(t, test.token, sdk.UsageStateCheckAPIMinor)
			id := ExtensionProviderID(fixture.scope.Plugin, fixture.scope.Provider)
			user := fixture.scope.Account
			startWithNoAllowancesRead(t)
			defer endReadsOut(t, "after cached private-state checks")
			known := usageTestRead(t, id, user, 12)
			if limits := readAllowancesAgain(t, id)[user]; len(limits) != 1 || limits[0].Used != 12 {
				t.Fatalf("initial routing allowance = %+v, want 12%%", limits)
			}
			initialAt, failed, ok := UsageRead(id, user)
			if !ok || failed || initialAt.IsZero() {
				t.Fatalf("initial routing read = %v, %v, %v", initialAt, failed, ok)
			}
			scope := known.extensionUsage.stamp.Scope
			peer := extensionhost.NewStore(fixture.manager.Namespace())
			const key = "fixture.quota"
			if state, err := peer.StateGet(scope, key); err != nil || state.Version != test.version {
				t.Fatalf("initial state version = %d, want %d: %v", state.Version, test.version, err)
			}
			if _, err := peer.StateCAS(scope, "fixture.unrelated", 0, json.RawMessage(`80`)); err != nil {
				t.Fatal(err)
			}
			warmSubscriptionUsageForTest(t, known)
			if card := cardOf(CachedCardsContext(t.Context(), time.Now()), id, user); card == nil || card.ReadDeferred || len(card.Windows) != 1 {
				t.Fatalf("unrelated state write withdrew the reading: %+v", card)
			}
			if limits := Allowances(id)[user]; len(limits) != 1 || limits[0].Used != 12 {
				t.Fatalf("unrelated state write withdrew the routing allowance: %+v", limits)
			}
			if _, err := peer.StateCAS(scope, key, test.version, json.RawMessage(`80`)); err != nil {
				t.Fatal(err)
			}
			if stamp, err := peer.UsageStamp(scope); err != nil || stamp != known.extensionUsage.stamp {
				t.Fatalf("state-only write changed Usage revision: %+v, %v", stamp, err)
			}
			if card := cardOf(CachedCardsContext(t.Context(), time.Now()), id, user); card == nil || !card.ReadDeferred || len(card.Windows) != 0 {
				t.Errorf("Usage kept a superseded private state version: %+v", card)
			}
			if _, ok := routedAllowance(id, user, known, time.Now()); ok {
				t.Error("routing kept a superseded private state version")
			}
			checkStatus := func() {
				if at, _, ok := UsageRead(id, user); ok && !at.After(initialAt) {
					t.Error("UsageRead kept a superseded private state version")
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			awaitCurrent := func() {
				if !AwaitAllowance(ctx, id, user) {
					t.Error("AwaitAllowance did not refresh a stale private state version")
				} else if limits := Allowances(id)[user]; len(limits) != 1 || limits[0].Used != 80 {
					t.Errorf("AwaitAllowance returned without the current quota: %+v", limits)
				}
			}
			if test.statusFirst {
				checkStatus()
			} else {
				awaitCurrent()
			}
			if limits := Allowances(id)[user]; len(limits) != 0 && limits[0].Used != 80 {
				t.Errorf("Allowances kept a superseded private state version: %+v", limits)
			}
			if test.statusFirst {
				awaitCurrent()
			} else {
				checkStatus()
			}
			usageTestRead(t, id, user, 80)
			if limits := readAllowancesAgain(t, id)[user]; len(limits) != 1 || limits[0].Used != 80 {
				t.Errorf("routing allowance failed to refresh: %+v", limits)
			}
		})
	}
}

func TestExtensionAllowanceDiscardsSupersededBackgroundRead(t *testing.T) {
	fixture := keepAliveUsageFixtureAt(t, "synthetic-versioned-usage", sdk.UsageStateCheckAPIMinor)
	id := ExtensionProviderID(fixture.scope.Plugin, fixture.scope.Provider)
	user := fixture.scope.Account
	startWithNoAllowancesRead(t)

	captured, release := make(chan SubscriptionQuota, 1), make(chan struct{})
	before := noteHistoryWrite
	noteHistoryWrite = func(ctx context.Context, qs []SubscriptionQuota, now time.Time) {
		if q := cardOf(qs, id, user); q != nil {
			captured <- *q
			<-release
		}
		before(ctx, qs, now)
	}
	finish := sync.OnceFunc(func() {
		close(release)
		endReadsOut(t, "after private state changed during the routing read")
		noteHistoryWrite = before
	})
	defer finish()
	stopWaiting := Unwaited()
	Allowances(id)
	stopWaiting()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var rejectedSeq uint64
	select {
	case q := <-captured:
		if q.extensionUsage == nil || len(q.Windows) != 1 || q.Windows[0].Used != 12 {
			t.Fatalf("background read did not capture initial quota: %+v", q)
		}
		peer := extensionhost.NewStore(fixture.manager.Namespace())
		if _, err := peer.StateCAS(q.extensionUsage.stamp.Scope, "fixture.quota", 0, json.RawMessage(`80`)); err != nil {
			t.Fatal(err)
		}
		rejectedSeq = q.readSeq
	case <-ctx.Done():
		t.Fatal("routing did not reach the held history write")
	}
	finish()
	usedCache.Lock()
	at, retained := usedCache.at[id], usedCache.m[id][user]
	state := usedCache.read[id+"/"+strings.ToLower(user)]
	usedCache.Unlock()
	if !at.IsZero() || len(retained) != 0 {
		t.Errorf("superseded background read published a fresh routing cache: %v, %+v", at, retained)
	}
	if rejectedSeq == 0 || state.seq != rejectedSeq {
		t.Errorf("discarded quota lost its publication fence: got %d, want %d", state.seq, rejectedSeq)
	}
	if _, _, ok := UsageRead(id, user); ok {
		t.Error("UsageRead presented the discarded quota as current")
	}
	if !AwaitAllowance(ctx, id, user) {
		t.Fatal("routing did not recover after discarding the stale batch")
	}
	if limits := Allowances(id)[user]; len(limits) != 1 || limits[0].Used != 80 {
		t.Errorf("routing recovered the wrong quota: %+v", limits)
	}
}

func TestExtensionAllowanceKeepsCardRefreshedDuringValidation(t *testing.T) {
	fixture := keepAliveUsageFixtureAt(t, "synthetic-versioned-usage", sdk.UsageStateCheckAPIMinor)
	id := ExtensionProviderID(fixture.scope.Plugin, fixture.scope.Provider)
	user := fixture.scope.Account
	startWithNoAllowancesRead(t)
	defer endReadsOut(t, "after the concurrent card refresh")
	initial := usageTestRead(t, id, user, 12)
	if initial.extensionUsage == nil {
		t.Fatal("initial quota is missing its selected-account proof")
	}
	if limits := readAllowancesAgain(t, id)[user]; len(limits) != 1 || limits[0].Used != 12 {
		t.Fatalf("initial routing allowance = %+v, want 12%%", limits)
	}
	checked, release := make(chan struct{}), make(chan struct{})
	block := sync.OnceFunc(func() { close(checked); <-release })
	afterAllowanceStateProofs = func(agent string) {
		if agent == id {
			block()
		}
	}
	finish := sync.OnceFunc(func() {
		close(release)
		endReadsOut(t, "after the held allowance snapshot")
		afterAllowanceStateProofs = nil
	})
	defer finish()
	usedCache.Lock()
	usedCache.at[id] = time.Time{}
	usedCache.Unlock()
	Allowances(id)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	select {
	case <-checked:
	case <-ctx.Done():
		t.Fatal("routing did not reach publication")
	}
	peer := extensionhost.NewStore(fixture.manager.Namespace())
	if _, err := peer.StateCAS(initial.extensionUsage.stamp.Scope, "fixture.quota", 0, json.RawMessage(`80`)); err != nil {
		t.Fatal(err)
	}
	subs, _, _ := refreshCards(ctx, id, user)
	if q := cardOf(subs, id, user); q == nil || len(q.Windows) != 1 || q.Windows[0].Used != 80 {
		t.Fatalf("point refresh did not return 80%%: %+v", q)
	}
	key := id + "/" + strings.ToLower(user)
	usedCache.Lock()
	refreshed := usedCache.refreshed[id][key]
	usedCache.Unlock()
	if refreshed.stateProof == nil || len(refreshed.allowance) != 1 || refreshed.allowance[0].Used != 80 {
		t.Fatalf("point refresh did not publish during validation: %+v", refreshed.allowance)
	}
	finish()
	usedCache.Lock()
	retained := usedCache.m[id][user]
	usedCache.Unlock()
	if len(retained) != 1 || retained[0].Used != 80 {
		t.Errorf("allowance publication dropped the current card refresh: %+v", retained)
	}
	if at, failed, ok := UsageRead(id, user); !ok || failed || at.IsZero() {
		t.Errorf("allowance publication lost the current card read status: %v, %v, %v", at, failed, ok)
	}
}
