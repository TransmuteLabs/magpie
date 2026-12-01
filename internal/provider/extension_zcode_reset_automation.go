package provider

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/netproxy"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// KeepZCodeResets checks opted-in accounts from the gateway's serving owner
// even when no request is running. The SDK owns card selection and journaling.
func KeepZCodeResets(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runZCodeResets(ctx)
		}
	}
}

func runZCodeResets(ctx context.Context) {
	manager, ok := providerExtensionHost().(*extensionhost.Manager)
	if !ok || requireExtensionAccountDiscovery(ctx) != nil {
		return
	}
	entry, config, err := manager.ActiveModuleConfig(ctx, "zcode")
	if err != nil || !extensionhost.ZCodeResetEnabled(entry.Manifest) {
		return
	}
	policy, err := extensionKeepAlivePolicyNow(ctx)
	if err != nil {
		return
	}
	owners := currentSubscriptionOwners(ctx)
	if owners.err != nil {
		return
	}
	accounts, err := manager.Store().AccountsMetadataContext(ctx, "zcode", []string{"zcode"}, false)
	if err != nil {
		return
	}
	for _, account := range accounts["zcode"] {
		scope := sdk.Scope{Plugin: "zcode", Provider: "zcode", Account: account.ID, Generation: account.Generation}
		identity := owners.identity(scope)
		if !policy.allows(identity) {
			continue
		}
		selected := extensionSignIn{host: manager, entry: entry, config: config, scope: scope, public: identity}
		if err := runZCodeAccountReset(ctx, manager, selected); err != nil && ctx.Err() == nil {
			log.Printf("ZCode automatic reset: %v", err)
		}
	}
}

func runZCodeAccountReset(parent context.Context, manager *extensionhost.Manager, selected extensionSignIn) error {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	scope := selected.scope
	ctx = extensionhost.WithSubscriptionOwnerRevision(ctx, selected.public.revision)
	ctx, err := extensionNetworkContext(ctx, scope)
	if err != nil {
		return err
	}
	raw, err := manager.CallModuleRead(ctx, scope, selected.entry.Revision, selected.config.Version, selected.entry.EnableGeneration,
		sdk.ModuleCallRequest{Action: "reset.automation-status", Input: json.RawMessage(`{}`)})
	if err != nil {
		return err
	}
	var enabled bool
	if err := json.Unmarshal(raw, &enabled); err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	proxy := netproxy.Choice(ctx)
	admit := func(current context.Context) error {
		policy, err := extensionKeepAlivePolicyNow(current)
		if err != nil || !policy.allowsSelection(selected, scope.Generation) {
			return errors.New("ZCode reset account is off or its policy changed")
		}
		if err := CheckExtensionSubscription(current, scope.Plugin, scope.Provider, selected.public.revision); err != nil {
			return err
		}
		network, err := extensionNetworkContext(current, scope)
		if err != nil {
			return err
		}
		if netproxy.Choice(network) != proxy {
			return errors.New("ZCode reset proxy changed")
		}
		return netproxy.Held(network)
	}
	return manager.RunZCodeReset(ctx, scope, selected.entry, selected.config, admit)
}
