package extension

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"

	sdk "github.com/yetone/magpie/pkg/extension"
)

type providerUsageSelectionKey struct{}

type providerUsageSelection struct {
	revision, config, enableGeneration string
}

func WithProviderUsageSelection(ctx context.Context, revision, config, enableGeneration string) context.Context {
	return context.WithValue(ctx, providerUsageSelectionKey{}, providerUsageSelection{revision, config, enableGeneration})
}

func (l *Lease) prepareUsageRead(ctx context.Context, scope sdk.Scope, params any) (any, *UsageStamp, json.RawMessage, error) {
	entry := l.worker.entry
	if selected, bound := ctx.Value(providerUsageSelectionKey{}).(providerUsageSelection); bound &&
		(selected.revision != entry.Revision || selected.config != l.ConfigVersion() ||
			selected.enableGeneration != entry.EnableGeneration) {
		return nil, nil, nil, storeError("usage_stale", "The selected usage module generation changed.")
	}
	if entry.Manifest.Contract.Version.Minor < 4 || scope.Account == "" {
		auth, err := l.manager.authForContext(ctx, scope)
		return params, nil, auth, err
	}
	raw, err := json.Marshal(params)
	var request sdk.UsageRequest
	if err != nil || !decodeHostParams(raw, &request) || len(request.Credentials) != 0 && string(request.Credentials) != "null" {
		return nil, nil, nil, errors.New("usage credentials must come from the selected account")
	}
	account, stamp, err := l.manager.store.readUsageAccount(ctx, scope, storeSync)
	if err != nil {
		return nil, nil, nil, err
	}
	revision := stamp.Version()
	if request.Revision != "" && request.Revision != revision {
		return nil, nil, nil, storeError("usage_stale", "Usage revision changed before dispatch.")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	request.Revision = revision
	return request, &stamp, bytes.Clone(account.Auth), nil
}

func (l *Lease) finishUsageRead(ctx context.Context, scope sdk.Scope, stamp *UsageStamp, raw json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entry := l.worker.entry
	result, fresh, err := sdk.ValidateUsageResult(entry.Manifest, raw)
	if err != nil {
		return err
	}
	if stamp == nil {
		if result.StateCAS != nil {
			return storeError("invalid_state", "Usage state CAS requires an account-scoped usage read.")
		}
		if result.StateCheck != nil {
			return storeError("invalid_state", "Usage state check requires an account-scoped usage read.")
		}
		return nil
	}
	if result.Revision != stamp.Version() {
		return storeError("usage_stale", "The usage result did not acknowledge its requested revision.")
	}
	if _, bound := SubscriptionOwnerRevision(ctx); !bound {
		ctx = WithSubscriptionOwnerRevision(ctx, "")
	}
	m := l.manager
	if result.StateCAS != nil {
		if entry.Manifest.Contract.Version.Minor < sdk.UsageStateCASAPIMinor {
			return storeError("invalid_state", "Usage state CAS requires SDK API 1.21.")
		}
		if !fresh || scope.Account == "" || scope.Generation == 0 {
			return storeError("invalid_state", "Usage state CAS requires a fresh account-scoped generation.")
		}
		req := result.StateCAS
		if !storeToken(req.Key) || req.Key == moduleConfigKey {
			return storeError("invalid_state", "Usage state CAS key is not permitted.")
		}
		if len(req.Value) == 0 || len(req.Value) > storeStateLimit || !json.Valid(req.Value) {
			return storeError("invalid_state", "Extension state must be bounded JSON.")
		}
		var expectedVersion uint64
		if req.Version != "" {
			expectedVersion, err = strconv.ParseUint(req.Version, 10, 64)
			if err != nil {
				return storeError("invalid_state", "Usage state CAS version is invalid.")
			}
		}
		// withProviderPublication serializes the state write and accounts.json
		// acknowledgment under the plugin store write lock. Because the two files
		// are separate POSIX atomic renames (not cross-file all-or-nothing), an
		// acknowledgment failure after compareStoreState leaves the committed
		// state on disk while usage stays dirty; callers must use monotonic,
		// idempotent state payloads that converge cleanly on retry.
		return m.withProviderPublication(ctx, entry, l.ConfigVersion(), scope, func(root *os.Root) error {
			records, err := storeReadAccounts(root, scope.Plugin)
			if err != nil {
				return err
			}
			account, err := usageAccount(&records, scope)
			if err != nil {
				return err
			}
			if current := usageStamp(*account); current.Revision != stamp.Revision {
				return storeError("usage_stale", "The usage read preceded an invalidation.")
			}
			if _, err := compareStoreState(ctx, root, scope, req.Key, expectedVersion, req.Value, false); err != nil {
				var storeErr *sdk.Error
				if errors.As(err, &storeErr) && storeErr.Code == "conflict" {
					return storeError("usage_stale", "Usage state CAS conflicted with a newer state version.")
				}
				return err
			}
			if stamp.Dirty {
				_, err := acknowledgeUsageLocked(ctx, root, scope, stamp.Revision)
				return err
			}
			return nil
		})
	}
	if fresh && stamp.Dirty {
		return m.withProviderPublication(ctx, entry, l.ConfigVersion(), scope, func(root *os.Root) error {
			if err := checkUsageStateVersion(root, scope, result.StateCheck); err != nil {
				return err
			}
			_, err := acknowledgeUsageLocked(ctx, root, scope, stamp.Revision)
			return err
		})
	}
	return m.withProviderStore(ctx, entry, l.ConfigVersion(), scope, false, func(root *os.Root, snapshot *storeReadSnapshot[storeAccounts]) error {
		_, current, err := m.store.usageAccountFromSnapshot(ctx, root, snapshot, scope, storeSync)
		if err != nil {
			return err
		}
		if current.Revision != stamp.Revision {
			return storeError("usage_stale", "The usage read preceded an invalidation.")
		}
		return checkUsageStateVersion(root, scope, result.StateCheck)
	})
}

func checkUsageStateVersion(root *os.Root, scope sdk.Scope, check *sdk.StateVersionCheck) error {
	if check == nil {
		return nil
	}
	expected, err := sdk.ParseUsageRevision(check.Version)
	if err != nil {
		return err
	}
	version, err := usageStateVersion(root, scope, check.Key)
	if err != nil {
		return err
	}
	if version != expected {
		return storeError("usage_stale", "Usage state version changed during read.")
	}
	return nil
}

func usageStateVersion(root *os.Root, scope sdk.Scope, key string) (uint64, error) {
	if scope.Account == "" || scope.Generation == 0 || !storeToken(key) || key == moduleConfigKey {
		return 0, storeError("invalid_state", "Usage state check key or scope is not permitted.")
	}
	record, err := storeReadState(root, scope, key)
	return record.Version, err
}

func (m *Manager) invalidateUsage(ctx context.Context, scope sdk.Scope, raw json.RawMessage, authority hostAuthority) (any, error) {
	manifest := authority.manifest
	var request sdk.UsageInvalidateRequest
	if manifest.Contract.Version.Minor < 4 || !manifest.Contract.Has(sdk.UsageReporter) ||
		!manifest.Contract.Has(sdk.AccountAuth) || scope.Account == "" || scope.Operation == "" ||
		!decodeHostParams(raw, &request) {
		return nil, errors.New("usage invalidation requires SDK 1.4 and a selected account write")
	}
	readOnly, _ := ctx.Value(gatewayReadOnlyKey{}).(bool)
	component, owned := ctx.Value(componentAuthorityKey{}).(componentAuthority)
	if readOnly || !owned || component.effect != "write" || component.group == nil {
		return nil, errors.New("a read cannot invalidate usage")
	}
	stamp, err := m.store.invalidateUsage(ctx, scope, true)
	if err != nil {
		return nil, err
	}
	return sdk.UsageInvalidateResult{Revision: stamp.Version()}, nil
}

func validateCancelIntent(params any, scope sdk.Scope) error {
	raw, err := json.Marshal(params)
	var request sdk.OperationRequest
	if err != nil || !decodeHostParams(raw, &request) ||
		request.OperationID != "" && !storeToken(request.OperationID) ||
		request.OperationID == "" && (len(request.Reference) == 0 || string(request.Reference) == "null") {
		return errors.New("business cancellation requires a bounded target operation or reference")
	}
	if request.OperationID != "" && scope.Operation == request.OperationID {
		return errors.New("cancellation intent must differ from its target operation")
	}
	return nil
}
