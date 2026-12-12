package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/update"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type extensionController struct {
	home      string
	host      *extension.Manager
	item      ExtensionAgent
	base      *Agent
	bin       string
	root      string
	rootGuard func() error
	mu        sync.Mutex
}

type extensionAgentPlan struct {
	runtime       *extensionAgentRuntime
	action        *extension.ActionPlan
	before        extensionBindingRecord
	shell         *update.ShellFunctionPlan
	intent        string
	modelOptions  json.RawMessage
	portalKey     string
	applyShell    func() error
	quitRestore   bool
	quitScheduled bool
	resumeOnStart bool
	portRewire    bool

	// Only catalog sync may renew a package without an explicit user action.
	packageUpgrade bool
}

func (controller *extensionController) target() string {
	if profile := controller.item.Agent.Profile; profile != nil {
		return profile.Target
	}
	return controller.item.Agent.ID
}

func (controller *extensionController) fileOnly() bool {
	return controller.item.Agent.Launch == nil && controller.item.Agent.Profile == nil
}

func (controller *extensionController) hasPackagedExecutable() bool {
	launch := controller.item.Agent.Launch
	return launch != nil && launch.Executable != ""
}

func (controller *extensionController) packagedExecutablePath(ctx context.Context) (string, error) {
	manager := controller.host
	if manager == nil {
		manager = extension.Default()
	}
	owner, err := inspectAgentRuntime(ctx, manager, controller.item.Plugin, controller.item.Agent)
	if err != nil {
		return "", err
	}
	return manager.AgentExecutablePath(ctx, owner.entry, controller.item.Agent)
}

func (controller *extensionController) read(ctx context.Context) (extensionBindingRecord, error) {
	if err := controller.checkRoot(); err != nil {
		return extensionBindingRecord{}, err
	}
	unlock, err := extensionBindingLock(ctx, "", "ledger", true)
	if err != nil {
		return extensionBindingRecord{}, err
	}
	defer unlock()
	return controller.observe(ctx)
}

func (controller *extensionController) observe(ctx context.Context) (extensionBindingRecord, error) {
	if err := controller.checkRoot(); err != nil {
		return extensionBindingRecord{}, err
	}
	ledger, err := extensionBindingObserve(ctx)
	key := extensionBindingKey(controller.home, controller.item.Plugin, controller.item.Agent.ID)
	record := ledger.Records[key]
	if err == nil && (record.Phase == "" || record.Phase == "disconnected") {
		for otherKey, claim := range ledger.Records {
			if otherKey != key && extensionSameHome(claim.Home, controller.home) && claim.Phase != "disconnected" &&
				(extensionBindingTarget(claim) == controller.target() ||
					controller.item.Agent.Launch != nil && claim.Descriptor.Launch != nil && strings.EqualFold(controller.bin, claim.Bin)) {
				return record, fmt.Errorf("agent target is owned by %s/%s; disconnect that descriptor first", claim.Plugin, claim.Agent)
			}
		}
	}
	if err == nil && record.Revision == 0 {
		record.legacy, err = extensionLegacyAgentOwner(controller.item.Plugin, controller.item.Agent.ID)
		if err == nil && record.legacy != "" {
			if !controller.fileOnly() {
				err = fmt.Errorf("agent is owned by previous config descriptor %s/%s; reinstall its previous module release and disconnect that descriptor before adopting SDK 1.5 launch/profile wiring", controller.item.Plugin, controller.item.Agent.ID)
			} else if err = json.Unmarshal([]byte(record.legacy), &record.Before); err != nil {
				err = fmt.Errorf("extension agent ownership could not be read: %w", err)
			}
		}
	}
	if err == nil && record.Phase != "" && record.Phase != "disconnected" &&
		!extensionBindingSameDescriptor(record.Descriptor, controller.item.Agent) {
		return record, extension.ErrActionChanged
	}
	return record, err
}

func (controller *extensionController) checkRoot() error {
	if controller.rootGuard != nil {
		if err := controller.rootGuard(); err != nil {
			return err
		}
	}
	if controller.root != "" && controller.root != extensionBindingPath() {
		return errors.New("agent configuration root changed; rediscover the agent")
	}
	home, _ := homes()
	if !extensionSameHome(controller.home, home) {
		return errors.New("agent home changed; rediscover the agent")
	}
	return nil
}

func (controller *extensionController) snapshot(record extensionBindingRecord) *sdk.AgentBindingSnapshot {
	values := maps.Clone(record.Values)
	if values == nil || record.Phase == "disconnected" && !extensionBindingSameDescriptor(record.Descriptor, controller.item.Agent) {
		values = map[string]string{}
	}
	return &sdk.AgentBindingSnapshot{Target: controller.target(), Revision: strconv.FormatUint(record.Revision, 10),
		Connected: record.Phase == "owned", Values: values}
}

