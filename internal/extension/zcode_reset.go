package extension

import (
	"context"
	"encoding/json"
	"errors"

	sdk "github.com/yetone/magpie/pkg/extension"
)

const zcodeResetAction = "reset.auto"

// ZCodeResetEnabled detects the controller version that declares an
// automatic reset. An older package's manual controls do not grant it.
func ZCodeResetEnabled(manifest sdk.Manifest) bool {
	action, found := manifest.ResolveAction(zcodeResetAction)
	status, readable := manifest.ResolveAction("reset.automation-status")
	return manifest.ID == "zcode" && manifest.Runtime == "native" && readable && status.Effect == "read" && status.Component == "" && found && action.Effect == "write" && action.Component == "" &&
		manifest.Contract.Has(sdk.AccountAuth) && manifest.Contract.Has(sdk.ModuleRPC)
}

// RunZCodeReset releases only the named action for a currently selected
// account. Recheck the serving generation and account policy at callbacks,
// including the usage invalidation and proxy selection before a vendor write.
func (m *Manager) RunZCodeReset(ctx context.Context, scope sdk.Scope, entry Installed, config sdk.ConfigSnapshot, admit func(context.Context) error) error {
	if scope.Plugin != "zcode" || scope.Provider != "zcode" || scope.Account == "" || scope.Generation == 0 ||
		scope.Operation != "" || scope.Attempt != 0 || scope.Session != "" ||
		entry.Revision == "" || config.Version == "" || !ZCodeResetEnabled(entry.Manifest) || admit == nil {
		return errors.New("ZCode reset requires an exact selected account and configuration")
	}
	lease, err := m.acquireLease(ctx, scope.Plugin, &expectedGeneration{
		packageRevision: entry.Revision, configVersion: config.Version, configValues: config.Values,
		enableGeneration: &entry.EnableGeneration, exact: true,
	})
	if err != nil {
		return err
	}
	defer lease.Close()
	ctx = context.WithValue(ctx, windowAdmissionKey{}, func(current context.Context) error {
		if err := lease.CheckCurrent(current); err != nil {
			return err
		}
		return admit(current)
	})
	_, err = lease.Call(ctx, sdk.MethodModuleCall, scope, sdk.ModuleCallRequest{
		Action: zcodeResetAction, Input: json.RawMessage(`{}`),
	}, nil)
	return err
}
