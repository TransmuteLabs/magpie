package agent

import (
	"github.com/yetone/magpie/internal/extension"
	builtinclaude "github.com/yetone/magpie/internal/extension/builtin/claude"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func applyClaudeRouteFlags(path string, at place, options builtinclaude.RouteFlagsOptions) error {
	keys := map[builtinclaude.RouteFlag]string{
		builtinclaude.ReviewFlag:     at.key("claude.auto_mode_server"),
		builtinclaude.SearchFlag:     at.key("claude.tool_search"),
		builtinclaude.ExploreFlag:    at.key("claude.explore_inherit_cap"),
		builtinclaude.CompactPctFlag: at.key("claude.compact_pct"),
	}
	saved := stashShared()
	options.Previous = make(map[builtinclaude.RouteFlag]string, len(keys))
	for flag, key := range keys {
		if value := saved[key]; value != "" {
			options.Previous[flag] = value
		}
	}
	if !options.Routed && !options.Desktop && len(options.Previous) == 0 {
		return nil
	}
	if options.Routed && options.CompactPercent == 0 {
		options.CompactPercent = settings.Load().CompactPercent("claude")
	}
	var next map[builtinclaude.RouteFlag]string
	err := extension.ApplyLinkedAgentPlan(options, func(options builtinclaude.RouteFlagsOptions, snapshot sdk.ActionSettings) (sdk.AgentPlan, error) {
		plan, owned, err := builtinclaude.PlanRouteFlags(options, snapshot)
		if err != nil {
			return sdk.AgentPlan{}, err
		}
		next = owned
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
	if len(changed) > 0 {
		stash(changed)
	}
	return nil
}