func (controller *extensionController) policy(record extensionBindingRecord) extension.ActionPolicy {
	policy := extension.ActionPolicy{Root: controller.home, Paths: controller.item.Agent.ConfigFiles,
		BackupDir: filepath.Join(appdir.Config(), "extensions", "action-backups", controller.item.Plugin, controller.item.Agent.ID)}
	if !controller.fileOnly() {
		policy.Binding = controller.snapshot(record)
	}
	return policy
}

func (controller *extensionController) options(record extensionBindingRecord, manifest sdk.Manifest, intent, field, value string) ([]byte, error) {
	id, address := controller.item.Agent.ID, gateway.URL()
	options := extensionAgentOptions{Gateway: address,
		Models: viaMagpie(id, "magpie/"), Field: field, Value: value}
	if controller.item.Agent.Portal != nil {
		if intent == "connect" && field == "" && controller.snapshot(record).Values["model"] == "" {
			for _, choice := range options.Models {
				if choice.Ref != "" && choice.Value != "" {
					options.Field, options.Value = "model", choice.Value
					break
				}
			}
		}
		if intent != "inspect" {
			var err error
			options.PortalEndpoint, err = gateway.AgentPortalEndpoint(address, id)
			if err != nil && intent != "disconnect" {
				return nil, err
			}
			options.PortalKey = record.PortalKey
			if record.Phase == "owned" {
				options.OwnedFiles = record.Applied
			}
		}
	} else if controller.hasExternalRegistry() && intent == "disconnect" {
		options.OwnedFiles = record.Applied
	} else if controller.hasExternalRegistry() {
		if bundle := update.Bundle(); bundle != "" && update.Stuck(bundle) != "" {
			return nil, errors.New("install Magpie in Applications before connecting the external registry")
		}
		program, err := update.Program()
		if err != nil || !filepath.IsAbs(program) {
			return nil, errors.New("a stable Magpie command is required by the external registry")
		}
		options.Launcher = program
	} else if !controller.managesProfile() {
		options.Key = agentKeyAt(id, address)
	}
	if record.hasOwner() {
		options.Previous = record.Before
	}
	if !controller.fileOnly() {
		options.PriorModels = record.ModelOptions
	}
	return marshalExtensionAgentOptions(options, manifest, id)
}

func (controller *extensionController) spec() *launchSpec {
	desc := controller.item.Agent
	if desc.Launch == nil {
		return nil
	}
	recipe := *desc.Launch
	config := ""
	if controller.managesProfile() {
		config = managedAgentProfilePath(controller.home, controller.managedProfileOwner())
		recipe.Env = maps.Clone(recipe.Env)
		if recipe.Env == nil {
			recipe.Env = map[string]string{}
		}
		recipe.Env["MAGPIE_AGENT_PROFILE"] = "{config}"
	} else if len(desc.ConfigFiles) != 0 {
		config = filepath.Join(controller.home, filepath.FromSlash(desc.ConfigFiles[0]))
	} else if controller.base != nil && sdkLaunchUsesConfig(*desc.Launch) {
		config = controller.base.Path
	}
	return sdkLaunch(desc.ID, controller.bin, config, recipe)
}

