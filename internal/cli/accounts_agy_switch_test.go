package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/agentenv"
	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/testenv"
)

// agyCLIHome is a sandbox home with agy-cli added (the fake plugin, under
// agy-cli's id) or not, and two of its accounts, a@x.com first.
func agyCLIHome(t *testing.T, added bool) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Cleanup(func() { plugin.UseCached(nil) })
	plugin.UseCached(nil)
	if !added {
		t.Setenv("MAGPIE_BUN", "") // nothing here runs a plugin
		return
	}
	t.Setenv("MAGPIE_BUN", testenv.Bun(t))
	t.Setenv("FAKE_ID", provider.AgyCLIID)
	t.Cleanup(plugin.Settle)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	abs, _ := filepath.Abs("../plugin/testdata/fake/index.js")
	if _, err := plugin.Add(ctx, abs); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"agy-cli":        map[string]any{"type": "api", "key": "agy", "metadata": map[string]any{"email": "a@x.com"}},
		"agy-cli#bbbbbb": map[string]any{"type": "api", "key": "agy:homeb0001", "metadata": map[string]any{"email": "b@x.com", "agyHome": "homeb0001"}},
	})
	if err := os.MkdirAll(filepath.Dir(plugin.AuthPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plugin.AuthPath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := plugin.Providers(ctx); err != nil {
		t.Fatal(err)
	}
}

func agyCLIFirst(t *testing.T) string {
	t.Helper()
	ls := provider.Logins(provider.AgyCLIID)
	if len(ls) == 0 {
		t.Fatal("agy-cli lists no account")
	}
	return ls[0].User
}

// `magpie accounts switch antigravity <email>` reordered the retired
// built-in's list, which nothing reads, and said it had switched (#1762).
// agy's accounts are agy-cli's, and only Only switch agy's sign-in moves
// agy and the app: with it off the switch is refused naming it, and
// `switch agy-cli` (the name Switch only and Switch by itself use) says
// that only magpie's order moved.
func TestAccountsSwitchAntigravityIsAgyCLIs(t *testing.T) {
	agyCLIHome(t, true)
	out, err := said(t, func() error { return accountsCmd([]string{"accounts", "switch", "antigravity", "b@x.com"}) })
	if err == nil || !strings.Contains(err.Error(), "switch-only agy-cli on") {
		t.Fatalf("switch antigravity with switch-only off: %v, printed %q", err, out)
	}
	if got := agyCLIFirst(t); got != "a@x.com" {
		t.Fatalf("agy-cli's first after a refused switch = %q", got)
	}
	out, err = said(t, func() error { return accountsCmd([]string{"accounts", "switch", "agy-cli", "b@x.com"}) })
	if err != nil || agyCLIFirst(t) != "b@x.com" {
		t.Fatalf("switch agy-cli: %v, first %q, printed %q", err, agyCLIFirst(t), out)
	}
	if !strings.Contains(out, "stay signed in as they are") || !strings.Contains(out, "switch-only agy-cli on") {
		t.Fatalf("printed %q; want it to say agy wasn't switched", out)
	}
	if _, err := said(t, func() error { return accountsCmd([]string{"accounts", "switch", "agy-cli", "c@x.com"}) }); err == nil {
		t.Fatal("switched to an account agy-cli hasn't")
	}
}

// With agy-cli not added there is nothing to switch: it says so.
func TestAccountsSwitchAntigravityWithoutAgyCLI(t *testing.T) {
	agyCLIHome(t, false)
	_, err := said(t, func() error { return accountsCmd([]string{"accounts", "switch", "antigravity", "a@x.com"}) })
	if err == nil || !strings.Contains(err.Error(), "isn't added") || !strings.Contains(err.Error(), "agy-cli") {
		t.Fatalf("switch antigravity without agy-cli: %v", err)
	}
}

// magpie's list said a@x.com while agy's log showed it signed in as
// another account (#1762): the listing names the account agy's keyring
// holds, marks that row signed in, and flags the difference.
func TestAccountsAgyCLIShowsAgysOwnSignIn(t *testing.T) {
	agyCLIHome(t, true)
	on, onErr := "b@x.com", error(nil)
	old := agyOn
	agyOn = func() (string, string, error) { return on, "Credential Manager", onErr }
	t.Cleanup(func() { agyOn = old })
	rowsOf := func() []accountRow {
		out, err := said(t, func() error { return accountsCmd([]string{"accounts", "agy-cli", "--json"}) })
		if err != nil {
			t.Fatal(err)
		}
		var rows []accountRow
		if err := json.Unmarshal([]byte(out), &rows); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return rows
	}
	for _, r := range rowsOf() {
		if r.Active != (r.User == "b@x.com") {
			t.Fatalf("row %s active %v while agy is on b@x.com", r.User, r.Active)
		}
	}
	out, err := said(t, func() error { return accountsCmd([]string{"accounts", "agy-cli"}) })
	if err != nil || !strings.Contains(out, "signed in to b@x.com") || !strings.Contains(out, "not a@x.com") {
		t.Fatalf("%v: printed %q; want the difference flagged", err, out)
	}
	on = "a@x.com" // the same: nothing more to say
	if out, _ := said(t, func() error { return accountsCmd([]string{"accounts", "agy-cli"}) }); strings.Contains(out, "signed in to") {
		t.Fatalf("printed %q while agy is on magpie's first", out)
	}
	on, onErr = "", errors.New("access denied")
	if out, _ := said(t, func() error { return accountsCmd([]string{"accounts", "agy-cli"}) }); !strings.Contains(out, "couldn't read") {
		t.Fatalf("printed %q with the keyring unreadable", out)
	}
}

// agy-cli's rows had "windows": [] and nothing more, which reads as a
// reading that failed (#1762): each says why there is none, and how to
// read the account agy is on (agy_asked.go).
func TestAccountsAgyCLISaysWhyNoWindows(t *testing.T) {
	agyCLIHome(t, true)
	out, err := said(t, func() error { return accountsCmd([]string{"accounts", "agy-cli", "--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var rows []accountRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(rows) != 2 {
		t.Fatalf("rows %+v", rows)
	}
	for _, r := range rows {
		if len(r.Windows) != 0 || !strings.Contains(r.Error, "magpie quota refresh agy-cli") {
			t.Fatalf("row %+v; want no windows and why", r)
		}
	}
}

func TestAccountsAgySignInLineUnfilteredAndQualified(t *testing.T) {
	home := t.TempDir()
	for _, key := range agentenv.Vars {
		t.Setenv(key, "")
	}
	for key, dir := range map[string]string{
		"HOME": home, "USERPROFILE": home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
		"XDG_DATA_HOME":   filepath.Join(home, ".local", "share"),
		"APPDATA":         filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA":    filepath.Join(home, "AppData", "Local"),
	} {
		t.Setenv(key, dir)
	}
	plugin.UseCached([]plugin.Provider{})
	t.Cleanup(func() { plugin.UseCached(nil) })

	on, calls := "b@x.com", 0
	old := agyOn
	agyOn = func() (string, string, error) {
		calls++
		return on, "Credential Manager", nil
	}
	t.Cleanup(func() { agyOn = old })

	mixed := []accountRow{
		{Agent: "codex", User: "me@x.com", Active: true},
		{Agent: provider.AgyCLIID, User: "a@x.com · Team", Active: true},
		{Agent: provider.AgyCLIID, User: "b@x.com (bbbbbb)", Active: false},
	}
	line := agySignInLine("", mixed)
	if !mixed[0].Active || mixed[1].Active || !mixed[2].Active {
		t.Fatalf("unfiltered rows active flags = %+v", mixed)
	}
	if !strings.Contains(line, "signed in to b@x.com") || !strings.Contains(line, "not a@x.com · Team") {
		t.Fatalf("unfiltered mismatch line = %q", line)
	}

	on = "a@x.com"
	mixed[1].Active, mixed[2].Active = true, false
	if line := agySignInLine("", mixed); line != "" {
		t.Fatalf("qualified first matching keyring printed %q", line)
	}
	if !mixed[0].Active || !mixed[1].Active || mixed[2].Active {
		t.Fatalf("qualified match rows = %+v", mixed)
	}

	filtered := []accountRow{
		{Agent: "plugin:" + provider.AgyCLIID, User: "a@x.com (aaaaaa)", Active: true},
		{Agent: "plugin:" + provider.AgyCLIID, User: "b@x.com · Work", Active: false},
	}
	if line := agySignInLine(provider.AgyCLIID, filtered); line != "" {
		t.Fatalf("slot-qualified first matching keyring printed %q", line)
	}
	if !filtered[0].Active || filtered[1].Active {
		t.Fatalf("slot-qualified filtered rows = %+v", filtered)
	}
	on = "b@x.com"
	if line := agySignInLine(provider.AgyCLIID, filtered); !strings.Contains(line, "signed in to b@x.com") || !strings.Contains(line, "not a@x.com (aaaaaa)") {
		t.Fatalf("slot-qualified mismatch line = %q", line)
	}
	if filtered[0].Active || !filtered[1].Active {
		t.Fatalf("filtered rows after mismatch = %+v", filtered)
	}

	on = ""
	if line := agySignInLine(provider.AgyCLIID, filtered); !strings.Contains(line, "signed out") {
		t.Fatalf("empty keyring line = %q", line)
	}
	if filtered[0].Active || filtered[1].Active {
		t.Fatalf("empty keyring reported an active account: %+v", filtered)
	}

	calls = 0
	onlyCodex := []accountRow{{Agent: "codex", User: "me@x.com", Active: true}}
	if line := agySignInLine("", onlyCodex); line != "" || calls != 0 || !onlyCodex[0].Active {
		t.Fatalf("unfiltered without agy-cli: line=%q calls=%d active=%v", line, calls, onlyCodex[0].Active)
	}
	if line := agySignInLine("codex", onlyCodex); line != "" || calls != 0 {
		t.Fatalf("filtered codex: line=%q calls=%d", line, calls)
	}
}

func TestAccountsSwitchUnrelatedAvoidsCatalogBuild(t *testing.T) {
	home := t.TempDir()
	for _, key := range agentenv.Vars {
		t.Setenv(key, "")
	}
	for key, dir := range map[string]string{
		"HOME": home, "USERPROFILE": home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
		"XDG_DATA_HOME":   filepath.Join(home, ".local", "share"),
		"APPDATA":         filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA":    filepath.Join(home, "AppData", "Local"),
		"COPILOT_HOME":    filepath.Join(home, ".copilot"),
	} {
		t.Setenv(key, dir)
	}
	plugin.UseCached([]plugin.Provider{})
	t.Cleanup(func() { plugin.UseCached(nil) })

	logins := filepath.Join(filepath.Dir(provider.Path()), "logins.json")
	if err := os.MkdirAll(filepath.Dir(logins), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logins, []byte(`[
  {"agent": "copilot", "user": "mona@a.ghe.com", "seen": "2026-10-05T10:00:00Z", "on": true, "auth": {"host": "a.ghe.com", "oauth_token": "gho_a"}},
  {"agent": "copilot", "user": "mona@b.ghe.com", "seen": "2026-10-06T10:00:00Z", "on": true, "auth": {"host": "b.ghe.com", "oauth_token": "gho_b"}}
]`), 0o600); err != nil {
		t.Fatal(err)
	}

	before := provider.AllBuilt.Load()
	out, err := said(t, func() error { return accountsCmd([]string{"accounts", "switch", "copilot", "mona@b.ghe.com"}) })
	if err != nil {
		t.Fatalf("switch copilot: %v (%q)", err, out)
	}
	if built := provider.AllBuilt.Load() - before; built != 0 {
		t.Fatalf("switching copilot rebuilt the provider catalog %d times, want 0", built)
	}
	if !strings.Contains(out, "magpie now uses mona@b.ghe.com for copilot") {
		t.Fatalf("switch output = %q", out)
	}
}
