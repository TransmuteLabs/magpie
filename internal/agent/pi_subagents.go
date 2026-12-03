package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/extension"
	builtinpi "github.com/yetone/magpie/internal/extension/builtin/pi"
	"github.com/yetone/magpie/internal/lazyre"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// Pi has no subagents of its own; the pi-subagents extension
// (npm pi-subagents, github.com/nicobailon/pi-subagents) gives it them, and
// reads the model every subagent without one of its own runs on from
// subagents.defaultModel in Pi's settings.json (docs/models.md,
// src/agents/agents.js resolveSubagentDefaultModel): a non-empty string,
// "provider/model" taken as written. Unset, a subagent runs on the parent
// session's model. Its own agents (scout, worker, reviewer, oracle…) name
// no model, so the default reaches them all; an agent the user gave a
// model, or subagents.agentOverrides, still wins over it.
const piSubagentKey = builtinpi.SubagentModelKey

// piSubagentsExt matches a Pi package source for pi-subagents:
// npm:pi-subagents, npm:pi-subagents@0.90.0, or a git or path source
// ending in it.
var piSubagentsExt = lazyre.New(`(^|[:/\\])pi-subagents(@[^/\\]*)?(\.git)?(#.*)?$`)

// piSubagentsInstalled says Pi has pi-subagents: listed in settings.json's
// packages (pi install), or in extensions/subagent under the agent folder,
// where its own installer (npx pi-subagents) puts it. A file that can't be
// read is unknown, so not installed.
func piSubagentsInstalled(dir, settings string) bool {
	if piPackageListed(settings, piSubagentsExt.MatchString) {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(dir, "extensions", "subagent", "package.json"))
	if err != nil {
		return false
	}
	var p struct {
		Name string `json:"name"`
	}
	return json.Unmarshal(edit.TrimBOM(raw), &p) == nil && p.Name == "pi-subagents"
}

// piPackageListed says settings.json's "packages" has a source match
// takes: a string, or an object's "source".
func piPackageListed(settings string, match func(string) bool) bool {
	raw, err := os.ReadFile(settings)
	return err == nil && piPackageInSettings(raw, match)
}

func piPackageInSettings(raw []byte, match func(string) bool) bool {
	var s struct {
		Packages []json.RawMessage `json:"packages"`
	}
	if json.Unmarshal(edit.TrimBOM(raw), &s) != nil {
		return false
	}
	for _, p := range s.Packages {
		var src string
		if json.Unmarshal(p, &src) != nil {
			var o struct {
				Source string `json:"source"`
			}
			if json.Unmarshal(p, &o) != nil {
				continue
			}
			src = o.Source
		}
		if match(src) {
			return true
		}
	}
	return false
}

// piOnMagpie says v is one of magpie's models as Pi spells it.
func piOnMagpie(v string) bool {
	ref, ok := strings.CutPrefix(v, magpieID+"/")
	return ok && isMagpie(ref)
}

// piSubagentField is the subagents' model pi-subagents reads, offered once
// it is installed (or a model is set there already). One of magpie's
// brings providers.magpie into models.json as the model field does; what
// the user had there before is kept aside and put back when it is reset
// ("Same as model"), or by Disconnect. Reset with nothing kept, the key
// goes, and the subagents object with it when magpie made it.
func piSubagentField(dir, path string, set func(string) error, models func(cur string) []Option) Field {
	return Field{
		Key: "subagent", Label: "subagents", Quiet: true, Follows: "model",
		Get:      func() string { v, _ := edit.GetJSON(path, piSubagentKey); return v },
		OwnValue: func(v string) bool { return v != "" && !strings.HasPrefix(v, magpieID+"/") },
		Set:      set,
		Options: func(cur map[string]string) []Option {
			if cur["subagent"] == "" && !piSubagentsInstalled(dir, path) {
				return nil
			}
			return models(cur["subagent"])
		},
	}
}

// piSubagentEffortField is the level pi-subagents runs its subagents at.
// The subagents object it is written in may be one magpie made (made, the
// model's stash too), which goes when the last of magpie's keys does.
func piSubagentEffortField(at place, id, dir string, file extension.LinkedActionFile) Field {
	made := at.key(id + ".subagent.made")
	return Field{
		Key: "subagent_effort", Label: "subagent effort", Quiet: true,
		Get: func() string { v, _ := edit.GetJSON(file.Path, builtinpi.SubagentThinkingKey); return v },
		Set: func(v string) error {
			var created, removed bool
			err := extension.ApplyLinkedAgentPlan(v, func(level string, settings sdk.ActionSettings) (sdk.AgentPlan, error) {
				var plan sdk.AgentPlan
				var err error
				plan, created, removed, err = builtinpi.PlanSubagentEffort(level, unstashPeek(made) == "1", settings)
				return plan, err
			}, file)
			if err != nil {
				return err
			}
			if created {
				stash(map[string]string{made: "1"})
			}
			if removed {
				forget(made)
			}
			return nil
		},
		Options: func(cur map[string]string) []Option {
			if cur["subagent_effort"] == "" && !piSubagentsInstalled(dir, file.Path) {
				return nil
			}
			return static(piLevels...)
		},
	}
}
