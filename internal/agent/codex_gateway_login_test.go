package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stonesfill on X: Codex was on magpie's gateway, signed in to nothing,
// and a ChatGPT account added in magpie (to serve its models from the
// pool) was written into Codex's auth.json, after which the Codex app
// went by that account: requires_openai_auth on magpie's table, and a
// model picked beside the sign-in. Sign-in magpie gateway keeps Codex and
// the app on the gateway whatever auth.json holds: magpie its provider,
// no requires_openai_auth, through Sync, a pick, a connect and the
// account's coming and going, while magpie API keeps the app's account.
func TestCodexGatewaySignInKeepsTheAppOnTheGateway(t *testing.T) {
	home, read := codexHome(t, "", "")
	auth := filepath.Join(home, ".codex", "auth.json")
	flag := func(cfg string) string {
		i := strings.Index(cfg, "[model_providers.magpie]")
		if i < 0 {
			t.Fatalf("no magpie provider table:\n%s", cfg)
		}
		rest := cfg[i+1:]
		if j := strings.Index(rest, "\n["); j >= 0 {
			rest = rest[:j]
		}
		for _, l := range strings.Split(rest, "\n") {
			if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == "requires_openai_auth" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	onGateway := func(when string) {
		t.Helper()
		cfg := read()
		if !strings.Contains(cfg, `model_provider = "magpie"`) || flag(cfg) != "" {
			t.Fatalf("%s: magpie Codex's provider, no requires_openai_auth:\n%s", when, cfg)
		}
	}
	cx := codex(home)
	if err := cx.Field("login").Set("gateway"); err != nil {
		t.Fatal(err)
	}
	if err := cx.Fields[0].Set("fake/m1"); err != nil {
		t.Fatal(err)
	}
	onGateway("signed in to nothing")

	// the account added in magpie, written for a Codex signed in to nothing
	if err := os.WriteFile(auth, []byte(`{"tokens":{"access_token":"x","id_token":"x.e30.x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cx.Sync(); err != nil {
		t.Fatal(err)
	}
	onGateway("signed in by magpie, synced")
	if !codexNoAccount() {
		t.Fatalf("an account switch is nothing the app goes by:\n%s", read())
	}
	if err := cx.Fields[0].Set("fake/m1"); err != nil {
		t.Fatal(err)
	}
	onGateway("a model picked")
	if cx.Joined() || cx.Beside() {
		t.Fatalf("joined %v, beside %v:\n%s", cx.Joined(), cx.Beside(), read())
	}
	if err := cx.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if _, err := cx.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	onGateway("off and on again")
	for _, used := range []bool{true, false} {
		codexUsedUp = func() bool { return used }
		if err := cx.Sync(); err != nil {
			t.Fatal(err)
		}
		onGateway("used up " + map[bool]string{true: "yes", false: "no"}[used])
	}
	if c := cx.Check(); c != "" {
		t.Fatal(c)
	}

	// magpie API, by contrast, gives the app its account back, and
	// magpie gateway takes it away again
	if err := cx.Field("login").Set("api"); err != nil {
		t.Fatal(err)
	}
	if cfg := read(); flag(cfg) != "true" {
		t.Fatalf("magpie API with room: requires_openai_auth = true:\n%s", cfg)
	}
	if err := cx.Field("login").Set("gateway"); err != nil {
		t.Fatal(err)
	}
	onGateway("back on magpie gateway")
	if got := cx.Field("login").Get(); got != "gateway" {
		t.Fatalf("sign-in read back %q", got)
	}
}

func TestCodexLoginPickUpdatesStaleProviderAuthAndKeepsModel(t *testing.T) {
	const chatGPTAuth = `{"tokens":{"access_token":"x","id_token":"x.e30.x"}}`
	flag := func(t *testing.T, cfg string) string {
		t.Helper()
		i := strings.Index(cfg, "[model_providers.magpie]")
		if i < 0 {
			t.Fatalf("no magpie provider table:\n%s", cfg)
		}
		rest := cfg[i+1:]
		if j := strings.Index(rest, "\n["); j >= 0 {
			rest = rest[:j]
		}
		for _, l := range strings.Split(rest, "\n") {
			if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == "requires_openai_auth" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}

	t.Run("joined_empty_model", func(t *testing.T) {
		home, read := codexHome(t, chatGPTAuth, "")
		cx := codex(home)
		if _, err := cx.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if cfg := read(); flag(t, cfg) != "true" || cx.Fields[0].Get() != "" {
			t.Fatalf("initial joined state: model=%q\n%s", cx.Fields[0].Get(), cfg)
		}
		if err := cx.Pick("login", "gateway"); err != nil {
			t.Fatal(err)
		}
		cfg := read()
		if flag(t, cfg) != "" {
			t.Fatalf("gateway pick left stale requires_openai_auth:\n%s", cfg)
		}
		if got := cx.Fields[0].Get(); got != "" || strings.Contains(cfg, "model =") {
			t.Fatalf("gateway pick changed empty model to %q:\n%s", got, cfg)
		}
		if !strings.Contains(cfg, "openai_base_url") {
			t.Fatalf("gateway pick dropped openai_base_url:\n%s", cfg)
		}
		if c := cx.Check(); c != "" {
			t.Fatal(c)
		}
		if err := cx.Sync(); err != nil {
			t.Fatal(err)
		}
		if cfg = read(); flag(t, cfg) != "" || cx.Fields[0].Get() != "" {
			t.Fatalf("sync changed gateway empty-model state: model=%q\n%s", cx.Fields[0].Get(), cfg)
		}
		if err := cx.Pick("login", "api"); err != nil {
			t.Fatal(err)
		}
		if cfg = read(); flag(t, cfg) != "true" || cx.Fields[0].Get() != "" {
			t.Fatalf("api pick state: model=%q\n%s", cx.Fields[0].Get(), cfg)
		}
		if c := cx.Check(); c != "" {
			t.Fatal(c)
		}
	})

	t.Run("joined_unserved_model", func(t *testing.T) {
		home, read := codexHome(t, chatGPTAuth, "model = \"gpt-5.5\"\n")
		cx := codex(home)
		if _, err := cx.ConnectHow(); err != nil {
			t.Fatal(err)
		}
		if cfg := read(); flag(t, cfg) != "true" || cx.Fields[0].Get() != "gpt-5.5" {
			t.Fatalf("initial joined state: model=%q\n%s", cx.Fields[0].Get(), cfg)
		}
		if err := cx.Pick("login", "gateway"); err != nil {
			t.Fatal(err)
		}
		cfg := read()
		if flag(t, cfg) != "" {
			t.Fatalf("gateway pick left stale requires_openai_auth:\n%s", cfg)
		}
		if got := cx.Fields[0].Get(); got != "gpt-5.5" || !strings.Contains(cfg, `model = "gpt-5.5"`) || strings.Contains(cfg, "fake/m1") {
			t.Fatalf("gateway pick changed unserved model to %q:\n%s", got, cfg)
		}
		if c := cx.Check(); c != "" {
			t.Fatal(c)
		}
		if err := cx.Sync(); err != nil {
			t.Fatal(err)
		}
		if cfg = read(); flag(t, cfg) != "" || cx.Fields[0].Get() != "gpt-5.5" {
			t.Fatalf("sync changed gateway unserved-model state: model=%q\n%s", cx.Fields[0].Get(), cfg)
		}
		if err := cx.Pick("login", "api"); err != nil {
			t.Fatal(err)
		}
		if cfg = read(); flag(t, cfg) != "true" || cx.Fields[0].Get() != "gpt-5.5" {
			t.Fatalf("api pick state: model=%q\n%s", cx.Fields[0].Get(), cfg)
		}
	})

	t.Run("provider_empty_model", func(t *testing.T) {
		home, read := codexHome(t, chatGPTAuth, "")
		cx := codex(home)
		if err := cx.Pick("login", "api"); err != nil {
			t.Fatal(err)
		}
		if err := cx.Fields[0].Set("fake/m1"); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(home, ".codex", "config.toml")
		before := read()
		trimmed := strings.Replace(before, "model = \"fake/m1\"\n", "", 1)
		if trimmed == before {
			t.Fatalf("expected model line in config:\n%s", before)
		}
		if err := os.WriteFile(cfgPath, []byte(trimmed), 0o644); err != nil {
			t.Fatal(err)
		}
		if cfg := read(); flag(t, cfg) != "true" || cx.Fields[0].Get() != "" || codexNoAccount() {
			t.Fatalf("initial provider state: model=%q noAccount=%v\n%s", cx.Fields[0].Get(), codexNoAccount(), cfg)
		}
		if err := cx.Pick("login", "gateway"); err != nil {
			t.Fatal(err)
		}
		if cfg := read(); flag(t, cfg) != "" || !codexNoAccount() || cx.Fields[0].Get() != "" || !strings.Contains(cfg, `model_provider = "magpie"`) {
			t.Fatalf("gateway pick in provider mode: model=%q noAccount=%v\n%s", cx.Fields[0].Get(), codexNoAccount(), cfg)
		}
		if c := cx.Check(); c != "" {
			t.Fatal(c)
		}
		if err := cx.Pick("login", "api"); err != nil {
			t.Fatal(err)
		}
		if cfg := read(); flag(t, cfg) != "true" || codexNoAccount() || cx.Fields[0].Get() != "" {
			t.Fatalf("api pick in provider mode: model=%q noAccount=%v\n%s", cx.Fields[0].Get(), codexNoAccount(), cfg)
		}
		if c := cx.Check(); c != "" {
			t.Fatal(c)
		}
	})

	t.Run("invalid_config_rolls_back_stash", func(t *testing.T) {
		home, read := codexHome(t, chatGPTAuth, "")
		cx := codex(home)
		if err := cx.Pick("login", "api"); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(home, ".codex", "config.toml")
		const broken = "[model_providers.magpie\n"
		if err := os.WriteFile(cfgPath, []byte(broken), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := cx.Pick("login", "gateway"); err == nil {
			t.Fatal("expected error on invalid config.toml, got nil")
		}
		if got := cx.Field("login").Get(); got != "api" {
			t.Fatalf("login stash after failed pick = %q, want api", got)
		}
		if got := read(); got != broken {
			t.Fatalf("config changed on failed pick:\n%s", got)
		}
	})
}