func (controller *extensionController) prepare(ctx context.Context, intent, field, value string) (*extensionAgentPlan, error) {
	record, err := controller.read(ctx)
	if err != nil {
		return nil, err
	}
	resumeDisconnect := intent == "disconnect" && controller.fileOnly() && record.Phase == "pending" &&
		!record.RecoverySafe && !record.FinishDisconnect
	if record.Phase == "pending" && !resumeDisconnect {
		return nil, errors.New("agent transition is incomplete; disconnect to recover it")
	}
	if (intent == "sync" || intent == "disconnect") && !record.hasOwner() {
		return nil, extension.ErrActionChanged
	}
	if record.Phase == "owned" && !extensionBindingSameDescriptor(record.Descriptor, controller.item.Agent) {
		return nil, errors.New("agent definition changed while owned; disconnect before adopting its replacement")
	}
	host, err := acquireAgentRuntime(ctx, controller.host, controller.item.Plugin, controller.item.Agent)
	if err != nil {
		return nil, err
	}
	defer host.lease.Close()
	if resumeDisconnect && (host.entry.Revision != record.PackageRevision || host.config != record.ConfigVersion) {
		return nil, errors.New("agent module changed since the interrupted transition")
	}
	if intent == "connect" && controller.hasPackagedExecutable() && !controller.managesProfile() {
		if _, err := host.manager.AgentExecutable(ctx, host.entry, controller.item.Agent); err != nil {
			return nil, err
		}
	}
	portalRecord := record
	if portal := controller.item.Agent.Portal; portal != nil && !record.hasOwner() {
		if intent != "connect" && !(intent == "set" && field == "model" && value != "") {
			return nil, errors.New("connect the agent or select its gateway model before configuring its native portal")
		}
		portalRecord.PortalKey = newAgentPortalKey(portal.KeyPrefix)
	}
	opts, err := controller.options(portalRecord, host.entry.Manifest, intent, field, value)
	if err != nil {
		return nil, err
	}
	var catalog struct {
		Models json.RawMessage `json:"models"`
		Field  string          `json:"field"`
		Value  string          `json:"value"`
	}
	if !controller.fileOnly() && host.entry.Manifest.Contract.Version.Minor >= 9 {
		if err := json.Unmarshal(opts, &catalog); err != nil {
			return nil, err
		}
	}
	plannerIntent := intent
	if controller.item.Agent.Portal != nil && intent == "connect" && catalog.Field == "model" && catalog.Value != "" {
		// Model selection is the existing planner action that can establish a
		// binding and set its model together. Keep Connect as the host intent.
		plannerIntent = "set"
	}
	action, err := extension.NewActions(host).AgentPlan(ctx, controller.item.Plugin, sdk.Scope{Operation: "agent." + plannerIntent},
		sdk.AgentPlanRequest{ID: controller.item.Agent.ID, Action: plannerIntent, Options: opts}, controller.policy(record))
	if err != nil {
		return nil, err
	}
	if resumeDisconnect {
		for _, current := range action.Snapshots() {
			matches := func(known extension.ActionSettingFile) bool {
				return current.Path == known.Path && current.BeforeHash == known.BeforeHash &&
					current.Mode == known.Mode && current.Exists == known.Exists
			}
			if !slices.ContainsFunc(record.Applied, matches) && !slices.ContainsFunc(record.PriorApplied, matches) {
				return nil, extension.ErrActionChanged
			}
		}
	}
	if controller.item.Agent.Portal != nil {
		if err := checkAgentPortalPlan(action, record, intent); err != nil {
			return nil, err
		}
	}
	var shell *update.ShellFunctionPlan
	if launch := controller.spec(); launch != nil && !controller.hasExternalRegistry() && controller.item.Agent.Portal == nil {
		if launch.err != nil {
			return nil, launch.err
		}
		if action.Preview().Binding.Connected {
			shell, err = update.PlanShellFunction(controller.bin, launch.function)
		} else if record.Phase == "owned" {
			shell, err = update.PlanShellRestoration(controller.bin, record.Shells)
		} else {
			shell, err = update.PlanShellFunction(controller.bin, nil)
		}
		if err != nil {
			return nil, err
		}
	}
	return &extensionAgentPlan{runtime: host, action: action, before: record, shell: shell, intent: intent, modelOptions: catalog.Models, portalKey: portalRecord.PortalKey}, nil
}

