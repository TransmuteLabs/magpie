package grok

import (
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/edit"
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

func TestThroughChangesOnlyOwnedURLs(t *testing.T) {
	const gateway = "http://127.0.0.1:3425/v1"
	const prefix = "http://127.0.0.1:8787/bili/"
	const raw = `[model."magpie/z"]
base_url = "z-url" # keep this comment
api_key = "z-key"
[model."private"]
base_url = "private-url"
[model."magpie/no-url"]
name = "local"
[model."magpie/a"]
base_url = "a-url"
api_key = "a-key"
`
	had, err := ReadModelSettings([]byte(raw))
	if err != nil || had.FirstURL() != "a-url" {
		t.Fatalf("first owned URL = %q, error %v", had.FirstURL(), err)
	}
	file := sdk.ActionSettingFile{Path: SettingsFile, BeforeHash: "snapshot", Body: []byte(raw)}
	options := Options{Action: Through, Name: "Grok Build", Prefix: prefix, GatewayURL: gateway}
	for _, route := range []string{prefix, ""} {
		options.Prefix = route
		plan, recovery, err := Plan(options, sdk.ActionSettings{Files: []sdk.ActionSettingFile{file}})
		if err != nil || len(plan.Files) != 1 || recovery != (Recovery{}) {
			t.Fatalf("Through(%q): plan files %d, recovery %+v, error %v", route, len(plan.Files), recovery, err)
		}
		change := plan.Files[0]
		want := strings.NewReplacer("z-url", route+gateway, "a-url", route+gateway).Replace(raw)
		if change.Path != SettingsFile || change.BeforeHash != file.BeforeHash || string(change.Body) != want {
			t.Fatalf("Through(%q) changed the wrong snapshot or fields: %+v\n%s", route, change, change.Body)
		}
		file.Body = change.Body
	}
	plan, _, err := Plan(options, sdk.ActionSettings{Files: []sdk.ActionSettingFile{file}})
	if err != nil || len(plan.Files) != 0 {
		t.Fatalf("already direct: %d changes, error %v", len(plan.Files), err)
	}
	for _, body := range []string{"", "[model.other]\nbase_url = 'private-url'", "[model.\"magpie/a\"]\nname = 'local'", "["} {
		file.Body = []byte(body)
		plan, _, err := Plan(options, sdk.ActionSettings{Files: []sdk.ActionSettingFile{file}})
		if err == nil || len(plan.Files) != 0 {
			t.Fatalf("Through accepted unusable config %q: %+v, %v", body, plan, err)
		}
	}
}

func TestCatalogRecoversPrefixFromSnapshot(t *testing.T) {
	const gateway = "http://127.0.0.1:3425/v1"
	const prefix = "http://127.0.0.1:8787/bili/"
	const oldURL = prefix + "http://127.0.0.1:19425/v1"
	const raw = "[model.\"magpie/z\"]\nbase_url = '" + oldURL + "'\n[model.\"magpie/a\"]\nbase_url = 'other'\n"
	for _, action := range []Action{SelectModel, SyncCatalog} {
		var tried []string
		options := Options{
			Action: action, Value: "magpie/new", GatewayModel: "new",
			Catalog: func() Catalog {
				return Catalog{URL: gateway, Key: "bare-gateway-key", Models: []catalog.Model{{ID: "new"}}}
			},
			RecoverPrefix: func(saved, bare string) string {
				if bare != gateway {
					t.Fatalf("recovery received gateway %q, want %q", bare, gateway)
				}
				tried = append(tried, saved)
				if saved == oldURL {
					return prefix
				}
				return ""
			},
		}
		file := sdk.ActionSettingFile{Path: SettingsFile, Body: []byte(raw), BeforeHash: "snapshot"}
		plan, _, err := Plan(options, sdk.ActionSettings{Files: []sdk.ActionSettingFile{file}})
		if err != nil || len(plan.Files) != 1 || !slices.Equal(tried, []string{"other", oldURL}) {
			t.Fatalf("action %d: tried %v, changes %d, error %v", action, tried, len(plan.Files), err)
		}
		_, table, err := edit.ReadTOMLTableSnapshot(SettingsFile, plan.Files[0].Body, `model."magpie/new"`)
		if err != nil {
			t.Fatal(err)
		}
		if url, key := table.Scalar("base_url"), table.Scalar("api_key"); url != prefix+gateway || key != "bare-gateway-key" {
			t.Fatalf("action %d wrote URL %q, key %q", action, url, key)
		}
	}
}
