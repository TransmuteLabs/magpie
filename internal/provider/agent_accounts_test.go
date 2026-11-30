package provider

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// An agent set to one key of a provider (nb5p on Discord) keeps it by the
// key's id, found by its id or name in any case; it is listed as
// "<provider>/<id>" for the gateway; a key replaced keeps the agent on it;
// a key taken out holds the agent to nothing; "" lets it go, and a key
// the provider hasn't is refused.
func TestSetAgentAccount(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if err := Save(Provider{ID: "relay", Name: "Relay", Chat: "https://relay.test/v1", Key: "sk-0",
		Keys: []KeyAccount{{Name: "Work", Key: "sk-work"}, {Name: "Personal", Key: "sk-home"}}}); err != nil {
		t.Fatal(err)
	}
	if err := SetAgentAccount("relay", "Claude", "work"); err != nil {
		t.Fatal(err)
	}
	if err := SetAgentAccount("relay", "codex", KeyID("sk-home")); err != nil {
		t.Fatal(err)
	}
	if err := SetAgentAccount("relay", "codex", "nobody"); err == nil {
		t.Fatal("a key the provider hasn't was taken")
	}
	if err := SetAgentAccount("relay", " ", "work"); err == nil {
		t.Fatal("no agent was taken")
	}
	if got := AgentAccounts("claude"); !slices.Equal(got, []string{"relay/" + KeyID("sk-work")}) {
		t.Fatalf("claude: %v", got)
	}
	if got := AgentAccounts("codex"); !slices.Equal(got, []string{"relay/" + KeyID("sk-home")}) {
		t.Fatalf("codex: %v", got)
	}
	if got := AgentAccounts("opencode"); len(got) != 0 {
		t.Fatalf("an agent set to none: %v", got)
	}
	// the key's value replaced: the agent stays on it
	if _, _, err := ReplaceKey("relay", KeyID("sk-work"), "sk-work-2"); err != nil {
		t.Fatal(err)
	}
	if got := AgentAccounts("claude"); !slices.Equal(got, []string{"relay/" + KeyID("sk-work-2")}) {
		t.Fatalf("after the key was replaced: %v", got)
	}
	// the key taken out: nothing held
	if err := RemoveKey("relay", KeyID("sk-home")); err != nil {
		t.Fatal(err)
	}
	if got := AgentAccounts("codex"); len(got) != 0 {
		t.Fatalf("a key taken out: %v", got)
	}
	// a provider saved as the editor saves it keeps what is set
	p, _ := Find("relay")
	if p.AgentAccounts["claude"] != KeyID("sk-work-2") {
		t.Fatalf("kept %v", p.AgentAccounts)
	}
	// let go
	if err := SetAgentAccount("relay", "claude", ""); err != nil {
		t.Fatal(err)
	}
	if got := AgentAccounts("claude"); len(got) != 0 {
		t.Fatalf("let go: %v", got)
	}
}

func TestAgentAccountsFailClosedWhenIdentityUnavailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	codexSignedIn(t, home)
	t.Cleanup(forgetAccountCaches)

	path := loginsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	healthy := []byte(`[{"agent":"codex","user":"me@example.com","id":"me-id"},{"agent":"codex","user":"spare@example.com","id":"spare-id","on":true}]`)
	if err := os.WriteFile(path, healthy, 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := Find("codex")
	if err != nil {
		t.Fatal(err)
	}
	p.AccountNames = map[string]string{"spare@example.com": "Spare Seat"}
	p.AgentAccounts = map[string]string{
		"claude":   "spare-id",
		"codex":    "spare@example.com",
		"opencode": "Spare Seat",
	}
	if err := Save(*p); err != nil {
		t.Fatal(err)
	}

	for _, agent := range []string{"claude", "codex", "opencode"} {
		if got := AgentAccountsContext(t.Context(), agent); !slices.Equal(got, []string{"codex/spare-id"}) {
			t.Fatalf("healthy %s: %v", agent, got)
		}
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got := AgentAccountsContext(canceled, "claude"); !slices.Equal(got, []string{"codex/spare-id"}) {
		t.Fatalf("canceled: %v", got)
	}

	if err := os.WriteFile(path, []byte(`[`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := AgentAccountsContext(t.Context(), "claude"); !slices.Equal(got, []string{"codex/spare-id"}) {
		t.Fatalf("damaged logins stable ref: %v", got)
	}
	if got := AgentAccountsContext(t.Context(), "codex"); !slices.Equal(got, []string{"codex/spare@example.com"}) {
		t.Fatalf("damaged logins legacy ref: %v", got)
	}

	if err := os.WriteFile(path, healthy, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
	if got := AgentAccountsContext(t.Context(), "claude"); !slices.Equal(got, []string{"codex/spare-id"}) {
		t.Fatalf("discovery off: %v", got)
	}
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	if err := os.WriteFile(path, []byte(`[{"agent":"codex","user":"me@example.com","id":"me-id"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := AgentAccountsContext(t.Context(), "claude"); !slices.Equal(got, []string{"codex/spare-id"}) {
		t.Fatalf("unresolved saved ref still holds provider: %v", got)
	}
}
