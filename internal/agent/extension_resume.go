package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/update"
)

type ExtensionResumeStart struct {
	Starting Starting
	check    func(context.Context) error
}

func PrepareExtensionResume(ctx context.Context, plugin, id string) (*ExtensionResumeStart, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	selected := Starter(id)
	if selected == nil || selected.ID != id || selected.extensionMetadata == nil ||
		selected.extensionMetadata.plugin != plugin || selected.extensionMetadata.descriptor.Launch == nil {
		return nil, errors.New("session resume requires its own SDK agent launch profile")
	}
	prepared, err := PrepareExtensionStart(ctx, selected)
	if err != nil {
		return nil, err
	}
	if !prepared.Starting.Active {
		return nil, errors.New("agent must be connected through its SDK profile")
	}
	return prepared, nil
}

func PrepareExtensionStart(ctx context.Context, selected *Agent) (*ExtensionResumeStart, error) {
	metadata := selected.extensionMetadata
	if metadata == nil || metadata.descriptor.Launch == nil {
		return nil, nil
	}
	home, _ := homes()
	controller := newExtensionController(home, nil, ExtensionAgent{Plugin: metadata.plugin, Agent: metadata.descriptor.Clone()}, metadata.base)
	controller.bin = selected.Bin
	before, err := controller.read(ctx)
	if err != nil {
		return nil, err
	}
	return prepareExtensionStart(ctx, selected, controller, before)
}

// StartEnvironment describes the launch without changing the managed profile.
func (selected *Agent) StartEnvironment() Starting {
	metadata := selected.extensionMetadata
	if metadata != nil && metadata.descriptor.Launch != nil && metadata.descriptor.Launch.ExternalRegistry {
		return Starting{Bin: selected.Bin, Err: errors.New("the external registry launches this agent through its owning application")}
	}
	start := selected.Start()
	if start.Err == nil && start.Active && metadata != nil && metadata.descriptor.Launch != nil &&
		metadata.descriptor.Launch.ManagedProfile {
		home, _ := homes()
		controller := newExtensionController(home, nil, ExtensionAgent{Plugin: metadata.plugin, Agent: metadata.descriptor.Clone()}, metadata.base)
		_, start.Err = controller.managedLauncher()
	}
	return start
}

// PrepareExtensionProfileLaunch selects the durable SDK owner of a local
// agent's special launch command. A nil result permits the built-in launcher.
func PrepareExtensionProfileLaunch(ctx context.Context, target string) (*ExtensionResumeStart, error) {
	home, _ := homes()
	ledger, err := extensionBindingObserve(ctx)
	if err != nil {
		return nil, err
	}
	for _, claim := range ledger.Records {
		if claim.Phase == "disconnected" || extensionBindingTarget(claim) != target || !extensionSameHome(claim.Home, home) {
			continue
		}
		if claim.Phase != "owned" {
			return nil, errors.New("agent binding transition is incomplete")
		}
		if claim.Descriptor.Launch == nil {
			return nil, fmt.Errorf("SDK profile %s owns %s and does not declare a launch", claim.Agent, target)
		}
		item := ExtensionAgent{Plugin: claim.Plugin, Agent: claim.Descriptor.Clone()}
		base := extensionProfileBase(home, item.Agent, nil)
		if base == nil {
			return nil, fmt.Errorf("SDK profile %s's agent target is unavailable", claim.Agent)
		}
		host := extension.Default()
		selected := extensionControlledAgent(home, host, item, base)
		controller := newExtensionController(home, host, item, base)
		return prepareExtensionStart(ctx, selected, controller, claim)
	}
	return nil, nil
}

// WithUnownedLocalAgent holds the ordinary ownership fence for a built-in
// launch's short configuration changes.
func WithUnownedLocalAgent(home, target string, run func() error) error {
	return extensionBaseMutation(home, target, run)
}

