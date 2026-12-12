package settings

import (
	"os"
	"testing"
)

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

func TestKeepOwnPreservesRequestTextConsent(t *testing.T) {
	for _, local := range []bool{true, false} {
		from := Settings{ShowRequestText: !local}
		from.KeepOwn(Settings{ShowRequestText: local})
		if from.ShowRequestText != local {
			t.Errorf("KeepOwn changed the local choice of showing request text from %t", local)
		}
	}
}

func TestKeepOwnPreservesRequestTextGeneration(t *testing.T) {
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

func TestRequestTextReadBatchExcludesLateCallers(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := SaveForm(Settings{}, true); err != nil {
		t.Fatal(err)
	}
	var queue requestTextReadQueue
	first, leader := queue.join()
	if !leader {
		t.Fatal("first caller did not lead")
	}
	if peer, lead := queue.join(); peer != first || lead {
		t.Fatal("caller queued before the read did not share the batch")
	}
	observed := make(chan struct{})
	resume := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		queue.run(first, func() RequestTextPolicy {
			policy := readRequestTextPolicy()
			close(observed)
			<-resume
			return policy
		})
	}()
	// Always release and join the first reader, including after a failed check.
	released := false
	defer func() {
		if !released {
			close(resume)
		}
		<-finished
	}()
	<-observed

	// As an external off/on cycle would, publish shown settings with a
	// different generation without touching this process's policy state.
	if err := os.WriteFile(Path(), []byte(`{"requestTextGeneration":"external-off-on"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	late, lead := queue.join()
	if late == first || !lead {
		t.Fatal("caller after observation joined the old batch")
	}
	if peer, lead := queue.join(); peer != late || lead {
		t.Fatal("second waiting caller did not share the queued batch")
	}
	select {
	case <-late.ready:
		t.Fatal("second strict read was admitted while the first was active")
	default:
	}
	close(resume)
	released = true
	<-finished
	queue.run(late, readRequestTextPolicy)
	if first.policy.Hidden || late.policy.Hidden || late.policy.generation != "external-off-on" || first.policy.Use(nil) {
		t.Fatalf("external off/on did not invalidate the earlier policy: first=%+v late=%+v", first.policy, late.policy)
	}

	info, err := os.Stat(Path())
	if err != nil {
		t.Fatal(err)
	}
	corrupt := make([]byte, info.Size())
	for i := range corrupt {
		corrupt[i] = '!'
	}
	if err := os.WriteFile(Path(), corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(Path(), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got := ReadRequestTextPolicy(); !got.Hidden || late.policy.Use(nil) {
		t.Fatalf("same-stamp corruption did not fail closed: %+v", got)
	}
}
