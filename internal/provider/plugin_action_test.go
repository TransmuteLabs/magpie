package provider

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/testenv"
)

// A plugin's card names buttons of its own (auth.usage's actions), and a
// press runs the plugin's auth.action for that card's account alone: the
// host keeps the first four good ones, runs only an id the card named,
// passes on an https page only, and the card is read again after.
func TestPluginCardActions(t *testing.T) {
	bun := testenv.Bun(t)
	home := claudeHome(t)
	t.Setenv("MAGPIE_BUN", bun)
	presses := filepath.Join(home, "actions")
	t.Setenv("FAKE_ACTIONS", presses)
	t.Cleanup(plugin.Settle)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	abs, _ := filepath.Abs("../plugin/testdata/fake/index.js")
	if _, err := plugin.Add(ctx, abs); err != nil {
		t.Fatal(err)
	}
	if _, err := plugin.Providers(ctx); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{"a", "full"} {
		st, err := StartPluginSignIn("fakeco", 1, map[string]string{"where": "work", "team": team})
		if err != nil {
			t.Fatal(err)
		}
		if err := SubmitSignInCallback(st.ID, "good"); err != nil {
			t.Fatal(err)
		}
	}
	pressed := func() []string {
		b, err := os.ReadFile(presses)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}

	cards := map[string]SubscriptionQuota{}
	read, discovered := fetchSubscriptionUsage(ctx)
	if !discovered {
		t.Fatal("subscription discovery did not finish")
	}
	for _, q := range read {
		if q.Provider == "fakeco" {
			cards[q.User] = q
		}
	}
	a, full := cards["a@fake"], cards["full@fake"]
	want := []plugin.UsageAction{
		// the words in other languages kept, the empty and odd ones dropped
		{ID: "use-reset", Label: "Use a banked reset", Confirm: "Spends one of a@fake's banked resets.",
			Labels: map[string]string{"zh": "用一张重置卡"}, Confirms: map[string]string{"zh": "用掉 a@fake 的一张重置卡。"}},
		{ID: "top-up", Label: "Top up"},
		{ID: "plain", Label: strings.Repeat("x", 40)},
		{ID: "boom", Label: "Break"},
	}
	if len(a.Actions) != len(want) || len(full.Actions) != len(want) {
		t.Fatalf("a@fake's card actions: %+v (cards %+v)", a.Actions, cards)
	}
	for i := range want {
		got := a.Actions[i]
		if got.Ref == "" || got.Ref == full.Actions[i].Ref {
			t.Fatalf("action %d has no account-specific reference", i)
		}
		got.Ref = ""
		if !reflect.DeepEqual(got, want[i]) {
			t.Fatalf("a@fake's action %d = %+v, want %+v", i, a.Actions[i], want[i])
		}
	}
	if len(full.Actions) != 4 || full.Actions[0].Confirm != "Spends one of full@fake's banked resets." {
		t.Fatalf("full@fake's card actions: %+v (cards %+v)", full.Actions, cards)
	}
	// reading the cards pressed nothing
	if p := pressed(); p != nil {
		t.Fatalf("pressed by reading the cards: %q", p)
	}

	r, err := RunPluginAction(ctx, "fakeco", "a@fake", "top-up", a.Actions[1].Ref)
	if err != nil || r.URL != "https://fake.example/top-up?acct=a%40fake" || r.Message != "" {
		t.Fatalf("top-up: %+v, %v", r, err)
	}
	// another account's card runs its own account's action, named in
	// any case
	r, err = RunPluginAction(ctx, "fakeco", "Full@Fake", "use-reset", full.Actions[0].Ref)
	if err != nil || len(r.Message) != 300 || !strings.HasPrefix(r.Message, "used one; ") || r.URL != "" {
		t.Fatalf("use-reset: %+v, %v", r, err)
	}
	if zh := []rune(r.Messages["zh"]); len(r.Messages) != 1 || len(zh) != 300 || !strings.HasPrefix(string(zh), "已用一张；") {
		t.Fatalf("use-reset's words by language: %q", r.Messages)
	}
	// an http page isn't opened
	if r, err = RunPluginAction(ctx, "fakeco", "a@fake", "plain", a.Actions[2].Ref); err != nil || r.Message != "opened" || r.URL != "" {
		t.Fatalf("plain: %+v, %v", r, err)
	}
	if _, err = RunPluginAction(ctx, "fakeco", "a@fake", "boom", a.Actions[3].Ref); err == nil || !strings.Contains(err.Error(), "FakeCo's resets are down") {
		t.Fatalf("boom: %v", err)
	}
	// an id the card didn't name, an account with no card and a card with
	// no plugin behind it run nothing
	if _, err = RunPluginAction(ctx, "fakeco", "a@fake", "fifth", a.Actions[1].Ref); err == nil {
		t.Fatalf("fifth: %v", err)
	}
	if _, err = RunPluginAction(ctx, "fakeco", "nobody@fake", "top-up", a.Actions[1].Ref); err == nil {
		t.Fatal("an account with no card ran an action")
	}
	if _, err = RunPluginAction(ctx, "codex", "a@fake", "top-up", a.Actions[1].Ref); err == nil {
		t.Fatal("a built-in's card ran an action")
	}
	if _, err := RunPluginAction(ctx, "fakeco", "full@fake", "top-up", a.Actions[1].Ref); err == nil {
		t.Fatal("another account's reference ran an action")
	}
	if err := SetOff("fakeco", true); err != nil {
		t.Fatal(err)
	}
	if _, err := RunPluginAction(ctx, "fakeco", "a@fake", "top-up", a.Actions[1].Ref); err != errNoCardAction {
		t.Fatalf("a disabled provider accepted its old action: %v", err)
	}
	if err := SetOff("fakeco", false); err != nil {
		t.Fatal(err)
	}
	cfg := settings.Load()
	cfg.NoAccountDiscovery = true
	if err := settings.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := RunPluginAction(ctx, "fakeco", "a@fake", "top-up", a.Actions[1].Ref); err != errNoCardAction {
		t.Fatalf("a stale action was accepted with account discovery off: %v", err)
	}
	got := strings.Join(pressed(), "|")
	if got != "a@fake top-up|full@fake use-reset|a@fake plain|a@fake boom" {
		t.Fatalf("pressed %q", got)
	}
}

