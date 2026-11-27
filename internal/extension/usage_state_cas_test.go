package extension

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestFinishUsageReadSerializedStateCAS(t *testing.T) {
	t.Setenv("MAGPIE_NO_ACCOUNTS", "0")
	manager, entry := fixtureManagerAt(t, sdk.UsageStateCASAPIMinor)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	scope := refreshScope()
	scope.Plugin = entry.Manifest.ID
	store := manager.Store()
	storeTestAccount(t, store, scope)

	lease, err := manager.Acquire(ctx, scope.Plugin)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	if _, err := store.InvalidateUsage(scope); err != nil {
		t.Fatal(err)
	}
	stamp, err := store.UsageStampContext(ctx, scope)
	if err != nil || !stamp.Dirty {
		t.Fatalf("expected dirty stamp, got %+v (%v)", stamp, err)
	}

	// 1. Serialized StateCAS commit + dirty usage acknowledgment under one store write lock.
	raw, err := json.Marshal(sdk.UsageResult{
		Revision: stamp.Version(),
		Windows:  []sdk.UsageWindow{{Name: "quota", Used: 100}},
		StateCAS: &sdk.StateCASRequest{
			Key:     "quota.paid-downshift",
			Version: "0",
			Value:   json.RawMessage(`{"day":"2026-11-27","regular_models":["auto"]}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.finishUsageRead(ctx, scope, &stamp, raw); err != nil {
		t.Fatalf("usage StateCAS failed: %v", err)
	}
	saved, err := store.StateGetContext(ctx, scope, "quota.paid-downshift")
	if err != nil || saved.Version != 1 || string(saved.Value) != `{"day":"2026-11-27","regular_models":["auto"]}` {
		t.Fatalf("unexpected persisted state: %+v (%v)", saved, err)
	}
	after, err := store.UsageStampContext(ctx, scope)
	if err != nil || after.Dirty || after.Revision != stamp.Revision {
		t.Fatalf("expected acknowledged stamp, got %+v (%v)", after, err)
	}

	// 2. CAS conflict returns usage_stale without modifying state or acknowledging dirty usage.
	if _, err := store.InvalidateUsage(scope); err != nil {
		t.Fatal(err)
	}
	dirtyStamp, err := store.UsageStampContext(ctx, scope)
	if err != nil || !dirtyStamp.Dirty {
		t.Fatalf("expected dirty stamp before conflict, got %+v (%v)", dirtyStamp, err)
	}
	conflictRaw, err := json.Marshal(sdk.UsageResult{
		Revision: dirtyStamp.Version(),
		Windows:  []sdk.UsageWindow{{Name: "quota", Used: 100}},
		StateCAS: &sdk.StateCASRequest{
			Key:     "quota.paid-downshift",
			Version: "0",
			Value:   json.RawMessage(`{"day":"2026-11-27","regular_models":["stale"]}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	storeTestError(t, lease.finishUsageRead(ctx, scope, &dirtyStamp, conflictRaw), "usage_stale")
	afterConflict, err := store.UsageStampContext(ctx, scope)
	if err != nil || !afterConflict.Dirty {
		t.Fatalf("conflict must leave usage dirty, got %+v (%v)", afterConflict, err)
	}
	unchanged, err := store.StateGetContext(ctx, scope, "quota.paid-downshift")
	if err != nil || unchanged.Version != 1 || string(unchanged.Value) != `{"day":"2026-11-27","regular_models":["auto"]}` {
		t.Fatalf("conflict must not mutate state: %+v (%v)", unchanged, err)
	}

	// 3. Stale usage revision returns usage_stale without writing state.
	if _, err := store.InvalidateUsage(scope); err != nil {
		t.Fatal(err)
	}
	staleRaw, err := json.Marshal(sdk.UsageResult{
		Revision: dirtyStamp.Version(),
		Windows:  []sdk.UsageWindow{{Name: "quota", Used: 100}},
		StateCAS: &sdk.StateCASRequest{
			Key:     "quota.paid-downshift",
			Version: "1",
			Value:   json.RawMessage(`{"day":"2026-11-27","regular_models":["superseded"]}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	storeTestError(t, lease.finishUsageRead(ctx, scope, &dirtyStamp, staleRaw), "usage_stale")
	stillUnchanged, err := store.StateGetContext(ctx, scope, "quota.paid-downshift")
	if err != nil || stillUnchanged.Version != 1 {
		t.Fatalf("stale usage must not mutate state: %+v (%v)", stillUnchanged, err)
	}

	// 4. moduleConfigKey is rejected.
	latestStamp, err := store.UsageStampContext(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	cfgRaw, err := json.Marshal(sdk.UsageResult{
		Revision: latestStamp.Version(),
		Windows:  []sdk.UsageWindow{{Name: "quota", Used: 100}},
		StateCAS: &sdk.StateCASRequest{
			Key:     moduleConfigKey,
			Version: "0",
			Value:   json.RawMessage(`{}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	storeTestError(t, lease.finishUsageRead(ctx, scope, &latestStamp, cfgRaw), "invalid_state")

	// 5. Post-CAS / pre-ack recovery: when state v1 is already on disk while
	// accounts.json remains dirty (e.g., if acknowledgeUsageLocked failed on a
	// prior attempt), a monotonic retry omitting StateCAS acknowledges usage
	// cleanly without altering state v1.
	retryRaw, err := json.Marshal(sdk.UsageResult{
		Revision: latestStamp.Version(),
		Windows:  []sdk.UsageWindow{{Name: "quota", Used: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.finishUsageRead(ctx, scope, &latestStamp, retryRaw); err != nil {
		t.Fatalf("post-CAS retry acknowledgment failed: %v", err)
	}
	finalStamp, err := store.UsageStampContext(ctx, scope)
	if err != nil || finalStamp.Dirty || finalStamp.Revision != latestStamp.Revision {
		t.Fatalf("expected clean acknowledged stamp after retry, got %+v (%v)", finalStamp, err)
	}
	finalState, err := store.StateGetContext(ctx, scope, "quota.paid-downshift")
	if err != nil || finalState.Version != 1 {
		t.Fatalf("expected preserved state v1 after retry, got %+v (%v)", finalState, err)
	}
}

func TestFinishUsageReadNewHostWithOldSDK(t *testing.T) {
	t.Setenv("MAGPIE_NO_ACCOUNTS", "0")
	manager, entry := fixtureManagerAt(t, 12)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	scope := refreshScope()
	scope.Plugin = entry.Manifest.ID
	store := manager.Store()
	storeTestAccount(t, store, scope)

	lease, err := manager.Acquire(ctx, scope.Plugin)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	if _, err := store.InvalidateUsage(scope); err != nil {
		t.Fatal(err)
	}
	stamp, err := store.UsageStampContext(ctx, scope)
	if err != nil || !stamp.Dirty {
		t.Fatalf("expected dirty stamp, got %+v (%v)", stamp, err)
	}

	// Ordinary 1.12 usage result without StateCAS succeeds and acknowledges dirty usage.
	ordinaryRaw, err := json.Marshal(sdk.UsageResult{
		Revision: stamp.Version(),
		Windows:  []sdk.UsageWindow{{Name: "quota", Used: 20}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.finishUsageRead(ctx, scope, &stamp, ordinaryRaw); err != nil {
		t.Fatalf("new host rejected ordinary 1.12 usage: %v", err)
	}
	after, err := store.UsageStampContext(ctx, scope)
	if err != nil || after.Dirty {
		t.Fatalf("expected acknowledged 1.12 usage stamp, got %+v (%v)", after, err)
	}

	// Unnegotiated 1.12 SDK attaching StateCAS is rejected before touching state.
	withCASRaw, err := json.Marshal(sdk.UsageResult{
		Revision: after.Version(),
		Windows:  []sdk.UsageWindow{{Name: "quota", Used: 100}},
		StateCAS: &sdk.StateCASRequest{
			Key:     "quota.paid-downshift",
			Version: "0",
			Value:   json.RawMessage(`{"day":"2026-11-27","regular_models":["auto"]}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.finishUsageRead(ctx, scope, &after, withCASRaw); err == nil {
		t.Fatal("new host accepted stateCas from 1.12 SDK")
	}
	saved, err := store.StateGetContext(ctx, scope, "quota.paid-downshift")
	if err != nil || saved.Version != 0 {
		t.Fatalf("rejected 1.12 stateCas mutated store: %+v (%v)", saved, err)
	}
}
