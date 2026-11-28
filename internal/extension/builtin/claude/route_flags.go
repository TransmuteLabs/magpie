package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/jsonc"
	"github.com/yetone/magpie/internal/edit"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type RouteFlag string

const (
	// Claude Code interprets this as a percentage of its auto-compact window.
	CompactPctFlag RouteFlag = "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"
	ExploreFlag    RouteFlag = "CLAUDE_CODE_DISABLE_EXPLORE_INHERIT_CAP"
	ReviewFlag     RouteFlag = "CLAUDE_CODE_AUTO_MODE_SERVER"
	SearchFlag     RouteFlag = "ENABLE_TOOL_SEARCH"
)

type RouteFlagsOptions struct {
	Routed         bool
	SuppressReview bool
	Desktop        bool
	CompactPercent int
	Previous       map[RouteFlag]string
}

func PlanRouteFlags(options RouteFlagsOptions, settings sdk.ActionSettings) (sdk.AgentPlan, map[RouteFlag]string, error) {
	if len(settings.Files) != 1 || settings.Files[0].Path != "settings.json" {
		return sdk.AgentPlan{}, nil, errors.New("Claude route flags action requires a settings.json snapshot")
	}
	file := settings.Files[0]
	plain := jsonc.ToJSON(edit.TrimBOM(file.Body))
	root := gjson.ParseBytes(plain)
	if len(bytes.TrimSpace(plain)) > 0 && (!json.Valid(plain) || !root.IsObject()) {
		return sdk.AgentPlan{}, nil, edit.AtFile(file.Path, errors.New("invalid Claude settings JSON/JSONC"))
	}
	compactValue := ""
	if options.CompactPercent > 0 && options.CompactPercent < 100 {
		compactValue = strconv.Itoa(options.CompactPercent)
	}
	type flagPolicy struct {
		flag    RouteFlag
		value   string
		install bool
	}
	policies := []flagPolicy{
		{ReviewFlag, "0", options.Routed && options.SuppressReview},
		{SearchFlag, "true", options.Routed},
		{ExploreFlag, "1", options.Desktop},
		{CompactPctFlag, compactValue, options.Routed && compactValue != ""},
	}

	next := make(map[RouteFlag]string, len(policies))
	var set []edit.KV
	var remove []string
	for _, policy := range policies {
		key := "env." + string(policy.flag)
		current := root.Get(key)
		value := current.String()
		owned := value != "" && value == options.Previous[policy.flag] &&
			(policy.flag != ExploreFlag || value == policy.value) &&
			(policy.flag != CompactPctFlag || current.Type == gjson.String)
		switch {
		case !policy.install:
			if owned {
				remove = append(remove, key)
			}
		case owned && value == policy.value:
			next[policy.flag] = value
		case !owned && (value != "" || current.Exists() && policy.flag != ReviewFlag):
		default:
			set = append(set, edit.KV{Path: key, Value: policy.value})
			next[policy.flag] = policy.value
		}
	}
	if len(set) == 0 && len(remove) == 0 {
		return sdk.AgentPlan{}, next, nil
	}
	body, err := edit.PatchJSON(file.Body, set, remove)
	if err != nil {
		return sdk.AgentPlan{}, nil, edit.AtFile(file.Path, err)
	}
	if bytes.Equal(file.Body, body) {
		return sdk.AgentPlan{}, next, nil
	}
	return sdk.AgentPlan{Files: []sdk.FileChange{{Path: file.Path, BeforeHash: file.BeforeHash, Body: body}}}, next, nil
}
