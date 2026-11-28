package agent

import (
	"bytes"
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/jsonc"

	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/extension"
	builtinclaude "github.com/yetone/magpie/internal/extension/builtin/claude"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func applyClaudeRouteFlags(path string, at place, options builtinclaude.RouteFlagsOptions) error {
	keys := map[builtinclaude.RouteFlag]string{
		builtinclaude.ReviewFlag:  at.key("claude.auto_mode_server"),
		builtinclaude.SearchFlag:  at.key("claude.tool_search"),
		builtinclaude.ExploreFlag: at.key("claude.explore_inherit_cap"),
	}
	pctKey := at.key("claude.compact_pct")
	saved := stashShared()
	options.Previous = make(map[builtinclaude.RouteFlag]string, len(keys))
	for flag, key := range keys {
		if value := saved[key]; value != "" {
			options.Previous[flag] = value
		}
	}
	prevPct := saved[pctKey]
	if !options.Routed && !options.Desktop && len(options.Previous) == 0 && prevPct == "" {
		return nil
	}
	var next map[builtinclaude.RouteFlag]string
	nextPct := prevPct
	err := extension.ApplyLinkedAgentPlan(options, func(options builtinclaude.RouteFlagsOptions, snap sdk.ActionSettings) (sdk.AgentPlan, error) {
		plan, owned, err := builtinclaude.PlanRouteFlags(options, snap)
		if err != nil {
			return sdk.AgentPlan{}, err
		}
		next = owned
		file := snap.Files[0]
		body := file.Body
		if len(plan.Files) > 0 {
			body = plan.Files[0].Body
		}
		key := "env." + claudeCompactPctEnv
		cur := gjson.GetBytes(jsonc.ToJSON(edit.TrimBOM(body)), key).String()
		pctOurs := cur != "" && cur == prevPct
		p := settings.Load().CompactPercent("claude")
		switch {
		case cur != "" && !pctOurs:
			nextPct = ""
		case !options.Routed || p == 0 || p == 100:
			nextPct = ""
			if pctOurs {
				body, err = edit.PatchJSON(body, nil, []string{key})
			}
		default:
			v := strconv.Itoa(p)
			nextPct = v
			if cur != v {
				body, err = edit.PatchJSON(body, []edit.KV{{Path: key, Value: v}}, nil)
			}
		}
		if err != nil {
			return sdk.AgentPlan{}, edit.AtFile(file.Path, err)
		}
		if bytes.Equal(file.Body, body) {
			plan.Files = nil
		} else {
			plan.Files = []sdk.FileChange{{Path: file.Path, BeforeHash: file.BeforeHash, Body: body}}
		}
		return plan, nil
	}, extension.LinkedActionFile{Name: "settings.json", Path: path})
	if err != nil {
		return err
	}
	changed := map[string]string{}
	for flag, key := range keys {
		if next[flag] != options.Previous[flag] {
			changed[key] = next[flag]
		}
	}
	if nextPct != prevPct {
		changed[pctKey] = nextPct
	}
	if len(changed) > 0 {
		stash(changed)
	}
	return nil
}
