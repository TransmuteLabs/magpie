package extension

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

func TestFinishUsageReadStateCheck(t *testing.T) {
	t.Setenv("MAGPIE_NO_ACCOUNTS", "0")
	manager, entry := fixtureManagerAt(t, sdk.UsageStateCheckAPIMinor)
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

	const stateKey = "quota.paid-downshift"
	statePath := filepath.Join(store.root, "private", scope.Plugin, "state", storeStateName(scope, stateKey))
	accountsPath := filepath.Join(store.root, "private", scope.Plugin, "accounts.json")

	marshalCheck := func(revision, version string) json.RawMessage {
		t.Helper()
		return mustMarshalUsageResult(t, sdk.UsageResult{
			Revision: revision,
			Windows:  []sdk.UsageWindow{{Name: "quota", Used: 20}},
			StateCheck: &sdk.StateVersionCheck{
				Key:     stateKey,
				Version: version,
			},
		})
	}

	// 1. Explicit version "0" on a dirty stamp acknowledges usage without creating state on disk.
	if _, err := store.InvalidateUsage(scope); err != nil {
		t.Fatal(err)
	}
	dirtyZero, err := store.UsageStampContext(ctx, scope)
	if err != nil || !dirtyZero.Dirty {
		t.Fatalf("expected dirty stamp, got %+v (%v)", dirtyZero, err)
	}
	if err := lease.finishUsageRead(ctx, scope, &dirtyZero, marshalCheck(dirtyZero.Version(), "0")); err != nil {
		t.Fatalf("dirty usage StateCheck version 0 failed: %v", err)
	}
	cleanZero, err := store.UsageStampContext(ctx, scope)
	if err != nil || cleanZero.Dirty || cleanZero.Revision != dirtyZero.Revision {
		t.Fatalf("expected acknowledged stamp after version 0 StateCheck, got %+v (%v)", cleanZero, err)
	}
	if saved, err := store.StateGetContext(ctx, scope, stateKey); err != nil || saved.Version != 0 || len(saved.Value) != 0 {
		t.Fatalf("version 0 StateCheck mutated store: %+v (%v)", saved, err)
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("version 0 StateCheck created state file: %v", err)
	}

	// 2. Explicit version "0" on a clean stamp succeeds with zero writes to state or accounts.json.
	accountsBeforeCleanZero, err := os.Stat(accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.finishUsageRead(ctx, scope, &cleanZero, marshalCheck(cleanZero.Version(), "0")); err != nil {
		t.Fatalf("clean usage StateCheck version 0 failed: %v", err)
	}
	accountsAfterCleanZero, err := os.Stat(accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(accountsBeforeCleanZero, accountsAfterCleanZero) || !accountsAfterCleanZero.ModTime().Equal(accountsBeforeCleanZero.ModTime()) {
		t.Fatalf("clean StateCheck version 0 rewrote accounts.json")
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean StateCheck version 0 created state file: %v", err)
	}

	// 3. Peer commits v1: version "0" mismatches on both clean and dirty stamps without writing state or acknowledging dirty usage.
	const v1Payload = `{"day":"2026-11-27","regular_models":["auto"]}`
	if saved, err := store.StateCASContext(ctx, scope, stateKey, 0, json.RawMessage(v1Payload)); err != nil || saved.Version != 1 {
		t.Fatalf("seed v1 failed: %+v (%v)", saved, err)
	}
	v1Info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	v1Bytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	storeTestError(t, lease.finishUsageRead(ctx, scope, &cleanZero, marshalCheck(cleanZero.Version(), "0")), "usage_stale")

	if _, err := store.InvalidateUsage(scope); err != nil {
		t.Fatal(err)
	}
	dirtyV1, err := store.UsageStampContext(ctx, scope)
	if err != nil || !dirtyV1.Dirty {
		t.Fatalf("expected dirty stamp before mismatch, got %+v (%v)", dirtyV1, err)
	}
	storeTestError(t, lease.finishUsageRead(ctx, scope, &dirtyV1, marshalCheck(dirtyV1.Version(), "0")), "usage_stale")
	afterMismatchStamp, err := store.UsageStampContext(ctx, scope)
	if err != nil || !afterMismatchStamp.Dirty || afterMismatchStamp.Revision != dirtyV1.Revision {
		t.Fatalf("mismatched StateCheck acknowledged dirty usage: %+v (%v)", afterMismatchStamp, err)
	}
	if afterInfo, err := os.Stat(statePath); err != nil || !os.SameFile(v1Info, afterInfo) || !afterInfo.ModTime().Equal(v1Info.ModTime()) {
		t.Fatalf("mismatched StateCheck touched state file: err=%v", err)
	}
	if afterBytes, err := os.ReadFile(statePath); err != nil || !bytes.Equal(v1Bytes, afterBytes) {
		t.Fatalf("mismatched StateCheck changed state bytes: err=%v", err)
	}

	// 4. Explicit version "1" on a dirty stamp acknowledges usage without rewriting or bumping v1.
	if err := lease.finishUsageRead(ctx, scope, &dirtyV1, marshalCheck(dirtyV1.Version(), "1")); err != nil {
		t.Fatalf("dirty usage StateCheck version 1 failed: %v", err)
	}
	cleanV1, err := store.UsageStampContext(ctx, scope)
	if err != nil || cleanV1.Dirty || cleanV1.Revision != dirtyV1.Revision {
		t.Fatalf("expected acknowledged stamp after version 1 StateCheck, got %+v (%v)", cleanV1, err)
	}
	if afterInfo, err := os.Stat(statePath); err != nil || !os.SameFile(v1Info, afterInfo) || !afterInfo.ModTime().Equal(v1Info.ModTime()) {
		t.Fatalf("dirty StateCheck version 1 rewrote state file: err=%v", err)
	}
	if saved, err := store.StateGetContext(ctx, scope, stateKey); err != nil || saved.Version != 1 || string(saved.Value) != v1Payload {
		t.Fatalf("dirty StateCheck version 1 changed state: %+v (%v)", saved, err)
	}

	// 5. Repeated clean reads at version "1" succeed with zero writes to state or accounts.json and zero version bump.
	accountsBeforeCleanV1, err := os.Stat(accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := lease.finishUsageRead(ctx, scope, &cleanV1, marshalCheck(cleanV1.Version(), "1")); err != nil {
			t.Fatalf("clean usage StateCheck version 1 attempt %d failed: %v", i+1, err)
		}
	}
	accountsAfterCleanV1, err := os.Stat(accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(accountsBeforeCleanV1, accountsAfterCleanV1) || !accountsAfterCleanV1.ModTime().Equal(accountsBeforeCleanV1.ModTime()) {
		t.Fatalf("clean StateCheck version 1 rewrote accounts.json")
	}
	if afterInfo, err := os.Stat(statePath); err != nil || !os.SameFile(v1Info, afterInfo) || !afterInfo.ModTime().Equal(v1Info.ModTime()) {
		t.Fatalf("clean StateCheck version 1 rewrote state file: err=%v", err)
	}
	if saved, err := store.StateGetContext(ctx, scope, stateKey); err != nil || saved.Version != 1 || string(saved.Value) != v1Payload {
		t.Fatalf("clean StateCheck version 1 bumped state: %+v (%v)", saved, err)
	}

	// 6. Peer commits v2: stale version "1" and ahead version "3" return usage_stale without modifying v2.
	const v2Payload = `{"day":"2026-11-27","regular_models":[]}`
	if saved, err := store.StateCASContext(ctx, scope, stateKey, 1, json.RawMessage(v2Payload)); err != nil || saved.Version != 2 {
		t.Fatalf("seed v2 failed: %+v (%v)", saved, err)
	}
	v2Info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	storeTestError(t, lease.finishUsageRead(ctx, scope, &cleanV1, marshalCheck(cleanV1.Version(), "1")), "usage_stale")
	storeTestError(t, lease.finishUsageRead(ctx, scope, &cleanV1, marshalCheck(cleanV1.Version(), "3")), "usage_stale")
	if afterInfo, err := os.Stat(statePath); err != nil || !os.SameFile(v2Info, afterInfo) || !afterInfo.ModTime().Equal(v2Info.ModTime()) {
		t.Fatalf("version mismatch StateCheck rewrote v2 state file: err=%v", err)
	}
	if saved, err := store.StateGetContext(ctx, scope, stateKey); err != nil || saved.Version != 2 || string(saved.Value) != v2Payload {
		t.Fatalf("version mismatch StateCheck mutated v2 state: %+v (%v)", saved, err)
	}

	// 7. Stale usage revision returns usage_stale even when StateCheck version matches.
	if _, err := store.InvalidateUsage(scope); err != nil {
		t.Fatal(err)
	}
	storeTestError(t, lease.finishUsageRead(ctx, scope, &cleanV1, marshalCheck(cleanV1.Version(), "2")), "usage_stale")
	storeTestError(t, lease.finishUsageRead(ctx, scope, nil, marshalCheck(cleanV1.Version(), "2")), "invalid_state")

	current, err := store.UsageStampContext(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	reservedCheck := mustMarshalUsageResult(t, sdk.UsageResult{
		Revision:   current.Version(),
		Windows:    []sdk.UsageWindow{{Name: "quota", Used: 20}},
		StateCheck: &sdk.StateVersionCheck{Key: moduleConfigKey, Version: "0"},
	})
	storeTestError(t, lease.finishUsageRead(ctx, scope, &current, reservedCheck), "invalid_state")
}

func mustMarshalUsageResult(t *testing.T, result sdk.UsageResult) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
