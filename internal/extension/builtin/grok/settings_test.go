package grok

import (
	"testing"

	"github.com/yetone/magpie/internal/catalog"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestPlanUsesConfiguredCompactPercent(t *testing.T) {
	options := Options{
		Action: SelectModel, Value: "magpie/provider/model", GatewayModel: "provider/model",
		Catalog: func() Catalog {
			return Catalog{
				URL: "http://127.0.0.1:1/v1", Key: "fixture", CompactPercent: 65,
				Models: []catalog.Model{
					{ID: "provider/model", Context: 1000000, Compact: 300000},
					{ID: "provider/whole", Context: 200000},
				},
				Working: func(window int) int { return window },
			}
		},
	}
	file := sdk.ActionSettingFile{Path: SettingsFile, BeforeHash: "fixture"}
	plan, recovery, err := Plan(options, sdk.ActionSettings{Files: []sdk.ActionSettingFile{file}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 1 {
		t.Fatalf("expected one catalog write, got %d", len(plan.Files))
	}
	had, err := ReadModelSettings(plan.Files[0].Body)
	if err != nil {
		t.Fatal(err)
	}
	if had.Percents["provider/model"] != 19 || had.Percents["provider/whole"] != 65 ||
		recovery.Percents != `{"provider/model":19,"provider/whole":65}` {
		t.Fatalf("incorrect model thresholds or recovery: %v %s", had.Percents, recovery.Percents)
	}
}