func prepareExtensionStart(ctx context.Context, selected *Agent, controller *extensionController, before extensionBindingRecord) (*ExtensionResumeStart, error) {
	home, plugin := controller.home, controller.item.Plugin
	start := selected.Start()
	if start.Err != nil {
		return nil, start.Err
	}
	packaged := controller.hasPackagedExecutable() && (start.Active || controller.base == nil)
	if start.Bin == "" || start.Bin != selected.Bin ||
		!packaged && start.Path != "" ||
		packaged && !filepath.IsAbs(start.Path) ||
		start.Active && (before.Phase != "owned" || before.Bin != start.Bin) ||
		!start.Active && before.Phase != "" && before.Phase != "disconnected" {
		return nil, extension.ErrActionChanged
	}
	var namespace, enableGeneration, packageRevision, packageDirectory, address, key string
	var managedLauncher []byte
	if start.Active || packaged {
		manager := extension.Default()
		owner, err := inspectAgentRuntime(ctx, manager, plugin, controller.item.Agent)
		if err != nil {
			return nil, err
		}
		if start.Active && (owner.entry.Revision != before.PackageRevision || owner.config != before.ConfigVersion) {
			return nil, extension.ErrActionChanged
		}
		if packaged {
			resolved, err := manager.AgentExecutablePath(ctx, owner.entry, controller.item.Agent)
			if err != nil {
				return nil, err
			}
			if resolved != start.Path {
				return nil, extension.ErrActionChanged
			}
		}
		namespace, enableGeneration = manager.Namespace(), owner.entry.EnableGeneration
		packageRevision, packageDirectory = owner.entry.Revision, owner.entry.Directory
		if start.Active {
			address = gateway.URL()
			if controller.managesProfile() {
				managedLauncher, err = controller.refreshManagedProfileKey(ctx, before, func() error {
					if extension.Default().Namespace() != namespace {
						return extension.ErrActionChanged
					}
					current, err := inspectAgentRuntime(ctx, manager, plugin, controller.item.Agent)
					if err != nil {
						return err
					}
					if current.entry.Revision != packageRevision || current.entry.Directory != packageDirectory ||
						current.entry.EnableGeneration != enableGeneration || current.config != before.ConfigVersion {
						return extension.ErrActionChanged
					}
					return nil
				})
				if err != nil {
					return nil, err
				}
			} else {
				key, err = controller.launchKey(address)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	prepared := &ExtensionResumeStart{Starting: start}
	prepared.Starting.Env = slices.Clone(start.Env)
	prepared.Starting.Args = slices.Clone(start.Args)
	prepared.Starting.Plain = slices.Clone(start.Plain)
	checkExecutable := func(ctx context.Context, manager *extension.Manager, entry extension.Installed, verifyPackage bool) error {
		var (
			resolved string
			err      error
		)
		if verifyPackage {
			resolved, err = manager.AgentExecutable(ctx, entry, controller.item.Agent)
		} else {
			resolved, err = manager.AgentExecutablePath(ctx, entry, controller.item.Agent)
		}
		if err != nil {
			return err
		}
		if resolved != start.Path {
			return extension.ErrActionChanged
		}
		return nil
	}
	check := func(ctx context.Context, verifyPackage bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		actual := prepared.Starting
		if actual.Err != nil || actual.Bin != start.Bin || actual.Path != start.Path || actual.Active != start.Active ||
			actual.Model != start.Model || actual.Flag != start.Flag || actual.PlainUsesPATH != start.PlainUsesPATH ||
			!slices.Equal(actual.Env, start.Env) || !slices.Equal(actual.Args, start.Args) ||
			!slices.Equal(actual.Plain, start.Plain) {
			return extension.ErrActionChanged
		}
		current, err := controller.read(ctx)
		if err != nil {
			return err
		}
		if current.Phase != before.Phase || current.Revision != before.Revision ||
			current.PackageRevision != before.PackageRevision || current.ConfigVersion != before.ConfigVersion ||
			current.Bin != before.Bin || !maps.Equal(current.Values, before.Values) ||
			!extensionBindingSameDescriptor(current.Descriptor, before.Descriptor) {
			return extension.ErrActionChanged
		}
		if !start.Active {
			if !packaged {
				return ctx.Err()
			}
			manager := extension.Default()
			if manager.Namespace() != namespace {
				return extension.ErrActionChanged
			}
			owner, err := inspectAgentRuntime(ctx, manager, plugin, controller.item.Agent)
			if err != nil {
				return err
			}
			if owner.entry.Revision != packageRevision || owner.entry.Directory != packageDirectory ||
				owner.entry.EnableGeneration != enableGeneration {
				return extension.ErrActionChanged
			}
			if err := checkExecutable(ctx, manager, owner.entry, verifyPackage); err != nil {
				return err
			}
			return ctx.Err()
		}
		if gateway.URL() != address {
			return extension.ErrActionChanged
		}
		if !controller.managesProfile() {
			currentKey, err := controller.launchKey(address)
			if err != nil || currentKey != key {
				return extension.ErrActionChanged
			}
		}
		if err := extension.ActionSnapshotsMatch(ctx, home, before.Applied); err != nil {
			return err
		}
		if err := update.ShellFunctionsMatch(before.Shells, true); err != nil {
			return err
		}
		spec := controller.spec()
		if spec == nil || spec.err != nil || !slices.Equal(spec.vars(address, key), start.Env) ||
			!slices.Equal(spec.args, start.Args) || spec.flag != start.Flag || current.Values["model"] != start.Model {
			return extension.ErrActionChanged
		}
		manager := extension.Default()
		if manager.Namespace() != namespace {
			return extension.ErrActionChanged
		}
		owner, err := inspectAgentRuntime(ctx, manager, plugin, controller.item.Agent)
		if err != nil {
			return err
		}
		if owner.entry.Revision != before.PackageRevision || owner.entry.Directory != packageDirectory ||
			owner.config != before.ConfigVersion || owner.entry.EnableGeneration != enableGeneration {
			return extension.ErrActionChanged
		}
		if packaged {
			if err := checkExecutable(ctx, manager, owner.entry, verifyPackage); err != nil {
				return err
			}
		}
		if managedLauncher != nil {
			current, err := controller.managedLauncher()
			if err != nil {
				return err
			}
			if !bytes.Equal(current, managedLauncher) {
				return extension.ErrActionChanged
			}
		}
		return ctx.Err()
	}
	prepared.check = func(ctx context.Context) error { return check(ctx, true) }
	return prepared, check(ctx, false)
}

func (prepared *ExtensionResumeStart) Recheck(ctx context.Context) error {
	if prepared == nil || prepared.check == nil {
		return extension.ErrActionChanged
	}
	return prepared.check(ctx)
}
