package agent

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/agentplug"
	"github.com/yetone/magpie/internal/codexcat"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/extension"
	builtincodex "github.com/yetone/magpie/internal/extension/builtin/codex"
	"github.com/yetone/magpie/internal/lastgood"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// Codex's profile-only wiring (hpnjstar on X: `codex -p magpie` on magpie,
// plain `codex` on its own provider). Codex reads --profile <name> from
// <name>.config.toml beside config.toml, a layer with the keys config.toml
// has, and refuses -p while config.toml holds the legacy [profiles.<name>]
// or profile = "<name>" (tried with codex-cli 0.165.0). So magpie writes
// magpie.config.toml alone: model_provider, model, effort, the catalog and
// its own [model_providers.magpie]. config.toml, its top-level
// model_provider, model and openai_base_url are never touched. Disconnect
// deletes that file and magpie's catalog. It is chosen by the Codex agent's
// "applies to" field, which changes only while Codex is not connected, so
// the two wirings never meet in one config.

// codexScopeKey is where the choice is kept: "profile" or nothing.
const codexScopeKey = "codex.scope"

// codexProfileFile is the file `codex -p magpie` reads.
const codexProfileFile = builtincodex.ProfileConfigFile

// namedCodexProvider keeps a user-chosen name from the same snapshot the
// linked provider plan edits. The provider ID remains magpie in both scopes.
func namedCodexProvider[T any](at place, build func(T, sdk.ActionSettings) (sdk.AgentPlan, error)) func(T, sdk.ActionSettings) (sdk.AgentPlan, error) {
	return func(options T, settings sdk.ActionSettings) (sdk.AgentPlan, error) {
		plan, err := build(options, settings)
		if err != nil {
			return sdk.AgentPlan{}, err
		}
		config := settings.Files[0]
		_, table, err := edit.ReadTOMLTableSnapshot(config.Path, edit.TrimBOM(config.Body), builtincodex.ProviderTablePath)
		if err != nil {
			return sdk.AgentPlan{}, err
		}
		name := table.Scalar("name")
		if strings.TrimSpace(name) == "" || name == magpieID {
			name = stashShared()[at.key(codexNameKey)]
			if name == "" {
				name = osUserName()
			}
		}
		for i, file := range plan.Files {
			if file.Path == config.Path {
				plan.Files[i].Body, err = edit.RewriteTOMLKey(file.Path, file.Body, builtincodex.ProviderTablePath, "name", name)
				if err != nil {
					return sdk.AgentPlan{}, err
				}
			}
		}
		return plan, nil
	}
}

// codexNameKey is where the Account name field keeps the name it was given,
// for a table written after it: "" for this computer's user's name.
const codexNameKey = "codex.name"

// codexNameField is Codex's Account name, under Advanced in its settings
// (YUZZ on Discord, with Codex on several computers): the name the Codex
// app shows for magpie's provider, [model_providers.magpie]'s name in
// path. The table is the one place it lives once written, so the field
// reads it from there, a name the user wrote by hand included, and setting
// it writes that key alone, the rest of the table and the file left as
// they are. Empty is this computer's user's name, the field's default, so
// the field reads empty while the table has that (or the old "magpie").
// With no table yet it is kept for the next connect (codexNameKey). It is
// the user's own (Own): Disconnect and a profile leave it, and a name
// written by hand afterwards stays theirs (namedCodexProvider). Codex reads
// it as it starts. `magpie codex account_name <name>` sets it too.
func codexNameField(at place, path, table string) Field {
	return Field{
		Key: "account_name", Label: "account name", Quiet: true, Own: true,
		Setting: &agentplug.Setting{
			Key: "account_name", Type: "text", Default: osUserName(), Advanced: true,
			File: filepath.Base(path), Path: table + ".name",
			Label: "Account name",
			Labels: map[string]string{
				"zh":    "账号名称",
				"zh-TW": "帳號名稱",
				"ja":    "アカウント名",
				"de":    "Kontoname",
				"ko":    "계정 이름",
			},
		},
		Get: func() string {
			// a file that can't be read is unknown: the name kept for it
			t, err := edit.GetTOMLTable(path, table)
			if err != nil || t == nil {
				return stashShared()[at.key(codexNameKey)]
			}
			if n := strings.TrimSpace(t["name"]); n == "" || n == magpieID || n == osUserName() {
				return ""
			}
			return t["name"]
		},
		Set: func(v string) error {
			v = strings.TrimSpace(v)
			if strings.ContainsFunc(v, unicode.IsControl) {
				return fmt.Errorf("account name: one line of text, not %q", v)
			}
			t, err := edit.GetTOMLTable(path, table)
			if err != nil {
				return err
			}
			if t != nil {
				n := v
				if n == "" {
					n = osUserName()
				}
				if err := edit.SetTOMLKey(path, table, "name", n); err != nil {
					return err
				}
			}
			stash(map[string]string{at.key(codexNameKey): v})
			return nil
		},
	}
}

