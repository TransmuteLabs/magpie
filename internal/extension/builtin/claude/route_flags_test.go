package claude

import (
	"testing"

	"github.com/tidwall/gjson"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestPlanRouteFlagsKeepsUserCompaction(t *testing.T) {
	path := "env." + string(CompactPctFlag)
	previous := map[RouteFlag]string{CompactPctFlag: "65"}
	for _, fixture := range []struct {
		name, value, want, owned string
	}{
		{"managed string", `"65"`, `"75"`, "75"},
		{"user number", "65", "65", ""},
		{"user empty", `""`, `""`, ""},
		{"user null", "null", "null", ""},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			file := sdk.ActionSettingFile{Path: "settings.json", BeforeHash: "fixture",
				Body: []byte(`{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":` + fixture.value + `}}`)}
			plan, owned, err := PlanRouteFlags(RouteFlagsOptions{
				Routed: true, CompactPercent: 75, Previous: previous,
			}, sdk.ActionSettings{Files: []sdk.ActionSettingFile{file}})
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Files) != 1 {
				t.Fatalf("expected one combined change, got %d", len(plan.Files))
			}
			body := plan.Files[0].Body
			if compact := gjson.GetBytes(body, path).Raw; compact != fixture.want || owned[CompactPctFlag] != fixture.owned {
				t.Fatalf("compaction = %s, ownership = %q", compact, owned[CompactPctFlag])
			}
			if gjson.GetBytes(body, "env."+string(SearchFlag)).String() != "true" {
				t.Fatal("the same plan lost the routed search setting")
			}
		})
	}
}
