package settings

import "testing"

func TestHideRequestTextSurvivesStaleOrdinarySave(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := Save(Settings{}); err != nil {
		t.Fatal(err)
	}

	staleShown := Load()
	if err := SaveForm(Settings{HideRequestText: true}, true); err != nil {
		t.Fatal(err)
	}
	hidden := Load()
	if !hidden.HideRequestText || hidden.RequestTextGeneration == "" {
		t.Fatalf("explicit hide did not save policy and generation: %+v", hidden)
	}

	staleShown.Theme = "dark"
	if err := Save(staleShown); err != nil {
		t.Fatal(err)
	}
	got := Load()
	if !got.HideRequestText || got.RequestTextGeneration != hidden.RequestTextGeneration || got.Theme != "dark" {
		t.Fatalf("stale ordinary save overwrote hidden policy: %+v (want generation %q)", got, hidden.RequestTextGeneration)
	}
	if !ReadRequestTextPolicy().Hidden {
		t.Fatal("request-text policy did not remain hidden after stale ordinary save")
	}

	staleHidden := Load()
	if err := SaveForm(Settings{Theme: "dark"}, true); err != nil {
		t.Fatal(err)
	}
	shown := Load()
	if shown.HideRequestText || shown.RequestTextGeneration != hidden.RequestTextGeneration {
		t.Fatalf("explicit show lost invalidation generation: %+v (want %q)", shown, hidden.RequestTextGeneration)
	}

	staleHidden.Theme = "light"
	if err := Save(staleHidden); err != nil {
		t.Fatal(err)
	}
	got = Load()
	if got.HideRequestText || got.RequestTextGeneration != hidden.RequestTextGeneration || got.Theme != "light" {
		t.Fatalf("stale ordinary save restored hidden policy or changed generation: %+v (want %q)", got, hidden.RequestTextGeneration)
	}
	if ReadRequestTextPolicy().Hidden {
		t.Fatal("request-text policy turned hidden after stale ordinary save")
	}

	if err := Edit(func(s *Settings) error {
		s.HideRequestText = true
		s.Lang = "en"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got = Load()
	if got.HideRequestText || got.RequestTextGeneration != hidden.RequestTextGeneration || got.Lang != "en" {
		t.Fatalf("ordinary Edit changed request-text visibility or generation: %+v (want %q)", got, hidden.RequestTextGeneration)
	}

	if err := SaveForm(Settings{HideRequestText: true}, true); err != nil {
		t.Fatal(err)
	}
	second := Load()
	if !second.HideRequestText || second.RequestTextGeneration == "" || second.RequestTextGeneration == hidden.RequestTextGeneration {
		t.Fatalf("re-hiding did not rotate generation: got %q, previous %q", second.RequestTextGeneration, hidden.RequestTextGeneration)
	}
}

func TestKeepOwnPreservesRequestTextGenerationOnly(t *testing.T) {
	from := Settings{HideRequestText: true, RequestTextGeneration: "remote-gen"}
	from.KeepOwn(Settings{})
	if !from.HideRequestText {
		t.Fatal("KeepOwn dropped synced HideRequestText")
	}
	if from.RequestTextGeneration != "" {
		t.Fatalf("KeepOwn kept remote RequestTextGeneration: %q", from.RequestTextGeneration)
	}
	from.KeepOwn(Settings{RequestTextGeneration: "local-gen"})
	if !from.HideRequestText || from.RequestTextGeneration != "local-gen" {
		t.Fatalf("KeepOwn did not preserve local RequestTextGeneration: %+v", from)
	}
}