// osUserName is the name of the user this runs as: their full name, else
// the login name (without a Windows domain), else "magpie".
var osUserName = func() string {
	u, err := user.Current()
	if err != nil {
		return magpieID
	}
	return userNameOf(u.Name, u.Username, runtime.GOOS)
}

// userNameOf is the name to show for a user with this full name (GECOS
// on Linux: "Full Name,room,phone,…") and login name.
func userNameOf(full, login, goos string) string {
	if goos != "windows" {
		full, _, _ = strings.Cut(full, ",")
	}
	if n := strings.TrimSpace(full); n != "" {
		return n
	}
	if goos == "windows" {
		if i := strings.LastIndexByte(login, '\\'); i >= 0 {
			login = login[i+1:]
		}
	}
	if n := strings.TrimSpace(login); n != "" {
		return n
	}
	return magpieID
}

// codexKeptToken is table's bearer token in path when it is one the gateway
// takes, else tok: see keptBearerToken's note in codexIn.
func codexKeptToken(path, table, tok string) string {
	if t, err := edit.GetTOMLTable(path, table); err == nil {
		if v := t["experimental_bearer_token"]; v != tok && keyHolds(v, tok) && !access.Default(v) {
			return v
		}
	}
	return tok
}

// codexProfileOnly: this Codex is wired by its profile alone.
func codexProfileOnly(at place) bool { return stashLoad()[at.key(codexScopeKey)] == "profile" }

// codexScopeField is the "applies to" choice. It changes only while Codex
// is not connected: switching under a live wiring would leave the other one
// behind in config.toml.
func codexScopeField(at place, connected func() bool) Field {
	return Field{
		Key: "scope", Label: "applies to", Quiet: true,
		Get: func() string { return stashLoad()[at.key(codexScopeKey)] },
		Set: func(v string) error {
			if v != "" && v != "profile" {
				return fmt.Errorf("applies to is all of Codex or the profile alone, not %q", v)
			}
			if v == stashLoad()[at.key(codexScopeKey)] {
				return nil
			}
			if connected() {
				return fmt.Errorf("disconnect Codex from magpie first, then change what it applies to")
			}
			stash(map[string]string{at.key(codexScopeKey): v})
			return nil
		},
		Options: func(map[string]string) []Option {
			return []Option{
				{Value: "", Label: "All of Codex"},
				{Value: "profile", Label: "codex -p magpie only", Note: "magpie writes magpie.config.toml and nothing else; plain codex keeps its own provider and models"},
			}
		},
	}
}

