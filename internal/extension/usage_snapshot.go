package extension

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"

	"github.com/yetone/magpie/internal/filelock"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type UsageModuleStamp struct {
	PackageRevision  string
	ConfigVersion    string
	EnableGeneration string
}

type UsageSnapshot struct {
	Owners        []SubscriptionOwner
	Modules       map[string]UsageModuleStamp
	Accounts      map[sdk.Scope]UsageStamp
	StateVersions map[UsageStateKey]uint64
}

type UsageStateKey struct {
	Scope sdk.Scope
	Key   string
}

func (m *Manager) UsageSnapshot(ctx context.Context, scopes []sdk.Scope, stateKeys ...UsageStateKey) (UsageSnapshot, error) {
	if m == nil || m.catalog == nil || m.store == nil || m.isClosed() {
		return UsageSnapshot{}, ErrActionChanged
	}
	if err := ctx.Err(); err != nil {
		return UsageSnapshot{}, err
	}
	selected := map[string]map[sdk.Scope]bool{}
	for _, scope := range scopes {
		if !storeValidScope(scope) || scope.Account == "" {
			continue
		}
		if selected[scope.Plugin] == nil {
			selected[scope.Plugin] = map[sdk.Scope]bool{}
		}
		selected[scope.Plugin][scope] = true
	}
	var keys map[sdk.Scope][]string
	if len(stateKeys) != 0 {
		keys = make(map[sdk.Scope][]string, len(stateKeys))
		for _, state := range stateKeys {
			if selected[state.Scope.Plugin][state.Scope] && !slices.Contains(keys[state.Scope], state.Key) {
				keys[state.Scope] = append(keys[state.Scope], state.Key)
			}
		}
	}
	var result UsageSnapshot
	err := m.withCatalogStoreRead(ctx, func(ctx context.Context, view catalogView, private *os.Root) error {
		snapshot := UsageSnapshot{
			Modules:  make(map[string]UsageModuleStamp, len(selected)),
			Accounts: make(map[sdk.Scope]UsageStamp, len(scopes)),
		}
		if len(keys) != 0 {
			snapshot.StateVersions = make(map[UsageStateKey]uint64, len(stateKeys))
		}
		err := readStoreNamespace(ctx, private, savedSignInsDir, func(root *os.Root) error {
			var err error
			snapshot.Owners, err = m.store.readSubscriptionOwners(root)
			return err
		})
		if err != nil {
			return err
		}
		for module, accounts := range selected {
			if err := ctx.Err(); err != nil {
				return err
			}
			entry, found := view.lookup(module)
			if !found || !activeRoot(entry) {
				continue
			}
			entry = view.enabledEntry(entry)
			if activeRoot(entry) {
				m.store.readUsageModule(ctx, private, entry, accounts, keys, &snapshot)
			}
		}
		result = snapshot
		return ctx.Err()
	})
	if err != nil {
		return UsageSnapshot{}, err
	}
	if m.isClosed() {
		return UsageSnapshot{}, ErrActionChanged
	}
	return result, nil
}

func (m *Manager) withCatalogStoreRead(ctx context.Context, read func(context.Context, catalogView, *os.Root) error) error {
	return m.withCatalogStore(ctx, false, read)
}

func (m *Manager) withCatalogStore(ctx context.Context, requireStoreLock bool, read func(context.Context, catalogView, *os.Root) error) error {
	attempt := func(lockCtx context.Context) error {
		return m.catalog.withLockedViewContext(ctx, lockCtx, func(view catalogView) error {
			if err := lockCtx.Err(); err != nil {
				return err
			}
			if err := m.store.withReadPrivate(ctx, false, requireStoreLock, func(private *os.Root) error {
				return read(ctx, view, private)
			}); err != nil {
				return err
			}
			return ctx.Err()
		})
	}
	err := attempt(ctx)
	if !errors.Is(err, errStoreReadBusy) {
		return err
	}
	waitCtx, cancel := context.WithTimeout(ctx, filelock.Wait)
	defer cancel()
	for errors.Is(err, errStoreReadBusy) {
		err = m.store.withReadPrivateContext(waitCtx, func(*os.Root) error { return nil })
		if err == nil {
			err = attempt(waitCtx)
		}
	}
	if waitCtx.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return storeError("store_locked", "Extension store lock is unavailable.")
	}
	return err
}

func (s *Store) readUsageModule(ctx context.Context, private *os.Root, entry Installed, selected map[sdk.Scope]bool, keys map[sdk.Scope][]string, out *UsageSnapshot) {
	module := entry.Manifest.ID
	_ = readStoreNamespace(ctx, private, module, func(root *os.Root) error {
		accounts, err := storeLoadAccountSnapshot(root, module, s)
		if err != nil || accounts == nil {
			return err
		}
		version := "0"
		if entry.Manifest.Contract.Version.Minor >= 1 {
			state, err := storeReadState(root, sdk.Scope{Plugin: module}, moduleConfigKey)
			if err != nil {
				return err
			}
			config, err := moduleConfigSnapshot(state.VersionedValue)
			if err != nil {
				return err
			}
			version = config.Version
		}
		confirmed := sync.OnceValue(func() bool {
			return s.confirmAccountSnapshot(ctx, root, accounts, storeSync) == nil
		})
		for _, account := range accounts.value.Accounts {
			if err := ctx.Err(); err != nil {
				return err
			}
			stamp := usageStamp(account)
			if !account.Deleted && !stamp.Dirty && selected[stamp.Scope] && confirmed() {
				out.Accounts[stamp.Scope] = stamp
				for _, key := range keys[stamp.Scope] {
					if version, err := usageStateVersion(root, stamp.Scope, key); err == nil {
						out.StateVersions[UsageStateKey{Scope: stamp.Scope, Key: key}] = version
					}
				}
			}
		}
		out.Modules[module] = UsageModuleStamp{
			PackageRevision: entry.Revision, ConfigVersion: version, EnableGeneration: entry.EnableGeneration,
		}
		return nil
	})
}