// A card's actions are this computer's plugin's to run: a stand-in for a
// failed reading and a card told to another magpie name none.
func TestPluginCardActionsStayHere(t *testing.T) {
	claudeHome(t)
	acts := []plugin.UsageAction{{ID: "top-up", Label: "Top up"}}
	later := time.Now().Add(time.Hour)
	q := SubscriptionQuota{Provider: "fakeco", Name: "FakeCo", User: "stay@fake", Plan: "Fake Pro", Actions: acts,
		Windows: []QuotaWindow{{Name: "5 hours", Used: 25, ResetsAt: &later, Span: 5 * time.Hour}}}
	if q = keepLast(q, "stay@fake"); len(q.Actions) != 1 {
		t.Fatalf("a good reading lost its actions: %+v", q.Actions)
	}
	stand := keepLast(SubscriptionQuota{Provider: "fakeco", Name: "FakeCo", User: "stay@fake", Error: "fetch failed"}, "stay@fake")
	if stand.ReadError == "" || len(stand.Windows) != 1 {
		t.Fatalf("no stand-in for the failed reading: %+v", stand)
	}
	if len(stand.Actions) != 0 {
		t.Fatalf("a stand-in names actions: %+v", stand.Actions)
	}
	rc := namedRemoteCards(Provider{ID: "office", Name: "office"}, []SubscriptionQuota{{Provider: "fakeco", User: "a@fake", Actions: acts}})
	if len(rc) != 1 || len(rc[0].Actions) != 0 {
		t.Fatalf("a remote card names actions: %+v", rc)
	}
}