// codexProfileIn is Codex wired by its profile alone.
func codexProfileIn(at place) *Agent {
	dir := at.codexHome()
	path := filepath.Join(dir, codexProfileFile)
	catalogPath := filepath.Join(dir, builtincodex.ProfileCatalogFile)
	table := builtincodex.ProviderTablePath
	get := func(k string) string { v, _ := edit.GetTOMLTop(path, k); return v }
	// the catalog as Codex reads it from this file: beside it, so by name
	catalogRef := filepath.Base(catalogPath)
	list := func() []byte {
		return codexcat.CatalogUsedAudio(magpieModels("codex"), get("model_reasoning_effort"), nil, codexAudioAt(at))
	}
	// the list goes with the profile, unless the user added to it
	dropList := func() {
		cur, err := edit.Read(catalogPath)
		if err != nil {
			return
		}
		b := list()
		if string(codexcat.Keep(cur, b)) == string(b) {
			if err := lastgood.KeepUnparsed(catalogPath, catalogParses); err != nil {
				return
			}
			os.Remove(catalogPath)
		}
	}
	wired := func() bool { return get("model_provider") == magpieID && isMagpie(get("model")) }
	// put writes the profile as it should be, touching nothing else
	put := func(model string) error {
		return planCodexProfile(at, path, catalogPath, builtincodex.ProfilePlanOptions{
			Model: model, BaseURL: at.v1(), Token: codexKeptToken(path, table, at.gwKey()), Catalog: list(),
		})
	}
	// drop removes magpie's profile and its list: these two files only
	drop := func() error {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		dropList()
		return nil
	}
	return atomic(&Agent{
		ID: "codex", Name: "Codex", Icon: "codex-color", Bin: "codex", Dir: dir, Path: path, signIn: "auth.json",
		synced: codexSynced, syncedKeys: codexSyncedKeys,
		UA:     []string{"codex", "acp-extension-codex"},
		Unwire: drop,
		Routed: wired,
		Sync: func() error {
			if !wired() {
				// the profile names magpie and its list, but not a model
				// magpie serves now (the provider of the model it was set
				// to was deleted): the list is still magpie's, and Codex
				// would keep offering the models it had (JNDliuliuM on X)
				if get("model_provider") == magpieID && get("model_catalog_json") == catalogRef {
					return writeOwnList(path, catalogPath, list())
				}
				return nil
			}
			// a model the user has since unchecked in its provider's list
			if to := pickedInstead("codex", get("model")); to != "" {
				return put(to)
			}
			t, _ := edit.GetTOMLTable(path, table)
			if t["base_url"] != at.v1() || t["experimental_bearer_token"] != codexKeptToken(path, table, at.gwKey()) {
				return put(get("model"))
			}
			return writeOwnList(path, catalogPath, list())
		},
		Check: func() string {
			if !wired() {
				return ""
			}
			if t, _ := edit.GetTOMLTable(path, table); t["base_url"] != at.v1() {
				return "Codex's " + codexProfileFile + " no longer points at magpie's gateway (" + at.v1() + ")"
			}
			return ""
		},
		LastUsed: func() time.Time { return lastJSONLTime(filepath.Join(dir, "history.jsonl"), "ts", "text", nil) },
		Reached:  func(since time.Time) (time.Time, string, bool) { return codexReached(dir, since) },
		Answered: func(since time.Time) (time.Time, string, string) { return codexAnswered(dir, since) },
		Notice: func() string {
			if wired() {
				return noticeCodexProfile.String()
			}
			return ""
		},
		Fields: []Field{
			{
				Key: "model", Label: "model",
				Get: func() string { return get("model") },
				Set: func(v string) error {
					switch {
					case v == "":
						return drop()
					case !isMagpie(v):
						return fmt.Errorf("pick a model through magpie: Codex's own models are what plain codex runs")
					}
					return put(v)
				},
				Options: func(map[string]string) []Option { return viaMagpie("codex", "") },
			},
			{
				Key: "effort", Label: "effort",
				Get: func() string { return get("model_reasoning_effort") },
				Set: func(v string) error {
					options := builtincodex.EffortPlanOptions{Level: v}
					if wired() {
						options.Catalog = codexcat.CatalogUsedAudio(magpieModels("codex"), v, nil, codexAudioAt(at))
					}
					return setCodexEffort(path, catalogPath, options)
				},
				Options: func(cur map[string]string) []Option { return codexEfforts(magpieModels("codex"), cur["model"]) },
			},
			codexScopeField(at, wired),
			codexNameField(at, path, table),
		},
	}, path, catalogPath)
}

func planCodexProfile(at place, profilePath, catalogPath string, options builtincodex.ProfilePlanOptions) error {
	err := extension.ApplyLinkedAgentPlan(options, namedCodexProvider(at, builtincodex.PlanProfile),
		extension.LinkedActionFile{Name: builtincodex.ProfileConfigFile, Path: profilePath},
		codexCatalogActionFile(catalogPath))
	if err != nil {
		return fmt.Errorf("configure Codex profile in %s: %w", filepath.Dir(profilePath), err)
	}
	return nil
}

var noticeCodexProfile = newNotice("Start Codex with codex -p magpie; plain codex keeps its own provider.")
