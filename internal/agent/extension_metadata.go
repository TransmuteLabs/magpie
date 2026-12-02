package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/agentplug"
	"github.com/yetone/magpie/internal/extension"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func HelpBin(a *Agent, all []*Agent) string {
	if a.Bin != "" || a.WSL == "" {
		return a.Bin
	}
	id, _, found := strings.Cut(a.ID, "@wsl:")
	if !found {
		return a.ID
	}
	if local, err := FindIn(all, id); err == nil {
		if metadata := local.extensionMetadata; metadata != nil && metadata.base != nil {
			local = metadata.base
		}
		if local.Bin != "" {
			return local.Bin
		}
	}
	if a.Plugin != "" {
		plugins, _ := agentplug.List()
		for _, plugin := range plugins {
			if plugin.Spec == a.Plugin && plugin.Desc.ID == id && plugin.Desc.Bin != "" {
				return plugin.Desc.Bin
			}
		}
	}
	return id
}

type extensionAgentMetadata struct {
	plugin                string
	descriptor            sdk.AgentDescriptor
	base                  *Agent
	inheritedLaunchConfig string
	owns                  func() bool
	syncCatalog           func() error
	disconnected          func() bool
	quitPending           func() bool
	restoreOnQuit         func() (bool, error)
	rewireOnStart         func() error
	rewireOnPort          func() (bool, error)
}

func (a *Agent) SettingsPath() string {
	if a.Path != "" {
		return a.Path
	}
	if metadata := a.extensionMetadata; metadata != nil && metadata.inheritedLaunchConfig != "" &&
		metadata.owns != nil && metadata.owns() {
		return metadata.inheritedLaunchConfig
	}
	return ""
}

func extensionProfileCatalog(ctx context.Context, caller, target string) string {
	if caller == "" || caller == target {
		return target
	}
	ledger, err := extensionBindingRead()
	if err != nil {
		return target
	}
	home, _ := homes()
	for _, claim := range ledger.Records {
		if claim.Agent != caller || claim.Phase != "owned" || claim.Descriptor.Profile == nil ||
			claim.Descriptor.Profile.Target != target || !extensionSameHome(claim.Home, home) {
			continue
		}
		host, err := inspectAgentRuntime(ctx, extension.Default(), claim.Plugin, claim.Descriptor)
		if err == nil && host.entry.Manifest.Contract.Has(sdk.AgentWiring) &&
			host.entry.Revision == claim.PackageRevision && host.config == claim.ConfigVersion {
			return caller
		}
	}
	return target
}

func (a *Agent) HasSDKAgentDeclaration() bool {
	return a.extensionMetadata != nil
}

// HasOwnedSDKBinding reports whether a is an SDK agent with an active or
// recoverable host ownership record, including a pending or disabled binding
// whose live Native.Read state is not wired.
func (a *Agent) HasOwnedSDKBinding() bool {
	return a != nil && a.extensionMetadata != nil && a.extensionMetadata.owns != nil && a.extensionMetadata.owns()
}

// CheckSDKBindings reports an error when the SDK agent ownership ledger cannot
// be read or validated, or when any owned or pending SDK binding remains.
func CheckSDKBindings(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ledger, err := extensionBindingObserve(readCtx)
	if err != nil {
		return err
	}
	var active []string
	for _, record := range ledger.Records {
		if record.Phase != "disconnected" {
			name := record.Descriptor.Name
			if name == "" {
				name = record.Agent
			}
			active = append(active, fmt.Sprintf("%s (%s)", name, record.Phase))
		}
	}
	if len(active) == 0 {
		return nil
	}
	slices.Sort(active)
	return fmt.Errorf("SDK agent bindings still require disconnect or recovery: %s", strings.Join(active, ", "))
}

func (a *Agent) SDKLibraryTarget() (*Agent, *sdk.AgentLibraryTarget, bool) {
	metadata := a.extensionMetadata
	if metadata == nil {
		if a.coreLibrary != nil {
			library := *a.coreLibrary
			return a, &library, true
		}
		return nil, nil, false
	}
	if metadata.descriptor.Profile != nil && (metadata.owns == nil || !metadata.owns()) {
		return nil, nil, true
	}
	target := a
	if metadata.base != nil {
		target = metadata.base
	}
	if metadata.descriptor.Library != nil {
		home, _ := homes()
		library := metadata.descriptor.Library.Resolve(home)
		return target, &library, true
	}
	if metadata.base != nil {
		return metadata.base, nil, true
	}
	return nil, nil, true
}
