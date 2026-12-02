package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/update"
)

// A package replacement invalidates an owned launch until a checked sync
// publishes the new revision. A config replacement requires explicit sync.
func (controller *extensionController) syncCatalog(wired func() bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	record, err := controller.observe(ctx)
	if err != nil || record.Phase != "owned" {
		return err
	}
	host, err := inspectAgentRuntime(ctx, controller.host, controller.item.Plugin, controller.item.Agent)
	if err != nil {
		return err
	}
	if record.ConfigVersion != host.config {
		return nil
	}
	upgrade := record.PackageRevision != host.entry.Revision
	if upgrade {
		if !record.RecoverySafe || record.PackageRevision == "" || record.Bin != controller.bin {
			return extension.ErrActionChanged
		}
		if err := extension.ActionSnapshotsMatch(ctx, controller.home, record.Applied); err != nil {
			return err
		}
		if err := update.ShellFunctionsMatch(record.Shells, true); err != nil {
			return err
		}
	} else if !wired() {
		return nil
	}
	return synced(func() error {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		plan, err := controller.prepare(ctx, "sync", "", "")
		if err != nil {
			return err
		}
		if plan.before.Revision != record.Revision || plan.runtime.config != host.config ||
			plan.runtime.entry.Revision != host.entry.Revision || plan.runtime.entry.EnableGeneration != host.entry.EnableGeneration {
			return extension.ErrActionChanged
		}
		plan.packageUpgrade = upgrade
		return controller.apply(ctx, plan)
	})
}

// apply holds the target and ledger locks and has matched the live files
// and shell blocks to the plan. Also bind those inputs to the durable owner.
func (controller *extensionController) checkPackageUpgrade(ctx context.Context, prior extensionBindingRecord, plan *extensionAgentPlan) error {
	binding := plan.action.Preview().Binding
	if prior.Phase != "owned" || !prior.RecoverySafe || prior.PackageRevision == "" ||
		prior.PackageRevision == plan.runtime.entry.Revision || prior.ConfigVersion != plan.runtime.config ||
		prior.Bin != controller.bin || !extensionBindingSameDescriptor(prior.Descriptor, controller.item.Agent) ||
		binding == nil || !binding.Connected || !maps.Equal(prior.Values, binding.Values) || !sameSyncInputs(prior, plan) {
		return extension.ErrActionChanged
	}
	if controller.managesProfile() {
		_, err := controller.managedLauncher()
		return err
	}
	if controller.hasPackagedExecutable() {
		if _, err := plan.runtime.manager.AgentExecutable(ctx, plan.runtime.entry, controller.item.Agent); err != nil {
			return err
		}
	}
	if controller.hasExternalRegistry() {
		_, err := access.AgentKey(controller.managedProfileOwner())
		return err
	}
	return nil
}

func (controller *extensionController) unchangedSync(prior extensionBindingRecord, plan *extensionAgentPlan) bool {
	if plan.intent != "sync" || prior.Phase != "owned" || !prior.RecoverySafe ||
		plan.applyShell != nil ||
		!sameExtensionModelAuthority(prior.ModelOptions, plan.modelOptions) ||
		prior.PackageRevision != plan.runtime.entry.Revision || prior.ConfigVersion != plan.runtime.config ||
		prior.Bin != controller.bin || !extensionBindingSameDescriptor(prior.Descriptor, controller.item.Agent) {
		return false
	}
	preview := plan.action.Preview()
	if len(preview.Files) != 0 ||
		preview.Binding != nil && (!preview.Binding.Connected || !maps.Equal(prior.Values, preview.Binding.Values)) {
		return false
	}
	return sameSyncInputs(prior, plan)
}

func sameSyncInputs(prior extensionBindingRecord, plan *extensionAgentPlan) bool {
	if !slices.EqualFunc(prior.Applied, plan.action.Snapshots(), func(first, second extension.ActionSettingFile) bool {
		return first.Path == second.Path && first.BeforeHash == second.BeforeHash &&
			first.Mode == second.Mode && first.Exists == second.Exists && bytes.Equal(first.Body, second.Body)
	}) {
		return false
	}
	var shells []update.ShellFunctionSnapshot
	if plan.shell != nil {
		shells = plan.shell.Snapshots()
	}
	return slices.EqualFunc(prior.Shells, shells, func(owned, planned update.ShellFunctionSnapshot) bool {
		return owned.Path == planned.Path && owned.Kind == planned.Kind && owned.Name == planned.Name &&
			owned.After == planned.Before && owned.After == planned.After && !planned.Created
	})
}

func sameExtensionModelAuthority(first, second json.RawMessage) bool {
	if bytes.Equal(first, second) {
		return true
	}
	var catalogs [2][]map[string]json.RawMessage
	if json.Unmarshal(first, &catalogs[0]) != nil || json.Unmarshal(second, &catalogs[1]) != nil ||
		(catalogs[0] == nil) != (catalogs[1] == nil) || len(catalogs[0]) != len(catalogs[1]) {
		return false
	}
	var normalized [2][]string
	for index, models := range catalogs {
		normalized[index] = make([]string, len(models))
		for position, model := range models {
			for _, key := range []string{"label", "note", "icon", "icons", "group", "groupIcon", "tag"} {
				delete(model, key)
			}
			raw, err := json.Marshal(model)
			if err != nil {
				return false
			}
			normalized[index][position] = string(raw)
		}
		slices.Sort(normalized[index])
	}
	return slices.Equal(normalized[0], normalized[1])
}

func (controller *extensionController) applyUnchangedSync(ctx context.Context, prior extensionBindingRecord, plan *extensionAgentPlan) error {
	result, err := plan.action.Execute(ctx, plan.action.Preview().Revision)
	if err != nil {
		return err
	}
	if !result.Applied {
		return errors.New("agent synchronization did not validate its checked plan")
	}
	if err := controller.checkRoot(); err != nil {
		return err
	}
	if err := plan.runtime.check(ctx, controller.item.Plugin); err != nil {
		return err
	}
	if err := extension.ActionSnapshotsMatch(ctx, controller.home, prior.Applied); err != nil {
		return err
	}
	if err := update.ShellFunctionsMatch(prior.Shells, true); err != nil {
		return err
	}
	return ctx.Err()
}