func (controller *extensionController) apply(ctx context.Context, plan *extensionAgentPlan) error {
	if err := controller.checkRoot(); err != nil {
		return err
	}
	unlock, err := extensionBindingLock(ctx, controller.home, controller.target(), false)
	if err != nil {
		return err
	}
	defer unlock()
	release, err := extensionBindingLock(ctx, "", "ledger", false)
	if err != nil {
		return err
	}
	defer release()
	ledger, err := extensionBindingRead()
	if err != nil {
		return err
	}
	key := extensionBindingKey(controller.home, controller.item.Plugin, controller.item.Agent.ID)
	prior := ledger.Records[key]
	if prior.Revision != plan.before.Revision || prior.Phase != plan.before.Phase ||
		prior.Revision == ^uint64(0) {
		return extension.ErrActionChanged
	}
	quitKey := extensionQuitRestoredKey(key)
	if plan.resumeOnStart && !extensionQuitRestored(prior, peek(quitKey)[quitKey]) {
		return extension.ErrActionChanged
	}
	if plan.portRewire {
		if err := extension.ActionSnapshotsMatch(ctx, controller.home, prior.Applied); err != nil {
			return err
		}
	}
	if prior.Revision == 0 {
		stashMu.Lock()
		legacy, err := extensionLegacyAgentOwner(controller.item.Plugin, controller.item.Agent.ID)
		stashMu.Unlock()
		if err != nil {
			return err
		}
		if legacy != plan.before.legacy {
			return extension.ErrActionChanged
		}
	}
	for otherKey, claim := range ledger.Records {
		if otherKey != key && extensionSameHome(claim.Home, controller.home) && claim.Phase != "disconnected" &&
			extensionBindingTarget(claim) == controller.target() {
			return errors.New("agent target is already owned by another extension profile")
		}
	}
	if err := plan.runtime.check(ctx, controller.item.Plugin); err != nil {
		return err
	}
	snapshots := plan.action.Snapshots()
	if err := extension.ActionSnapshotsMatch(ctx, controller.home, snapshots); err != nil {
		return err
	}
	if plan.shell != nil {
		if err := update.ShellFunctionsMatch(plan.shell.Snapshots(), false); err != nil {
			return err
		}
	}
	if prior.Phase == "owned" {
		if err := update.ShellFunctionsMatch(prior.Shells, true); err != nil {
			return err
		}
	}
	if plan.packageUpgrade {
		if err := controller.checkPackageUpgrade(ctx, prior, plan); err != nil {
			return err
		}
	}
	if controller.unchangedSync(prior, plan) {
		return controller.applyUnchangedSync(ctx, prior, plan)
	}
	preview := plan.action.Preview()
	values, connected := map[string]string{}, plan.intent != "disconnect"
	if preview.Binding != nil {
		values, connected = maps.Clone(preview.Binding.Values), preview.Binding.Connected
	}
	record := extensionBindingRecord{
		Plugin: controller.item.Plugin, Agent: controller.item.Agent.ID, Home: controller.home,
		Revision: prior.Revision + 1, Phase: "pending", Descriptor: controller.item.Agent.Clone(), Bin: controller.bin,
		PackageRevision: plan.runtime.entry.Revision, ConfigVersion: plan.runtime.config,
		Values: values, Before: snapshots,
		ModelOptions: append(json.RawMessage(nil), plan.modelOptions...),
		Applied:      plan.action.PlannedSnapshots(), RecoverySafe: true, PortalKey: plan.portalKey,
	}
	if prior.hasOwner() {
		record.Before, record.PriorApplied = extension.CloneActionSnapshots(prior.Before), extension.CloneActionSnapshots(prior.Applied)
		record.PriorShells = slices.Clone(prior.Shells)
		record.RecoverySafe = prior.RecoverySafe && extension.ActionSnapshotsMatch(ctx, controller.home, prior.Applied) == nil
	} else if plan.before.legacy != "" {
		record.Before = extension.CloneActionSnapshots(plan.before.Before)
		record.RecoverySafe = false
	}
	if controller.fileOnly() && plan.before.hasOwner() {
		record.PriorApplied = snapshots
		record.FinishDisconnect = !connected
	}
	if plan.shell != nil {
		record.Shells = plan.shell.Snapshots()
		if prior.Phase == "owned" {
			for index := range record.Shells {
				for _, original := range prior.Shells {
					if original.Path == record.Shells[index].Path {
						record.Shells[index].Before, record.Shells[index].Created = original.Before, original.Created
					}
				}
			}
		}
	}
	ledger.Records[key] = record
	if err := extensionBindingWrite(ledger); err != nil {
		return err
	}
	shellApplied := false
	var undoProfile func() error
	result, err := plan.action.ExecuteAgent(ctx, preview.Revision, func() error {
		if err := plan.runtime.check(ctx, controller.item.Plugin); err != nil {
			return err
		}
		if plan.shell == nil && !controller.managesProfile() && !controller.hasExternalRegistry() && controller.item.Agent.Portal == nil {
			return nil
		}
		var err error
		if plan.shell != nil {
			if plan.applyShell != nil {
				err = plan.applyShell()
			} else {
				_, err = plan.shell.Apply(plan.shell.Revision())
			}
			shellApplied = err == nil
			if err != nil {
				return err
			}
			if err := update.ShellFunctionsMatch(plan.shell.Snapshots(), true); err != nil {
				return err
			}
		}
		undoProfile, err = controller.applyManagedProfile(ctx, plan, connected)
		if err != nil {
			return err
		}
		if connected && controller.item.Agent.Portal != nil {
			backend, err := controller.launchKey("")
			if err != nil {
				return err
			}
			record.PortalBackendDigest = portalBackendDigest(backend)
		}
		return plan.runtime.check(ctx, controller.item.Plugin)
	})
	if err != nil {
		restore := undoManagedAgentEffect(undoProfile)
		if plan.shell != nil {
			if shellApplied {
				restore = errors.Join(restore, update.RestoreShellFunctions(plan.shell.Snapshots()))
			}
			restore = errors.Join(restore, update.ShellFunctionsMatch(plan.shell.Snapshots(), false))
		}
		if result.RollbackIncomplete || restore != nil {
			return fmt.Errorf("agent rollback is incomplete; ownership remains pending for explicit disconnect recovery: %w", errors.Join(err, restore))
		}
		if prior.Revision == 0 {
			delete(ledger.Records, key)
		} else {
			ledger.Records[key] = prior
		}
		return errors.Join(err, extensionBindingWrite(ledger))
	}
	if !result.Applied {
		return errors.New("agent action was not applied; ownership remains pending")
	}
	record.Phase = "owned"
	if !connected {
		record.Phase = "disconnected"
		record.PortalKey = ""
		record.PortalBackendDigest = ""
	}
	record.PriorApplied = nil
	record.PriorShells = nil
	record.FinishDisconnect = false
	ledger.Records[key] = record
	if err := extensionBindingWrite(ledger); err != nil {
		if connected && undoProfile != nil {
			// Rename can succeed before the directory sync fails. A visible
			// owned record must keep the credentials it refers to.
			current, readErr := extensionBindingRead()
			if visible := current.Records[key]; readErr != nil ||
				visible.Revision != record.Revision || visible.Phase != "owned" {
				err = errors.Join(err, readErr, undoManagedAgentEffect(undoProfile))
			}
		}
		return fmt.Errorf("agent action applied; ownership could not be finalized (backup %s): %w", result.Backup, err)
	}
	var scheduleErr error
	if !connected && plan.quitRestore {
		if err := stash(map[string]string{quitKey: strconv.FormatUint(record.Revision, 10)}); err != nil {
			scheduleErr = fmt.Errorf("agent was restored but could not be scheduled to reconnect: %w", err)
		} else {
			plan.quitScheduled = true
		}
	} else {
		unstash(quitKey)
	}
	if !connected {
		// Local sign-in recovery cannot undo the registry restore or keep a
		// disconnected launch credential active when its helper fails.
		if err := controller.finishExternalRegistryDisconnect(ctx, plan.runtime); err != nil {
			return errors.Join(err, scheduleErr)
		}
	}
	return scheduleErr
}

