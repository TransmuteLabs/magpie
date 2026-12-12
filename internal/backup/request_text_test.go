package backup

import (
	"testing"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/settings"
)

func TestRestoreAppliesHideRequestTextAndKeepsLocalGeneration(t *testing.T) {
	home(t)
	if err := settings.Save(settings.Settings{Theme: "light"}); err != nil {
		t.Fatal(err)
	}

	// Restoring a bundle with HideRequestText enables hiding and generates a fresh local generation.
	incomingHidden := settings.Settings{Theme: "dark", HideRequestText: true, RequestTextGeneration: "remote-gen"}
	if r, err := Restore(Bundle{Version: 1, Settings: &incomingHidden}, Parts{Settings: true}); err != nil || !r.Settings {
		t.Fatalf("restore hidden: %+v, %v", r, err)
	}
	got := settings.Load()
	if !got.HideRequestText || got.RequestTextGeneration == "" || got.RequestTextGeneration == "remote-gen" {
		t.Fatalf("restored hidden policy: %+v", got)
	}
	localGen := got.RequestTextGeneration

	// Restoring a bundle with HideRequestText false shows previews again while preserving local generation.
	incomingShown := settings.Settings{Theme: "light", ShowRequestText: true, RequestTextGeneration: "other-remote"}
	if r, err := Restore(Bundle{Version: 1, Settings: &incomingShown}, Parts{Settings: true}); err != nil || !r.Settings {
		t.Fatalf("restore shown: %+v, %v", r, err)
	}
	got = settings.Load()
	if got.HideRequestText || got.ShowRequestText || got.RequestTextGeneration != localGen {
		t.Fatalf("restored shown policy lost local generation: %+v (want %q)", got, localGen)
	}

	// A gateway-keys-only bundle without Settings preserves the current on-disk HideRequestText policy.
	if err := settings.SaveForm(settings.Settings{HideRequestText: true}, true); err != nil {
		t.Fatal(err)
	}
	gen2 := settings.Load().RequestTextGeneration
	emptyKeys := []access.Key{}
	if r, err := Restore(Bundle{Version: 1, Keys: true, GatewayKeys: &emptyKeys}, Parts{Settings: true}); err != nil || !r.Settings {
		t.Fatalf("restore gateway-keys-only: %+v, %v", r, err)
	}
	got = settings.Load()
	if !got.HideRequestText || got.RequestTextGeneration != gen2 {
		t.Fatalf("gateway-keys-only restore changed HideRequestText or generation: %+v (want %q)", got, gen2)
	}
}
