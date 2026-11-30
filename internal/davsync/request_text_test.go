package davsync

import (
	"testing"

	"github.com/yetone/magpie/internal/backup"
	"github.com/yetone/magpie/internal/settings"
)

func TestRequestTextGenerationExcludedFromSettingsSyncHash(t *testing.T) {
	a := backup.Bundle{Settings: &settings.Settings{HideRequestText: true, RequestTextGeneration: "gen-a"}}
	b := backup.Bundle{Settings: &settings.Settings{HideRequestText: true, RequestTextGeneration: "gen-b"}}
	if hashes(a)["settings"] != hashes(b)["settings"] {
		t.Fatal("local RequestTextGeneration changed the synced settings hash")
	}

	shown := backup.Bundle{Settings: &settings.Settings{HideRequestText: false, RequestTextGeneration: "gen-a"}}
	if hashes(a)["settings"] == hashes(shown)["settings"] {
		t.Fatal("synced HideRequestText did not change the settings hash")
	}

	def := settings.Defaults()
	def.RequestTextGeneration = "gen-local"
	if !unset(backup.Bundle{Settings: &def}, "settings") {
		t.Fatal("local RequestTextGeneration marked default settings as non-empty")
	}
	if unset(a, "settings") {
		t.Fatal("HideRequestText was treated as unset")
	}
}