func (controller *extensionController) recover(ctx context.Context, revision uint64) error {
	if err := controller.checkRoot(); err != nil {
		return err
	}
	unlock, err := extensionBindingLock(ctx, controller.home, controller.target(), false)
	if err != nil {
		return err
	}
	defer unlock()
	release, err := extensionBindingLock(ctx, "", "ledger", false)
	if err != nil {
		return err
	}
	defer release()
	ledger, err := extensionBindingRead()
	if err != nil {
		return err
	}
	key := extensionBindingKey(controller.home, controller.item.Plugin, controller.item.Agent.ID)
	record := ledger.Records[key]
	if record.Revision != revision {
		return extension.ErrActionChanged
	}
	if record.Phase == "" || record.Phase == "disconnected" {
		return nil
	}
	if !extensionBindingSameDescriptor(record.Descriptor, controller.item.Agent) {
		return extension.ErrActionChanged
	}
	if !record.RecoverySafe && !record.FinishDisconnect {
		return errors.New("agent files contain rebased user edits; enable the original module to disconnect safely")
	}
	if record.Revision == ^uint64(0) {
		return errors.New("agent binding revision exhausted")
	}
	if err := update.ShellFunctionsRecoverable(record.Shells, record.PriorShells); err != nil {
		return err
	}
	original, known := record.Before, [][]extension.ActionSettingFile{record.Applied, record.PriorApplied}
	if record.FinishDisconnect {
		original, known = record.Applied, [][]extension.ActionSettingFile{record.PriorApplied}
	}
	if err := extension.RestoreOwnedActionSnapshots(ctx, controller.home, original, known...); err != nil {
		return err
	}
	if err := update.RestoreShellFunctions(record.Shells, record.PriorShells); err != nil {
		return err
	}
	record.Revision++
	record.Phase = "disconnected"
	record.PortalKey = ""
	record.PortalBackendDigest = ""
	record.PriorApplied = nil
	record.PriorShells = nil
	record.FinishDisconnect = false
	ledger.Records[key] = record
	undo, err := controller.applyManagedProfile(ctx, nil, false)
	if err != nil {
		return err
	}
	if err := extensionBindingWrite(ledger); err != nil {
		current, readErr := extensionBindingRead()
		if visible := current.Records[key]; readErr != nil || visible.Revision != record.Revision || visible.Phase != "disconnected" {
			return errors.Join(err, readErr, undoManagedAgentEffect(undo))
		}
		return err
	}
	unstash(extensionQuitRestoredKey(key))
	return nil
}

const extensionQuitRestoredPrefix = "sdk.quit_restored."

func extensionQuitRestoredKey(bindingKey string) string {
	return extensionQuitRestoredPrefix + bindingKey
}

func extensionQuitRestored(record extensionBindingRecord, marker string) bool {
	return record.Phase == "disconnected" && record.Revision != 0 &&
		marker == strconv.FormatUint(record.Revision, 10)
}

type extensionQuitPendingLookup struct {
	loaded bool
	err    error
	ids    map[string]bool
}

func (lookup *extensionQuitPendingLookup) check(id string) (bool, error) {
	if !lookup.loaded {
		lookup.loaded = true
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		ledger, err := extensionBindingObserve(ctx)
		lookup.err = err
		if err == nil {
			home, _ := homes()
			stashMu.Lock()
			markers := stashLoad()
			stashMu.Unlock()
			lookup.ids = make(map[string]bool)
			for key, record := range ledger.Records {
				marker := markers[extensionQuitRestoredKey(key)]
				if marker != "" && extensionQuitRestored(record, marker) && extensionSameHome(record.Home, home) {
					lookup.ids[record.Agent] = true
				}
			}
		}
	}
	if lookup.err != nil {
		return true, lookup.err
	}
	return lookup.ids[id], nil
}

// newExtensionController keeps inherited launch metadata identical for ordinary
// discovery, source-backed resume and owned-process resolution.
func newExtensionController(home string, host *extension.Manager, item ExtensionAgent, base *Agent) *extensionController {
	controller := &extensionController{home: home, host: host, item: item, base: base, bin: item.Agent.Bin, root: extensionBindingPath(),
		rootGuard: extensionAgentRootGuard(home)}
	if controller.bin == "" && base != nil {
		controller.bin = base.Bin
	}
	return controller
}

