package provider

import (
	"context"

	"github.com/yetone/magpie/internal/extension"
)

func (provider Provider) CheckExecutor(ctx context.Context) error {
	if provider.IsExtension() {
		binding := provider.Account.extension
		if err := CheckExtensionSubscription(ctx, binding.scope.Plugin, binding.scope.Provider, binding.identity().revision); err != nil {
			return err
		}
	}
	if provider.IsPlugin() && currentSubscriptionOwners(ctx).frozen(provider.PluginProvider()) {
		return errSubscriptionOwnerChanged
	}
	return provider.CheckExecutorLease(ctx)
}

// CheckExecutorLease validates the inbound executor constraint without reading
// subscription ownership. Dispatch checks ownership separately.
func (provider Provider) CheckExecutorLease(ctx context.Context) error {
	if !provider.IsExtension() {
		return extension.CheckExecutor(ctx, "", "")
	}
	binding := provider.Account.extension
	return extension.CheckExecutor(ctx, binding.scope.Plugin, binding.host.Namespace())
}
