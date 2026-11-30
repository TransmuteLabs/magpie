package claude

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/jsonc"
	"github.com/yetone/magpie/internal/agentenv"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/lazyre"
	sdk "github.com/yetone/magpie/pkg/extension"
)

var tierLabelSuffixes = []string{"_NAME", "_DESCRIPTION", "_SUPPORTED_CAPABILITIES"}

func TierModelEnv(tier string) string {
	return "ANTHROPIC_DEFAULT_" + strings.ToUpper(tier) + "_MODEL"
}

var versionedTierAliasRE = lazyre.New(`^(opus|sonnet|haiku|fable)-[0-9]+(?:-[0-9]+)?-[0-9]{8}$`)

// VersionedTierAlias recognizes Claude Code 2.1.316's dated tier aliases.
func VersionedTierAlias(model string) string {
	model = strings.TrimSuffix(model, "[1m]")
	m := versionedTierAliasRE.FindStringSubmatch(strings.ToLower(model))
	if len(m) != 2 {
		return ""
	}
	return m[1]
}

// MainModelSetting returns the effective value and the environment setting
// that supplied it, if any.
func MainModelSetting(model string, env func(string) string) (value, source string) {
	tier := strings.TrimSuffix(model, "[1m]")
	switch tier {
	case "opus", "sonnet", "haiku", "fable":
	default:
		tier = VersionedTierAlias(tier)
	}
	if tier != "" {
		source = TierModelEnv(tier)
		model = env(source)
	}
	if model != "" {
		return model, source
	}
	if model = env("ANTHROPIC_MODEL"); model != "" {
		return model, "ANTHROPIC_MODEL"
	}
	source = TierModelEnv("sonnet")
	return env(source), source
}

func TierLabelKeys(tiers []string) []string {
	keys := make([]string, 0, len(tiers)*len(tierLabelSuffixes))
	for _, tier := range tiers {
		for _, suffix := range tierLabelSuffixes {
			keys = append(keys, TierModelEnv(tier)+suffix)
		}
	}
	return keys
}

func CloudSwitchOn(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

type RouteEnvOptions struct {
	Tiers                 []string
	FirstTierPass         bool
	ReplaceOriginalLabels bool
	NextTiers             map[string]string
	MatchesTierModel      func(current, next string) bool
	AdoptClassifier       func(current string) (original string, remove bool)
}

type RouteEnvResult struct {
	CloudSwitches         []CloudSwitch
	OriginalLabels        map[string]string
	CheckedLabels         bool
	ReplaceOriginalLabels bool
	OriginalClassifier    *string
}

func PlanRouteEnv(options RouteEnvOptions, settings sdk.ActionSettings) (sdk.AgentPlan, RouteEnvResult, error) {
	if len(settings.Files) != 1 || settings.Files[0].Path != "settings.json" {
		return sdk.AgentPlan{}, RouteEnvResult{}, errors.New("Claude route environment action requires a settings.json snapshot")
	}
	file := settings.Files[0]
	current := gjson.ParseBytes(jsonc.ToJSON(edit.TrimBOM(file.Body)))
	remove, result := routeEnvChanges(options, current)
	if len(remove) == 0 {
		return sdk.AgentPlan{}, result, nil
	}
	body, err := edit.PatchJSON(file.Body, nil, remove)
	if err != nil {
		return sdk.AgentPlan{}, RouteEnvResult{}, edit.AtFile(file.Path, err)
	}
	return routeSettingsPlan(file, body), result, nil
}

func routeEnvChanges(options RouteEnvOptions, current gjson.Result) ([]string, RouteEnvResult) {
	var remove []string
	result := RouteEnvResult{
		CheckedLabels: options.FirstTierPass, ReplaceOriginalLabels: options.ReplaceOriginalLabels,
	}
	if options.AdoptClassifier != nil {
		const path = "env." + AutoModeEnv
		original, drop := options.AdoptClassifier(current.Get(path).String())
		result.OriginalClassifier = &original
		if drop {
			remove = append(remove, path)
		}
	}
	for _, name := range agentenv.ClaudeProviders {
		path := "env." + name
		value := current.Get(path)
		if CloudSwitchOn(value.String()) {
			remove = append(remove, path)
			result.CloudSwitches = append(result.CloudSwitches, CloudSwitch{Name: name, Original: json.RawMessage(value.Raw)})
		}
	}
	for _, tier := range options.Tiers {
		model := TierModelEnv(tier)
		stays := options.NextTiers == nil
		if !stays {
			existing, next := current.Get("env."+model).String(), options.NextTiers[tier]
			stays = existing == next
			if options.MatchesTierModel != nil {
				stays = options.MatchesTierModel(existing, next)
			}
		}
		removeLabels := options.FirstTierPass || !stays
		if !removeLabels && !options.ReplaceOriginalLabels {
			continue
		}
		for _, suffix := range tierLabelSuffixes {
			name := model + suffix
			path := "env." + name
			label := current.Get(path)
			if removeLabels && label.Exists() {
				remove = append(remove, path)
			}
			if value := label.String(); options.ReplaceOriginalLabels || options.FirstTierPass && value != "" {
				if result.OriginalLabels == nil {
					result.OriginalLabels = map[string]string{}
				}
				result.OriginalLabels[name] = value
			}
		}
	}
	return remove, result
}
