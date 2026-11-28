package qwen

import (
	"bytes"
	"slices"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/jsonc"
	"github.com/yetone/magpie/internal/edit"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestPlanCompactPercent(t *testing.T) {
	opt := Options{
		Through: true, Choice: "provider/model", Gateway: "http://127.0.0.1:1/v1", Key: "fixture",
		CompactPercent: 65,
		Catalog: func() []Entry {
			return []Entry{{ID: "provider/model", Name: "provider/model", EnvKey: EnvKey}}
		},
	}
	file := sdk.ActionSettingFile{
		Path: SettingsFile, BeforeHash: "fixture", Exists: true,
		Body: []byte("\ufeff{\n  // leave this in place\n  \"context\": {\"other\": true}\n}\n"),
	}
	apply := func() (gjson.Result, Recovery) {
		t.Helper()
		plan, recovery, err := Plan(opt, sdk.ActionSettings{Files: []sdk.ActionSettingFile{file}})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Files) > 0 {
			file.Body = plan.Files[0].Body
		}
		if !bytes.HasPrefix(file.Body, []byte("\ufeff")) ||
			!bytes.Contains(file.Body, []byte("// leave this in place")) {
			t.Fatal("compaction planning changed the file's BOM or comment")
		}
		clean := jsonc.ToJSON(edit.TrimBOM(file.Body))
		if !gjson.GetBytes(clean, "context.other").Bool() {
			t.Fatal("compaction planning lost a sibling setting")
		}
		return gjson.GetBytes(clean, CompactPct), recovery
	}

	if value, recovery := apply(); value.Type != gjson.Number || value.Num != .65 || recovery.Save[CompactPct] != "0.65" {
		t.Fatalf("connect did not set and remember the numeric threshold: %v, %+v", value, recovery)
	}
	opt.Sync, opt.CompactPercent = true, 100
	opt.Previous = map[string]string{CompactPct: "0.65"}
	if value, recovery := apply(); value.Exists() || !slices.Contains(recovery.Forget, CompactPct) {
		t.Fatalf("reset did not clear the owned threshold: %v, %+v", value, recovery)
	}
	body, err := edit.PatchJSON(file.Body, []edit.KV{{Path: CompactPct, Value: nil}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	file.Body = body
	opt.CompactPercent = 65
	if value, recovery := apply(); !value.Exists() || value.Type != gjson.Null || !slices.Contains(recovery.Forget, CompactPct) {
		t.Fatalf("sync did not keep the user's null threshold and forget stale ownership: %v, %+v", value, recovery)
	}
}