func extensionControlledAgent(home string, host *extension.Manager, item ExtensionAgent, base *Agent) *Agent {
	controller := newExtensionController(home, host, item, base)
	desc := item.Agent
	a := &Agent{ID: desc.ID, Name: desc.Name, Bin: controller.bin, Aliases: slices.Clone(desc.Aliases), ListOnly: true, Spelled: prefixed}
	if len(desc.ConfigFiles) != 0 {
		a.Path = filepath.Join(home, filepath.FromSlash(desc.ConfigFiles[0]))
		a.Dir = filepath.Dir(a.Path)
	}
	for _, prefix := range desc.UA {
		a.UA = append(a.UA, strings.ToLower(prefix))
	}
	read := func() (extensionBindingRecord, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return controller.observe(ctx)
	}
	owned := func() bool {
		record, err := read()
		return err == nil && record.hasOwner()
	}
	bindingKey := extensionBindingKey(controller.home, item.Plugin, desc.ID)
	quitKey := extensionQuitRestoredKey(bindingKey)
	a.extensionMetadata = &extensionAgentMetadata{plugin: item.Plugin, descriptor: desc.Clone(), base: base, owns: owned,
		disconnected: func() bool {
			record, err := read()
			if err != nil {
				return false
			}
			if record.Phase == "disconnected" {
				return !extensionQuitRestored(record, stashShared()[quitKey])
			}
			return controller.fileOnly() && record.Revision == 0 && !record.hasOwner() &&
				stashShared()[desc.ID+disconnectedKey] == "1"
		},
		quitPending: func() bool {
			record, err := read()
			if err != nil {
				return true
			}
			return extensionQuitRestored(record, peek(quitKey)[quitKey])
		},
		restoreOnQuit: func() (scheduled bool, err error) {
			defer func() {
				if err == nil || scheduled {
					a.rewired(nil)
				} else {
					a.rewired(err)
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			plan, err := controller.prepare(ctx, "disconnect", "", "")
			if err != nil {
				return false, err
			}
			plan.quitRestore = true
			err = controller.apply(ctx, plan)
			return plan.quitScheduled, err
		},
		rewireOnStart: func() (err error) {
			defer func() { a.rewired(err) }()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			plan, err := controller.prepare(ctx, "connect", "", "")
			if err != nil {
				return err
			}
			plan.resumeOnStart = true
			return controller.apply(ctx, plan)
		},
		rewireOnPort: func() (bool, error) {
			if len(desc.ConfigFiles) == 0 {
				return false, nil
			}
			record, err := read()
			if err != nil {
				return false, err
			}
			if record.Phase == "pending" {
				return false, errors.New("agent binding needs recovery")
			}
			if record.Phase != "owned" {
				return false, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := extension.ActionSnapshotsMatch(ctx, controller.home, record.Applied); err != nil {
				if errors.Is(err, extension.ErrActionChanged) {
					return false, nil
				}
				return false, err
			}
			state := a.Native.Read()
			if state.NeedsRecovery || state.Provider == "invalid" {
				if state.Detail != "" {
					return false, errors.New(state.Detail)
				}
				return false, errors.New("agent binding needs recovery")
			}
			plan, err := controller.prepare(ctx, "connect", "", "")
			if err != nil {
				return false, err
			}
			if plan.before.Phase != record.Phase || plan.before.Revision != record.Revision {
				return false, extension.ErrActionChanged
			}
			plan.portRewire = true
			if err := controller.apply(ctx, plan); err != nil {
				return false, err
			}
			return true, nil
		},
	}
	a.detect = func() bool {
		for _, name := range desc.ConfigFiles {
			if isFile(filepath.Join(home, filepath.FromSlash(name))) {
				return true
			}
		}
		if controller.hasPackagedExecutable() {
			if owned() {
				return true
			}
			if base != nil && !base.Detected() && !lookExtensionBin(controller.bin) {
				return false
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, err := controller.packagedExecutablePath(ctx)
			return err == nil
		}
		return owned() || base != nil && base.Detected() || controller.bin != "" && lookExtensionBin(controller.bin)
	}
	run := func(intent, key, value string) error {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if intent == "sync" {
			record, err := controller.observe(ctx)
			if err != nil {
				return err
			}
			if !record.hasOwner() {
				return nil
			}
		}
		plan, err := controller.prepare(ctx, intent, key, value)
		if err != nil {
			return err
		}
		return controller.apply(ctx, plan)
	}
	a.Native = &NativeConnection{
		Read: func() NativeState {
			record, err := read()
			state := NativeState{Provider: "disconnected", Runtime: "available", Fields: map[string]NativeField{},
				ManagedProfile: controller.managesProfile(), ExternalRegistry: controller.hasExternalRegistry()}
			values, connected := record.Values, record.Phase == "owned"
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err == nil && record.Phase != "pending" && (controller.fileOnly() || record.hasOwner()) {
				runtime, runtimeErr := acquireAgentRuntime(ctx, host, item.Plugin, desc)
				err = runtimeErr
				if connected && (controller.managesProfile() || controller.hasExternalRegistry()) && runtimeErr != nil {
					state.NeedsRecovery = true
				}
				if runtime != nil {
					if !controller.fileOnly() && (runtime.entry.Revision != record.PackageRevision || runtime.config != record.ConfigVersion) {
						err = errors.New("agent module changed; sync or reconnect before using it")
					} else {
						opts, optionsErr := controller.options(record, runtime.entry.Manifest, "inspect", "", "")
						err = optionsErr
						if err == nil {
							inspection, inspectErr := extension.NewActions(runtime).AgentInspect(ctx, item.Plugin, sdk.Scope{Operation: "agent.inspect"},
								sdk.AgentInspectRequest{ID: desc.ID, Options: opts}, controller.policy(record))
							state.Detail, err = inspection.Detail, inspectErr
							if controller.fileOnly() {
								values, connected = inspection.Values, inspection.Connected && record.hasOwner()
							}
						}
					}
					runtime.lease.Close()
				}
			}
			if err == nil && connected && (controller.hasExternalRegistry() || desc.Portal != nil) {
				err = extension.ActionSnapshotsMatch(ctx, home, record.Applied)
				if err == nil {
					_, err = controller.launchKey(gateway.URL())
				}
			}
			if err != nil && connected && (controller.hasExternalRegistry() || desc.Portal != nil) {
				state.NeedsRecovery = true
			}
			if record.Phase == "pending" {
				state.NeedsRecovery = err == nil
				err = errors.Join(err, errors.New("agent binding needs recovery"))
			}
			if err != nil {
				state.Provider, state.Runtime, state.Detail = "invalid", "unavailable", err.Error()
			} else if connected {
				state.Provider = "connected"
			}
			for _, field := range desc.Fields {
				state.Fields[field.Key] = NativeField{Value: values[field.Key], Status: state.Provider}
			}
			return state
		},
		Connect: func() error { return run("connect", "", "") },
		Apply: func(key, value string) error {
			if controller.fileOnly() && a.Field(key) == nil {
				return fmt.Errorf("unknown extension agent field %q", key)
			}
			return run("set", key, value)
		},
	}
	var pending *extensionAgentPlan
	var revision string
	a.Native.Disconnect = func() (*DisconnectPlan, error) {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pending, revision = nil, ""
		record, err := controller.read(ctx)
		if err != nil {
			return nil, err
		}
		result := &DisconnectPlan{}
		if !record.hasOwner() {
			return result, nil
		}
		pending, err = controller.prepare(ctx, "disconnect", "", "")
		if err != nil {
			if record.legacy != "" {
				return nil, err
			}
			if controller.fileOnly() && record.Phase == "owned" {
				if _, ownerErr := inspectAgentRuntime(ctx, host, item.Plugin, desc); ownerErr == nil {
					return nil, err
				}
			}
			pending = nil
			result.actionRevision = "recover:" + strconv.FormatUint(record.Revision, 10)
		} else {
			result.actionRevision = pending.action.Preview().Revision
			for _, change := range pending.action.Preview().Files {
				for _, before := range pending.action.Snapshots() {
					if before.Path == change.Path {
						preview := PlannedFile{Path: filepath.Join(home, filepath.FromSlash(change.Path)), Before: before.Body, After: change.Body}
						if desc.Portal != nil {
							preview.Before = []byte("[private agent configuration]\n")
							preview.After = []byte("[original private agent configuration restored]\n")
						}
						result.Files = append(result.Files, preview)
					}
				}
			}
			if pending.shell != nil {
				result.actionRevision += ":" + pending.shell.Revision()
				changes, err := pending.shell.Preview()
				if err != nil {
					return nil, err
				}
				for _, change := range changes {
					result.Files = append(result.Files, PlannedFile{Path: change.Path, Before: change.Before, After: change.After})
				}
			}
		}
		revision = result.Revision(desc.ID)
		return result, nil
	}
	a.Native.Execute = func(plan *DisconnectPlan) error {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		if plan == nil {
			return extension.ErrActionChanged
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if revision != plan.Revision(desc.ID) {
			if plan.actionRevision != "" || len(plan.Files) != 0 || len(plan.Settings) != 0 {
				return extension.ErrActionChanged
			}
			if err := controller.checkRoot(); err != nil {
				return err
			}
			release, err := extensionBindingLock(ctx, "", "ledger", false)
			if err != nil {
				return err
			}
			defer release()
			record, err := controller.observe(ctx)
			if err != nil {
				return err
			}
			if record.hasOwner() {
				return extension.ErrActionChanged
			}
			if record.Phase != "disconnected" {
				return nil
			}
			// Advance the binding even if a concurrent stash writer loses or
			// restores the quit marker. The old revision can never reconnect.
			if record.Revision == ^uint64(0) {
				return errors.New("agent binding revision exhausted")
			}
			ledger, err := extensionBindingRead()
			if err != nil {
				return err
			}
			record.Revision++
			ledger.Records[bindingKey] = record
			return extensionBindingWrite(ledger)
		}
		if pending != nil {
			return controller.apply(ctx, pending)
		}
		record, err := controller.read(ctx)
		if err != nil || plan.actionRevision != "recover:"+strconv.FormatUint(record.Revision, 10) {
			return extension.ErrActionChanged
		}
		return controller.recover(ctx, record.Revision)
	}
	a.Native.ExecuteOffline = a.Native.Execute
	a.Sync = func() error { return run("sync", "", "") }
	if !controller.fileOnly() {
		a.extensionMetadata.syncCatalog = func() error { return controller.syncCatalog(a.Wired) }
	}
	for _, field := range desc.Fields {
		key := field.Key
		a.Fields = append(a.Fields, Field{Key: key, Label: field.Label,
			Get: func() string {
				if controller.fileOnly() {
					return a.Native.Read().Fields[key].Value
				}
				record, _ := read()
				return record.Values[key]
			},
			Set: func(value string) error { return a.Native.Apply(key, value) },
			Options: func(current map[string]string) []Option {
				options := viaMagpie(desc.ID, "magpie/")
				if !controller.fileOnly() {
					return options
				}
				picks := []Option{{Value: "", Label: "default"}}
				if value := current[key]; value != "" {
					picks = append(picks, Option{Value: value, Label: value})
				}
				return append(picks, options...)
			},
		})
	}
	if desc.Portal != nil {
		// A loaded shell function from the preceding launcher still asks Magpie
		// to run the old profile. Refuse it explicitly after ownership switches.
		a.Start = func() Starting {
			return Starting{Bin: controller.bin, Err: fmt.Errorf("the old %s shell function is retired; open a fresh terminal or run `unfunction %s` in zsh, then use the stock CLI after connecting its Magpie profile", controller.bin, controller.bin)}
		}
	} else if launch := controller.spec(); launch != nil {
		if a.Path == "" {
			a.extensionMetadata.inheritedLaunchConfig = launch.config
		}
		a.Start = func() Starting {
			if launch.err != nil {
				return Starting{Bin: controller.bin, Err: launch.err}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			record, err := controller.read(ctx)
			start := Starting{Bin: controller.bin, Plain: slices.Clone(launch.plain),
				PlainUsesPATH: controller.hasPackagedExecutable() && controller.base != nil}
			if err != nil {
				start.Err = err
				return start
			}
			if record.Phase == "" || record.Phase == "disconnected" {
				if controller.hasExternalRegistry() {
					start.Err = errors.New("connect this agent before launching it from the external registry")
				} else if controller.managesProfile() {
					start.Err = errors.New("connect this agent before opening its private profile")
				} else if controller.hasPackagedExecutable() && controller.base == nil {
					start.Path, start.Err = controller.packagedExecutablePath(ctx)
				}
				return start
			}
			var packagedPath string
			var host *extensionAgentRuntime
			if controller.hasPackagedExecutable() {
				// A packaged launcher starts directly. Its module worker belongs
				// to the process serving the gateway, not this launch command.
				host, err = inspectAgentRuntime(ctx, controller.host, item.Plugin, desc)
			} else {
				host, err = acquireAgentRuntime(ctx, controller.host, item.Plugin, desc)
				if err == nil {
					host.lease.Close()
				}
			}
			if err == nil {
				if host.entry.Revision != record.PackageRevision || host.config != record.ConfigVersion {
					err = errors.New("agent module changed; sync or reconnect before launching it")
				} else if controller.hasPackagedExecutable() {
					if err = sdk.CheckCompatibility(host.entry.Manifest); err == nil {
						packagedPath, err = host.manager.AgentExecutable(ctx, host.entry, desc)
					}
				}
			}
			if err == nil && record.Phase != "owned" {
				err = errors.New("agent binding transition is incomplete")
			}
			if err == nil {
				err = extension.ActionSnapshotsMatch(ctx, home, record.Applied)
			}
			if err == nil {
				err = update.ShellFunctionsMatch(record.Shells, true)
			}
			address, key := gateway.URL(), ""
			if err == nil && !controller.managesProfile() {
				key, err = controller.launchKey(address)
			}
			start.Err = err
			if err == nil {
				start.Path = packagedPath
				start.Active, start.Env, start.Args = true, launch.vars(address, key), slices.Clone(launch.args)
				start.Model, start.Flag = record.Values["model"], launch.flag
			}
			return start
		}
		if !controller.hasExternalRegistry() {
			a.Launch = func() string { return "magpie " + desc.ID + " run" }
		}
		a.Typed = func() string {
			if !controller.hasExternalRegistry() && owned() {
				return controller.bin
			}
			return ""
		}
	}
	return a
}
