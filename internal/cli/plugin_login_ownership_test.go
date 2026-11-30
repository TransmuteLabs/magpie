package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func writeCLISubscriptionOwners(t *testing.T, raw []byte) {
	t.Helper()
	path := filepath.Join(filepath.Dir(plugin.AuthPath()), "extensions", "private", ".saved-signins", "subscription-owners.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func marshalCLISubscriptionOwner(t *testing.T, module, providerID, publicID, revision string, active, pending bool) []byte {
	t.Helper()
	row := struct {
		extensionhost.SubscriptionOwner
		GrantRevision string            `json:"grantRevision"`
		Digests       map[string]string `json:"digests"`
		Tickets       []string          `json:"tickets"`
	}{
		SubscriptionOwner: extensionhost.SubscriptionOwner{
			Module:   module,
			Provider: providerID,
			PublicID: publicID,
			Revision: revision,
			Active:   active,
			Pending:  pending,
			Accounts: []extensionhost.SubscriptionAccount{{Key: "key-a", ID: "alice", User: "alice@example.com", LoginID: "login-a"}},
		},
		GrantRevision: strings.Repeat("a", 64),
		Digests:       map[string]string{"key-a": strings.Repeat("b", 64)},
		Tickets:       []string{"ticket-a"},
	}
	raw, err := json.Marshal([]any{row})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeEmptyCLISavedAuth(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(plugin.AuthPath(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPluginLoginRefusesOwnedCommunityBeforeSideEffects(t *testing.T) {
	ctx := fakeCoHome(t)
	noBrowser(t)

	missingCalls, installCalls := 0, 0
	missingName := "Fake CLI"
	oldCLI := pluginSignInCLI
	pluginSignInCLI.missing = func(string) string {
		missingCalls++
		return missingName
	}
	pluginSignInCLI.install = func(context.Context, string) error {
		installCalls++
		missingName = ""
		return nil
	}
	t.Cleanup(func() { pluginSignInCLI = oldCLI })

	assertRefused := func(t *testing.T, wantErr func(error) bool) {
		t.Helper()
		for _, tc := range []struct {
			name string
			run  func() error
		}{
			{name: "method_chooser", run: func() error { return pluginCmd([]string{"plugin", "login", "fakeco"}) }},
			{name: "oauth_cli_install", run: func() error { return pluginCmd([]string{"plugin", "login", "fakeco", "2"}) }},
			{name: "api_key_prompt", run: func() error { return pluginCmd([]string{"plugin", "login", "fakeco", "1"}) }},
			{name: "accounts_add", run: func() error { return accountsCmd([]string{"accounts", "add", "fakeco"}) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				piped(t)
				out, err := said(t, tc.run)
				if !wantErr(err) {
					t.Fatalf("%s returned err=%v out=%q", tc.name, err, out)
				}
				if out != "" {
					t.Fatalf("%s printed prompt or CLI side-effect output before refusal: %q", tc.name, out)
				}
				if missingCalls != 0 || installCalls != 0 {
					t.Fatalf("%s touched companion CLI hooks before refusal: missing=%d install=%d", tc.name, missingCalls, installCalls)
				}
			})
		}
	}

	t.Run("active_ownership", func(t *testing.T) {
		writeCLISubscriptionOwners(t, marshalCLISubscriptionOwner(t, "sdk-fakeco", "fakeco", "fakeco", "rev-1", true, false))
		assertRefused(t, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "managed by an SDK plugin")
		})
	})

	t.Run("pending_ownership", func(t *testing.T) {
		writeCLISubscriptionOwners(t, marshalCLISubscriptionOwner(t, "sdk-fakeco", "fakeco", "fakeco", "rev-1", false, true))
		assertRefused(t, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "transfer in progress")
		})
	})

	t.Run("damaged_ownership", func(t *testing.T) {
		writeCLISubscriptionOwners(t, []byte("{"))
		assertRefused(t, func(err error) bool {
			var failure *sdk.Error
			return errors.As(err, &failure) && failure.Code == "store_unreadable"
		})
	})

	t.Run("exclusive_transfer_lock", func(t *testing.T) {
		writeCLISubscriptionOwners(t, marshalCLISubscriptionOwner(t, "sdk-fakeco", "fakeco", "fakeco", "rev-1", false, false))
		writeEmptyCLISavedAuth(t)
		if err := plugin.WithSavedAuths(ctx, "fakeco", func(map[string]extensionhost.SavedSignInRecord) error {
			assertRefused(t, func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "busy")
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	if ls := provider.Logins("fakeco"); len(ls) != 0 {
		t.Fatalf("refused logins saved accounts: %+v", ls)
	}

	t.Run("rollback_restores_untransferred_login", func(t *testing.T) {
		writeCLISubscriptionOwners(t, marshalCLISubscriptionOwner(t, "sdk-fakeco", "fakeco", "fakeco", "rev-1", false, false))
		piped(t, "2", "team", "good")
		out, err := said(t, func() error { return pluginCmd([]string{"plugin", "login", "fakeco", "2"}) })
		if err != nil {
			t.Fatalf("untransferred login failed after rollback: %v\n%s", err, out)
		}
		if missingCalls != 1 || installCalls != 1 {
			t.Fatalf("untransferred login CLI hooks: missing=%d install=%d, want 1/1", missingCalls, installCalls)
		}
		if ls := provider.Logins("fakeco"); len(ls) != 1 {
			t.Fatalf("untransferred login saved %d accounts, want 1", len(ls))
		}
	})
}

func TestAccountsAddAntigravityRefusesOwnedAgyCLIBeforeRiskAndInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))

	checkRefused := func(t *testing.T, want func(error) bool) {
		t.Helper()
		added, login, out, err := addAntigravityWith(t, "antigravity", "", false)
		if !want(err) {
			t.Fatalf("accounts add antigravity err=%v out=%q", err, out)
		}
		if added || login != "" {
			t.Fatalf("refused antigravity add ran side effects: added=%v login=%q", added, login)
		}
		if strings.Contains(out, provider.AntigravityRisk) || strings.Contains(out, provider.AgyCLIPackage) {
			t.Fatalf("refused antigravity add printed risk or install output: %q", out)
		}
	}

	t.Run("active_ownership", func(t *testing.T) {
		writeCLISubscriptionOwners(t, marshalCLISubscriptionOwner(t, "sdk-agy", provider.AgyCLIID, provider.AgyCLIID, "rev-1", true, false))
		checkRefused(t, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "managed by an SDK plugin")
		})
	})

	t.Run("pending_ownership", func(t *testing.T) {
		writeCLISubscriptionOwners(t, marshalCLISubscriptionOwner(t, "sdk-agy", provider.AgyCLIID, provider.AgyCLIID, "rev-1", false, true))
		checkRefused(t, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "transfer in progress")
		})
	})

	t.Run("damaged_ownership", func(t *testing.T) {
		writeCLISubscriptionOwners(t, []byte("{"))
		checkRefused(t, func(err error) bool {
			var failure *sdk.Error
			return errors.As(err, &failure) && failure.Code == "store_unreadable"
		})
	})

	t.Run("exclusive_transfer_lock", func(t *testing.T) {
		writeCLISubscriptionOwners(t, marshalCLISubscriptionOwner(t, "sdk-agy", provider.AgyCLIID, provider.AgyCLIID, "rev-1", false, false))
		writeEmptyCLISavedAuth(t)
		if err := plugin.WithSavedAuths(t.Context(), provider.AgyCLIID, func(map[string]extensionhost.SavedSignInRecord) error {
			checkRefused(t, func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "busy")
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rollback_restores_antigravity_add", func(t *testing.T) {
		writeCLISubscriptionOwners(t, marshalCLISubscriptionOwner(t, "sdk-agy", provider.AgyCLIID, provider.AgyCLIID, "rev-1", false, false))
		added, login, out, err := addAntigravityWith(t, "antigravity", "y\n", false)
		if err != nil {
			t.Fatalf("accounts add antigravity after rollback failed: %v\n%s", err, out)
		}
		if !added || login != provider.AgyCLIID+":" {
			t.Fatalf("after rollback: added=%v login=%q", added, login)
		}
	})
}
