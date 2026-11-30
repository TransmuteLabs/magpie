package provider

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAgySwitchUsesPluginBesideCustomProvider(t *testing.T) {
	w := agyWorld(t, true)
	if err := os.WriteFile(Path(), []byte(`{"providers":[
		{"id":"agy-cli","name":"Own relay","chat":"http://127.0.0.1:1/v1","key":"fixture"},
		{"id":"agy-cli-plugin","switchOnly":true}
	]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = agyCLIID + "-plugin"
	if got := PluginID(agyCLIID); got != id {
		t.Fatalf("plugin ID = %q, want %q", got, id)
	}
	custom, err := Find(agyCLIID)
	if err != nil || custom.IsPlugin() || custom.KeptToAgent() {
		t.Fatalf("custom provider lookup = %v, %v", custom != nil, err)
	}
	if on, _, err := AgyOn(); err != nil || on != "a@x.com" {
		t.Fatalf("agy sign-in with a custom relay beside the plugin = %q, %v", on, err)
	}
	p, err := Find(id)
	if err != nil || !p.KeptToAgent() || p.KeptAgentName() != "agy" || p.On() {
		t.Fatalf("switch-only plugin was not kept to agy: found=%v, err=%v", p != nil, err)
	}
	if err := SetSwitchOnly(id, true); err != nil {
		t.Fatal(err)
	}
	if err := SetAutoSwitch(id, true); err != nil {
		t.Fatal(err)
	}
	if !agyAutoSwitching() {
		t.Fatal("automatic switching is off for the configured plugin")
	}
	if got, err := AntigravitySwitchesAs(); err != nil || got != id {
		t.Fatalf("retired Antigravity switch target = %q, %v", got, err)
	}
	if err := SwitchLogin(id, "b@x.com"); err != nil {
		t.Fatal(err)
	}
	if s, err := agyParse(w.kr.value); err != nil || s.Email != "b@x.com" {
		t.Fatalf("switch did not put b@x.com in the test keyring: %q, %v", s.Email, err)
	}
}

// A switch of Antigravity's accounts, from the CLI or the GUI (both call
// SwitchLogin), reordered the retired built-in's list, which nothing
// reads: neither agy nor the Antigravity app moved, while magpie marked
// the account active (#1762). It is agy-cli's switch now, which writes
// the keyring entry both read.
func TestSwitchAntigravityWritesAgysSignIn(t *testing.T) {
	w := agyWorld(t, true)
	if !BuiltinRetired("antigravity") {
		t.Fatal("the built-in serves Antigravity here")
	}
	if err := SwitchLogin("antigravity", "b@x.com"); err != nil {
		t.Fatal(err)
	}
	if s, err := agyParse(w.kr.value); err != nil || s.Email != "b@x.com" {
		t.Fatalf("the keyring holds %s after switching antigravity to b", w.kr.value)
	}
	if got := agyFirst(t); got != "b@x.com" {
		t.Fatalf("agy-cli's first is %q", got)
	}
}

// With Only switch agy's sign-in off, a switch of Antigravity's accounts
// would move magpie's list only: it is refused, naming how to turn it on,
// and nothing changes.
func TestSwitchAntigravityRefusedWithoutSwitchOnly(t *testing.T) {
	w := agyWorld(t, true)
	if err := SetSwitchOnly(agyCLIID, false); err != nil {
		t.Fatal(err)
	}
	was := w.kr.value
	err := SwitchLogin("antigravity", "b@x.com")
	if err == nil || !strings.Contains(err.Error(), "switch-only agy-cli on") {
		t.Fatalf("switch antigravity with switch-only off: %v", err)
	}
	if w.kr.value != was || agyFirst(t) != "a@x.com" {
		t.Fatalf("something changed: keyring %s, first %q", w.kr.value, agyFirst(t))
	}
}

// AgyOn reads who agy really is, not magpie's list (#1762): agy was
// signed in to c@x.com outside magpie while the list still put a@x.com
// first. A switch to a@x.com, whose sign-in magpie no longer has, is
// refused rather than marking it active; an unreadable keyring is
// unknown, never assumed.
func TestAgyOnIsTheKeyrings(t *testing.T) {
	w := agyWorld(t, true)
	if on, where, err := AgyOn(); err != nil || on != "a@x.com" || where != "the test's keyring" {
		t.Fatalf("AgyOn = %q, %q, %v", on, where, err)
	}
	w.kr.value = agyValue("c@x.com", "rc", "acc-c", time.Now().Add(time.Hour))
	if on, _, err := AgyOn(); err != nil || on != "c@x.com" {
		t.Fatalf("AgyOn after a sign-in outside magpie = %q, %v", on, err)
	}
	was := w.kr.value
	err := SwitchLogin(agyCLIID, "a@x.com")
	if err == nil || !strings.Contains(err.Error(), "signed in to c@x.com") {
		t.Fatalf("switch to a@x.com while agy is on c@x.com: %v", err)
	}
	if w.kr.value != was || len(w.kr.writes) != 0 {
		t.Fatalf("the keyring was written: %v", w.kr.writes)
	}
	w.kr.readErr = errors.New("access denied")
	if on, _, err := AgyOn(); err == nil || on != "" {
		t.Fatalf("AgyOn on an unreadable keyring = %q, %v", on, err)
	}
	if err := SwitchLogin(agyCLIID, "a@x.com"); err == nil || !strings.Contains(err.Error(), "couldn't read") {
		t.Fatalf("switch with an unreadable keyring: %v", err)
	}
	w.kr.readErr = nil
	if err := SetSwitchOnly(agyCLIID, false); err != nil {
		t.Fatal(err)
	}
	if on, where, err := AgyOn(); on != "" || where != "" || err != nil {
		t.Fatalf("AgyOn with switch-only off = %q, %q, %v; magpie reads the keyring only with it on", on, where, err)
	}
}

func TestSwitchAgyOwnRefusesEmptyKeyring(t *testing.T) {
	w := agyWorld(t, true)
	w.kr.value = ""
	if on, where, err := AgyOn(); err != nil || on != "" || where != "the test's keyring" {
		t.Fatalf("AgyOn on an empty keyring = %q, %q, %v", on, where, err)
	}
	err := SwitchLogin(agyCLIID, "a@x.com")
	if err == nil || !strings.Contains(err.Error(), "no sign-in stored") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("switch to a@x.com with an empty keyring = %v", err)
	}
	if w.kr.value != "" || len(w.kr.writes) != 0 {
		t.Fatalf("empty keyring was written: %q %v", w.kr.value, w.kr.writes)
	}

	w.kr.value = agyValue("", "ra", "acc-a", time.Now().Add(time.Hour))
	err = SwitchLogin(agyCLIID, "a@x.com")
	if err == nil || !strings.Contains(err.Error(), "no sign-in stored") {
		t.Fatalf("switch to a@x.com with blank keyring email = %v", err)
	}
	if len(w.kr.writes) != 0 {
		t.Fatalf("blank-email keyring was written: %v", w.kr.writes)
	}

	w.kr.value = ""
	if err := SwitchLogin(agyCLIID, "b@x.com"); err != nil {
		t.Fatalf("switch to saved home b@x.com with an empty keyring: %v", err)
	}
	if s, err := agyParse(w.kr.value); err != nil || s.Email != "b@x.com" {
		t.Fatalf("keyring after switching saved home into empty keyring = %q, %v", w.kr.value, err)
	}
}

// A switch to agy's own account while agy is on it is nothing to do: the
// keyring is left as it is, and the list's order stands (#1762). It is
// the other side of the refusal above: the same homeID == "" pick that
// errors when agy is elsewhere succeeds without writing when it names the
// account agy is already signed in to.
func TestAgySwitchToOwnIsNothingToDo(t *testing.T) {
	w := agyWorld(t, true)
	was := w.kr.value
	if err := SwitchLogin(agyCLIID, "a@x.com"); err != nil {
		t.Fatal(err)
	}
	if w.kr.value != was || len(w.kr.writes) != 0 {
		t.Fatalf("the keyring was written: %v", w.kr.writes)
	}
	if got := agyFirst(t); got != "a@x.com" {
		t.Fatalf("first is %q", got)
	}
}
