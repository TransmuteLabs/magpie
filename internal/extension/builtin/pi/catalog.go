package pi

import (
	"errors"
	"fmt"
	"slices"

	"github.com/tidwall/gjson"
	"github.com/yetone/magpie/internal/edit"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type CatalogSelection struct {
	Model   string
	Refresh func(current string) any
}

type SubagentSelection struct {
	Model         string
	RemoveSection bool
	Refresh       func(current string) any
	DropCatalog   bool
}

// PlanSubagent reports whether the owned settings section is absent after the change.
func PlanSubagent(options SubagentSelection, settings sdk.ActionSettings) (sdk.AgentPlan, bool, error) {
	files := settings.Files
	if len(files) != 2 || files[0].Path != SettingsFile || files[1].Path != CatalogFile {
		return sdk.AgentPlan{}, false, errors.New("Pi subagent selection requires settings and catalog snapshots")
	}
	const key = "providers.magpie"
	var plan sdk.AgentPlan
	if options.Refresh != nil {
		current := parseSettings(files[1].Body).Get(key)
		value := options.Refresh(current.Raw)
		if !edit.SameJSON(current.Raw, value) {
			if err := patch(&plan, files[1], []edit.KV{{Path: key, Value: value}}, nil); err != nil {
				return sdk.AgentPlan{}, false, err
			}
		}
	} else if options.DropCatalog {
		if err := patch(&plan, files[1], nil, []string{key}); err != nil {
			return sdk.AgentPlan{}, false, err
		}
	}
	var set []edit.KV
	var remove []string
	var removed bool
	if options.Model != "" {
		set = []edit.KV{{Path: SubagentModelKey, Value: options.Model}}
	} else {
		subagents := parseSettings(files[0].Body).Get("subagents")
		remove = subagentRemoval(subagents, "defaultModel", options.RemoveSection)
		removed = options.RemoveSection && (!subagents.Exists() || remove[0] == "subagents")
	}
	if err := patch(&plan, files[0], set, remove); err != nil {
		return sdk.AgentPlan{}, false, err
	}
	return plan, removed, nil
}

const SubagentThinkingKey = "subagents.defaultThinking"

// PlanSubagentEffort also reports changes to the section so the caller can
// update its ownership marker after the settings write is accepted.
func PlanSubagentEffort(level string, removeSection bool, settings sdk.ActionSettings) (sdk.AgentPlan, bool, bool, error) {
	var plan sdk.AgentPlan
	if len(settings.Files) != 1 || settings.Files[0].Path != SettingsFile {
		return plan, false, false, errors.New("Pi subagent effort requires a settings snapshot")
	}
	file := settings.Files[0]
	subagents := parseSettings(file.Body).Get("subagents")
	if level == "" {
		remove := subagentRemoval(subagents, "defaultThinking", removeSection)
		removed := removeSection && (!subagents.Exists() || remove[0] == "subagents")
		err := patch(&plan, file, nil, remove)
		return plan, false, removed, err
	}
	if !slices.Contains(thinkingLevels, level) {
		return plan, false, false, fmt.Errorf("%q is not one of Pi's thinking levels", level)
	}
	if subagents.Get("defaultThinking").String() == level {
		return plan, false, false, nil
	}
	err := patch(&plan, file, []edit.KV{{Path: SubagentThinkingKey, Value: level}}, nil)
	return plan, !subagents.Exists(), false, err
}

func subagentRemoval(subagents gjson.Result, key string, removeSection bool) []string {
	if removeSection && subagents.IsObject() {
		entries := subagents.Map()
		if len(entries) == 0 || len(entries) == 1 && entries[key].Exists() {
			return []string{"subagents"}
		}
	}
	return []string{"subagents." + key}
}

const CatalogBackupFile = "models.json.before-pi-magpie"

type LiveCatalog struct {
	Model string
	Owns  func(current string) bool
	Scope func(ScopeSettings) ([]string, bool)
}

func PlanLiveCatalog(options LiveCatalog, settings sdk.ActionSettings) (sdk.AgentPlan, error) {
	files := settings.Files
	if len(files) != 3 || files[0].Path != SettingsFile || files[1].Path != CatalogFile ||
		files[2].Path != CatalogBackupFile || options.Owns == nil {
		return sdk.AgentPlan{}, errors.New("Pi live catalog requires settings, catalog and backup snapshots")
	}
	const key = "providers.magpie"
	current := parseSettings(files[1].Body).Get(key)
	drop := current.Exists() && options.Owns(current.Raw)
	var plan sdk.AgentPlan
	if drop {
		backup := files[2]
		if !backup.Exists {
			plan.Files = append(plan.Files, sdk.FileChange{Path: backup.Path, BeforeHash: backup.BeforeHash, Body: files[1].Body})
		}
		if err := patch(&plan, files[1], nil, []string{key}); err != nil {
			return sdk.AgentPlan{}, err
		}
	}
	var config sdk.AgentPlan
	var err error
	switch {
	case options.Model != "":
		config, err = PlanModel(options.Model, sdk.ActionSettings{Files: files[:1]})
	case options.Scope != nil && !drop:
		config, err = PlanScope(options.Scope, sdk.ActionSettings{Files: files[:2]})
	}
	if err != nil {
		return sdk.AgentPlan{}, err
	}
	plan.Files = append(plan.Files, config.Files...)
	return plan, nil
}

func PlanCatalogSelection(options CatalogSelection, settings sdk.ActionSettings) (sdk.AgentPlan, error) {
	if options.Model == "" || options.Refresh == nil || len(settings.Files) != 2 ||
		settings.Files[0].Path != SettingsFile || settings.Files[1].Path != CatalogFile {
		return sdk.AgentPlan{}, errors.New("Pi catalog selection requires a model, settings and catalog")
	}
	model, err := PlanModel(options.Model, sdk.ActionSettings{Files: settings.Files[:1]})
	if err != nil {
		return sdk.AgentPlan{}, err
	}
	const key = "providers.magpie"
	file := settings.Files[1]
	current := parseSettings(file.Body).Get(key)
	value := options.Refresh(current.Raw)
	var plan sdk.AgentPlan
	if !edit.SameJSON(current.Raw, value) {
		if err := patch(&plan, file, []edit.KV{{Path: key, Value: value}}, nil); err != nil {
			return sdk.AgentPlan{}, err
		}
	}
	plan.Files = append(plan.Files, model.Files...)
	return plan, nil
}

func PlanCatalogPick(build func(current string) (any, error), settings sdk.ActionSettings) (sdk.AgentPlan, error) {
	var plan sdk.AgentPlan
	if len(settings.Files) != 1 || settings.Files[0].Path != CatalogFile {
		return plan, errors.New("Pi protocol action requires a models.json snapshot")
	}
	const key = "providers.magpie"
	file := settings.Files[0]
	current := parseSettings(file.Body).Get(key)
	if !current.Exists() {
		return plan, nil
	}
	want, err := build(current.Raw)
	if err != nil {
		return plan, err
	}
	if edit.SameJSON(current.Raw, want) {
		return plan, nil
	}
	err = patch(&plan, file, []edit.KV{{Path: key, Value: want}}, nil)
	return plan, err
}

type CatalogSync struct {
	Refresh func(current string) (any, error)
	Scope   func(ScopeSettings) ([]string, bool)
}

func PlanCatalogSync(options CatalogSync, settings sdk.ActionSettings) (sdk.AgentPlan, error) {
	if len(settings.Files) != 2 || settings.Files[0].Path != SettingsFile || settings.Files[1].Path != CatalogFile {
		return sdk.AgentPlan{}, errors.New("Pi catalog Sync requires settings and catalog snapshots")
	}
	var plan sdk.AgentPlan
	if options.Refresh != nil {
		var err error
		plan, err = PlanCatalogPick(options.Refresh, sdk.ActionSettings{Files: settings.Files[1:]})
		if err != nil {
			return sdk.AgentPlan{}, err
		}
	}
	scopeInput := [2]sdk.ActionSettingFile{settings.Files[0], settings.Files[1]}
	if len(plan.Files) > 0 {
		scopeInput[1].Body = plan.Files[0].Body
	}
	scope, err := PlanScope(options.Scope, sdk.ActionSettings{Files: scopeInput[:]})
	if err != nil {
		return sdk.AgentPlan{}, err
	}
	plan.Files = append(plan.Files, scope.Files...)
	return plan, nil
}
