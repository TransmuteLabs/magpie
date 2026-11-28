package provider

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestExtensionUsageReadDeferredIsNotCached(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	host.manifest.Contract.Version.Minor = 4
	logins, _ := extensionLogins(extensionAccounts()[0].ID)
	login := logins[0]
	key := loginReadingCacheKey(login)
	t.Cleanup(func() {
		loginUsageCache.Lock()
		delete(loginUsageCache.m, key)
		delete(loginUsageCache.pending, key)
		loginUsageCache.Unlock()
	})
	var calls atomic.Int32
	host.call = func(_ context.Context, _ string, _ sdk.Scope, params any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		request := params.(sdk.UsageRequest)
		if calls.Add(1) == 1 {
			return json.Marshal(sdk.UsageResult{
				Revision:     request.Revision,
				ReadDeferred: true,
			})
		}
		return json.Marshal(sdk.UsageResult{
			Revision: request.Revision,
			Windows:  []sdk.UsageWindow{{Name: "quota", Used: 35}},
		})
	}

	first := cachedLoginReading(t.Context(), login)
	if !first.q.ReadDeferred || !first.read.ReadDeferred || first.q.Error != "" {
		t.Fatalf("first read = %+v, want SDK ReadDeferred without error", first)
	}
	loginUsageCache.Lock()
	_, cached := loginUsageCache.m[key]
	_, pending := loginUsageCache.pending[key]
	loginUsageCache.Unlock()
	if cached {
		t.Fatal("SDK ReadDeferred reading was published into loginUsageCache")
	}
	if pending {
		t.Fatal("SDK ReadDeferred reading left an in-flight pending marker")
	}

	second := cachedLoginReading(t.Context(), login)
	if calls.Load() != 2 {
		t.Fatalf("second read calls = %d, want 2 (deferred read must not be served from cache)", calls.Load())
	}
	if second.q.ReadDeferred || second.q.Error != "" || len(second.q.Windows) != 1 || second.q.Windows[0].Used != 35 {
		t.Fatalf("second read = %+v, want fresh 35%% window", second)
	}

	third := cachedLoginReading(t.Context(), login)
	if calls.Load() != 2 {
		t.Fatalf("third read calls = %d, want 2 (fresh SDK reading must remain cached)", calls.Load())
	}
	if third.q.ReadDeferred || third.q.Error != "" || len(third.q.Windows) != 1 || third.q.Windows[0].Used != 35 {
		t.Fatalf("third read = %+v, want cached 35%% window", third)
	}
}

func TestExtensionUsageReadDeferredErrorDoesNotRefreshExpiredCache(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	host.manifest.Contract.Version.Minor = 4
	logins, _ := extensionLogins(extensionAccounts()[0].ID)
	login := logins[0]
	key := loginReadingCacheKey(login)
	t.Cleanup(func() {
		loginUsageCache.Lock()
		delete(loginUsageCache.m, key)
		delete(loginUsageCache.pending, key)
		loginUsageCache.Unlock()
	})
	var calls atomic.Int32
	host.call = func(_ context.Context, _ string, _ sdk.Scope, params any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		request := params.(sdk.UsageRequest)
		switch calls.Add(1) {
		case 1:
			return json.Marshal(sdk.UsageResult{
				Revision: request.Revision,
				Windows:  []sdk.UsageWindow{{Name: "quota", Used: 20}},
			})
		case 2:
			return json.Marshal(sdk.UsageResult{
				Revision:     request.Revision,
				ReadDeferred: true,
				Error:        "cooldown",
			})
		default:
			return json.Marshal(sdk.UsageResult{
				Revision: request.Revision,
				Windows:  []sdk.UsageWindow{{Name: "quota", Used: 45}},
			})
		}
	}

	initial := cachedLoginReading(t.Context(), login)
	if initial.q.Error != "" || initial.q.ReadDeferred || len(initial.q.Windows) != 1 || initial.q.Windows[0].Used != 20 {
		t.Fatalf("initial read = %+v, want fresh 20%% window", initial)
	}
	expiredAt := time.Now().Add(-2 * time.Minute)
	loginUsageCache.Lock()
	cached, ok := loginUsageCache.m[key]
	if !ok {
		loginUsageCache.Unlock()
		t.Fatal("initial fresh SDK reading was not cached")
	}
	cached.at = expiredAt
	loginUsageCache.m[key] = cached
	loginUsageCache.Unlock()

	deferred := cachedLoginReading(t.Context(), login)
	if calls.Load() != 2 {
		t.Fatalf("deferred read calls = %d, want 2", calls.Load())
	}
	if !deferred.read.ReadDeferred || deferred.read.Error != "cooldown" {
		t.Fatalf("deferred raw read = %+v, want ReadDeferred cooldown error", deferred.read)
	}
	loginUsageCache.Lock()
	afterDeferred, ok := loginUsageCache.m[key]
	loginUsageCache.Unlock()
	if !ok || !afterDeferred.at.Equal(expiredAt) {
		t.Fatalf("expired cache entry was refreshed by SDK ReadDeferred error: ok=%v at=%v want=%v", ok, afterDeferred.at, expiredAt)
	}

	recovered := cachedLoginReading(t.Context(), login)
	if calls.Load() != 3 {
		t.Fatalf("recovered read calls = %d, want 3 (deferred error must not extend cache TTL)", calls.Load())
	}
	if recovered.q.ReadDeferred || recovered.q.Error != "" || len(recovered.q.Windows) != 1 || recovered.q.Windows[0].Used != 45 {
		t.Fatalf("recovered read = %+v, want fresh 45%% window", recovered)
	}
}

func TestFinishLoginReadingKeepsNonSDKReadDeferredCacheBehavior(t *testing.T) {
	login := Login{Agent: "codex", User: "deferred-nonsdk@example.com"}
	key := loginReadingCacheKey(login)
	t.Cleanup(func() {
		loginUsageCache.Lock()
		delete(loginUsageCache.m, key)
		delete(loginUsageCache.pending, key)
		loginUsageCache.Unlock()
	})
	quota := SubscriptionQuota{
		Provider:     "codex",
		User:         login.User,
		ReadDeferred: true,
	}
	read := &loginRead{
		done: make(chan struct{}),
		e:    loginUsageEntry{at: time.Now(), q: quota, read: quota},
	}
	loginUsageCache.Lock()
	if loginUsageCache.pending == nil {
		loginUsageCache.pending = map[string]*loginRead{}
	}
	loginUsageCache.pending[key] = read
	loginUsageCache.Unlock()

	finishLoginReading(t.Context(), login, key, read, 0)
	<-read.done

	loginUsageCache.Lock()
	entry, cached := loginUsageCache.m[key]
	_, pending := loginUsageCache.pending[key]
	loginUsageCache.Unlock()
	if !cached || !entry.q.ReadDeferred {
		t.Fatalf("non-SDK ReadDeferred cache behavior changed: cached=%v entry=%+v", cached, entry)
	}
	if pending {
		t.Fatal("non-SDK finishLoginReading left pending marker behind")
	}
}
