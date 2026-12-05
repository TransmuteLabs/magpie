package agent

// OpenMausBot (milind-soni/OpenMausBot, Apache-2.0, an Electron chat app
// whose bots run the CLIs installed on the computer) keeps its settings in
// config.json in its data folder: $OMB_DATA_DIR, else ~/.openmausbot on
// every system (server/config.ts's DATA_DIR). Each engine a bot can run on
// is an instance of a driver in that file's "instances" map; with none
// saved it runs its default fleet (server/instance-fleets.ts).
//
// Its Claude bots run Claude Code isolated, with only the sign-in keys of
// ~/.claude/settings.json (ANTHROPIC_BASE_URL, ANTHROPIC_AUTH_TOKEN, …)
// carried over (server/drivers/claude.ts's readClaudeAuthSettings), so a
// Claude Code wired to magpie reached the gateway already, but its picker
// listed Claude's own models alone: the models setting env magpie writes
// isn't read. Its Codex bots run the user's ~/.codex as it is, which
// magpie's Codex wiring already covers.
//
// So magpie is an engine of its own there, "magpie", written as
// OpenMausBot's own "Claude endpoint" (server/claude-endpoints.ts's
// newClaudeEndpoint) writes one: a claudeAgent instance with access
// "custom", a Claude home of its own under the data folder, requireApiKey,
// the gateway's address and a key naming OpenMausBot (gateway.TokenFor) as
// ANTHROPIC_BASE_URL, ANTHROPIC_AUTH_TOKEN and ANTHROPIC_API_KEY, and every magpie model in endpointModels, its
// picker. An instance with any of those keys owns its routing: neither the
// user's settings nor a provider switch in OpenMausBot's environment
// reaches it (claudeEnvironment, claudeInstanceOwnsRouting).
//
// A claudeAgent engine runs the claude CLI. Where OpenMausBot has none to
// run (ombClaudeCLI), the engine listed magpie's models and answered
// "claude CLI not found", with an install button that needs Node's npm
// (KorwinTeo on X). There magpie's engine is OpenMausBot's own
// OpenAI-compatible one instead (server/drivers/openai-compat.ts, as its
// openai-compat-endpoints.ts adds one): it calls the gateway's /v1 itself,
// with OpenMausBot's own tools, and needs no CLI. The models are magpie's
// in managedModels, so OpenMausBot asks the gateway for no other list. A
// claudeAgent engine with no CLI to run is written over so, and the Claude
// endpoint it was is kept in the stash; once OpenMausBot has a claude to
// run, the engine is a Claude endpoint again, as it was. A claude CLI the
// user named on magpie's engine always counts, there or not: it is theirs,
// and OpenMausBot runs it as written (a user on X, 12-04: the engine was
// moved while the claude.exe it named was there, and the path was lost).
// Where magpie can't read what OpenMausBot has, the engine stays as it is.
//
// A saved map is the whole fleet: one holding magpie's alone would take
// every other engine away. So when the file has none, magpie writes the
// default fleet beside its own, as OpenMausBot itself does when the user
// adds an engine (persistableInstanceConfigs), and off takes the map out
// again while it is still that fleet.
//
// OpenMausBot reads the file when it starts, and writes its whole map of
// engines, as it holds it, when the user changes one in its Settings
// (routes/instances.ts: replaceInstances). So a change is refused while it
// runs, where magpie can tell; a sync writes anyway, as one OpenMausBot
// writes over is written again by the next, or within half a minute by
// KeepOpenMausBotListed. One running on an older list than the file's
// offers a Restart on its Agents row (apprestart.go), which reads it.
//
// Its bots' choices of model on magpie's engine are moved over when that
// engine is OpenAI-compatible, and back when it is a Claude endpoint again
// (openmausbot_bots.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/jsonc"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/beat"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/extension"
	builtinomb "github.com/yetone/magpie/internal/extension/builtin/openmausbot"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/proc"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// ombInstance is the key of magpie's engine in OpenMausBot's config.json.
const ombInstance = builtinomb.InstanceKey

// ombFleetKey is the stash key that says magpie wrote OpenMausBot's default
// fleet into a file that had none.
const ombFleetKey = "openmausbot.fleet"

// ombClaudeKey is the stash key that keeps the Claude endpoint magpie's
// engine in OpenMausBot's config.json at path was, while it is
// OpenAI-compatible for want of a claude CLI.
func ombClaudeKey(path string) string { return "openmausbot.claude:" + path }

// ombCLIKey is the stash key of the claude CLI magpie last wrote into its
// engine at path (the user's own Claude engine's, ombInheritedCLI): one the
// engine names that isn't it is the user's.
func ombCLIKey(path string) string { return "openmausbot.cli:" + path }

// ombProc is OpenMausBot's app as ps lists it: the Mac bundle's
// executable, the Linux one (electron-builder.yml's executableName).
var ombProc = []string{`OpenMausBot\.app/Contents/MacOS/OpenMausBot( |$)`, `^([^ ]*/)?openmausbot( |$)`}

// ombApp is OpenMausBot's macOS bundle (electron-builder.yml's appId).
var ombApp = desktopApp{id: "com.openmausbot.app", names: []string{"OpenMausBot.app"}}

var noticeOMB = newNotice("OpenMausBot reads its engines when it starts and writes back the ones it holds when you change one in it — quit OpenMausBot before changing this, then open it and pick magpie as a bot's engine.")

// errOMBRunning is a change refused while OpenMausBot runs.
var errOMBRunning = errors.New("OpenMausBot writes its engines back over what magpie writes now: quit OpenMausBot, then try again")

// ombRunning says OpenMausBot is open where magpie can tell; on Windows,
// where Running can't, no, and the notice asks to quit it first.
var ombRunning = func() bool {
	return runtime.GOOS != "windows" && Running(ombProc...)
}

func openMausBot(home string) *Agent {
	dir := ombDir(home)
	path := filepath.Join(dir, builtinomb.ConfigFile)
	wired := func() bool { _, ok := edit.GetJSON(path, ombInstance); return ok }
	a := &Agent{
		ID: "openmausbot", Name: "OpenMausBot", Icon: "openmausbot-color", Aliases: []string{"omb", "openmaus", "open-maus-bot"},
		Dir: dir, Path: path,
		detect: func() bool { return isDir(dir) || macBundle(ombApp) || ombWindowsApp() },
		Notice: func() string {
			if wired() && Running(ombProc...) {
				return noticeOMB.String()
			}
			return ""
		},
		ListOnly: true,
		// with no model OpenMausBot would take, the engine stays as it was
		Sync: func() error {
			if !wired() {
				return nil
			}
			return ombChange(path, dir, builtinomb.Sync)
		},
		ListsModels: true,
		Check: func() string {
			if !wired() {
				return ""
			}
			if ombDriver(path) == ombAPIDriver {
				return wiringOff("OpenMausBot", path, func(k string) (string, bool) { return edit.GetJSON(path, ombInstance+".config."+k) }, "url", gateway.URL()+"/v1")
			}
			return wiringOff("OpenMausBot", path, func(k string) (string, bool) { return edit.GetJSON(path, ombInstance+".environment."+k) }, "ANTHROPIC_BASE_URL", gateway.URL())
		},
		Fields: []Field{{
			Key: "provider", Label: "provider",
			Get: func() string {
				if wired() {
					return magpieID
				}
				return ""
			},
			Set: func(v string) error {
				if ombRunning() {
					return errOMBRunning
				}
				if v == "" {
					return ombChange(path, dir, builtinomb.Off)
				}
				return ombChange(path, dir, builtinomb.Connect)
			},
			Options: func(map[string]string) []Option {
				return []Option{{Value: magpieID, Label: "magpie", Icon: "magpie", Note: "every magpie model under OpenMausBot's magpie engine; pick it for a bot"}}
			},
		}},
	}
	extensionFenceLocalAtomic(a, []string{path})
	return a
}

// ombDir is OpenMausBot's data folder: $OMB_DATA_DIR (only an absolute
// path, here: OpenMausBot takes it as written), else ~/.openmausbot.
func ombDir(home string) string {
	if d := strings.TrimSpace(appdir.Getenv("OMB_DATA_DIR")); d != "" && filepath.IsAbs(d) {
		return d
	}
	return filepath.Join(home, ".openmausbot")
}

// ombWindowsApp reports whether OpenMausBot's per-user Windows install is
// there (electron-builder's NSIS, perMachine false: the package's name
// under Programs).
func ombWindowsApp() bool {
	if runtime.GOOS != "windows" {
		return false
	}
	d := appdir.Getenv("LOCALAPPDATA")
	return d != "" && isFile(filepath.Join(d, "Programs", "openmausbot", "OpenMausBot.exe"))
}

// ombModels is the magpie models OpenMausBot's picker lists for its magpie
// engine, spelled as Claude Code takes them, a 1M one marked [1m]; an id
// OpenMausBot wouldn't take is left out.
func ombModels() []string {
	mark := claude1MFor("openmausbot")
	out := []string{}
	for _, m := range sharedModels("openmausbot") {
		id := provider.ClaudeSpelled(mark(m.ID))
		if builtinomb.AllowsModel(id) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// ombAPIDriver is OpenMausBot's OpenAI-compatible driver, which calls a
// model's API itself and needs no CLI.
const ombAPIDriver = builtinomb.APIDriver

// ombDriver is the driver of magpie's engine at path, "" with none.
func ombDriver(path string) string {
	d, _ := edit.GetJSON(path, ombInstance+".driver")
	return d
}

// ombCLI is what magpie can tell of a claude CLI for OpenMausBot to run
// magpie's engine with.
type ombCLI int

const (
	ombCLIUnknown ombCLI = iota // a read failed: nothing is changed on it
	ombCLINone
	ombCLIFound
)

// ombNamesPath says cli is a path, which OpenMausBot runs as it is
// (findCliCandidates: a separator, or a drive letter), not a name it looks
// up on PATH.
func ombNamesPath(cli string) bool {
	if strings.ContainsAny(cli, `/\`) {
		return true
	}
	c := cli + "  "
	return c[1] == ':' && (c[0] >= 'a' && c[0] <= 'z' || c[0] >= 'A' && c[0] <= 'Z')
}

// ombUserCLI is the claude CLI the user named on magpie's engine in the
// config.json at path, raw: its config.cli, as OpenMausBot runs it
// (drivers/claude.ts's decodeConfig), unless it is the one magpie wrote
// there (ombCLIKey) or would write now; "" for none.
func ombUserCLI(raw []byte, inherited, previous string) string {
	cli := gjson.GetBytes(raw, ombInstance+".config.cli")
	s := cli.String()
	if cli.Type != gjson.String || strings.TrimSpace(s) == "" || s == previous || s == inherited {
		return ""
	}
	return s
}

// ombSelectModels chooses the driver and matches its catalog to that choice.
func ombSelectModels(driver string, cli ombCLI) (bool, []string) {
	if cli == ombCLINone || cli == ombCLIUnknown && driver == ombAPIDriver {
		return true, ombAPIModels()
	}
	return false, ombModels()
}

// ombCLIAt is whether the claude CLI cli, which a Claude engine names, is
// there: a path to a file, or a name found on PATH as OpenMausBot would
// find it; unknown when the path can't be looked at.
func ombCLIAt(cli string) ombCLI {
	if !ombNamesPath(cli) {
		if binAt(cli) != "" {
			return ombCLIFound
		}
		return ombCLINone
	}
	st, err := os.Stat(cli)
	switch {
	case err == nil && !st.IsDir():
		return ombCLIFound
	case err == nil || errors.Is(err, fs.ErrNotExist):
		return ombCLINone
	}
	return ombCLIUnknown
}

// ombClaudeCLI is whether OpenMausBot has a claude CLI to run a
// claudeAgent engine with, as it looks for one (server/drivers/claude.ts,
// server/env-path.ts): the one the user named on magpie's engine, which
// counts whether magpie finds it or not (OpenMausBot runs it as written,
// and says so if it isn't there), the one a Claude engine of the user's
// names, the copy it installed in its own folder (engine-install.ts:
// tools/npm under its data folder), or claude on PATH and in the folders
// it adds to it (~/.local/bin, npm's, bun's, Volta's, ~/.claude/local,
// Homebrew's). Unknown when config.json, or a path it names, can't be
// read. A var so tests say.
var ombClaudeCLI = func(raw []byte, dir, previous string) ombCLI {
	if len(bytes.TrimSpace(raw)) > 0 && !json.Valid(raw) {
		return ombCLIUnknown
	}
	instances := gjson.GetBytes(raw, "instances")
	if instances.Exists() && !instances.IsObject() {
		return ombCLIUnknown
	}
	_, inherited := builtinomb.EngineRouting(instances.Raw)
	if ombUserCLI(raw, inherited, previous) != "" {
		return ombCLIFound
	}
	if inherited != "" {
		if at := ombCLIAt(inherited); at != ombCLINone {
			return at
		}
	}
	own := filepath.Join(dir, "tools", "npm")
	if runtime.GOOS != "windows" {
		own = filepath.Join(own, "bin")
	}
	home, _ := os.UserHomeDir()
	dirs := append([]string{own, filepath.Join(home, ".claude", "local")}, proc.SystemDirs("/opt/homebrew/bin", "/usr/local/bin")...)
	if proc.ToolIn("claude", dirs) != "" || binAt("claude") != "" {
		return ombCLIFound
	}
	return ombCLINone
}

// ombAPIModels is the magpie models OpenMausBot's picker lists for an
// OpenAI-compatible magpie engine: as the gateway's /v1 serves them.
func ombAPIModels() []string {
	out := []string{}
	for _, m := range sharedModels("openmausbot") {
		if id := strings.TrimSpace(m.ID); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// ombSaved is the models magpie's engine at path lists in OpenMausBot's
// picker, as the file has them: a Claude endpoint's endpointModels, an
// OpenAI-compatible engine's managedModels.
func ombSaved(path string) []string { return ombSavedFor(path, ombDriver(path)) }

func ombSavedFor(path, driver string) []string {
	key := ".config.endpointModels"
	if driver == ombAPIDriver {
		key = ".config.managedModels"
	}
	raw, _ := edit.GetJSON(path, ombInstance+key)
	var have []string
	json.Unmarshal([]byte(raw), &have)
	return have
}

// ombPart is what OpenMausBot reads of magpie's engine at path when it
// starts, for a Restart while it runs on an older one (AppBehind): the
// driver, the gateway, the model first picked and the models listed, not
// the key.
func ombPart(path string) string {
	driver := ombDriver(path)
	url, _ := edit.GetJSON(path, ombInstance+".environment.ANTHROPIC_BASE_URL")
	model, _ := edit.GetJSON(path, ombInstance+".environment.ANTHROPIC_MODEL")
	if driver == ombAPIDriver {
		url, _ = edit.GetJSON(path, ombInstance+".config.url")
		model = ""
	}
	return driver + "\n" + url + "\n" + model + "\n" + strings.Join(ombSavedFor(path, driver), "\n")
}

// ombListStale says magpie's engine at path lists other models than magpie
// does for OpenMausBot. A sync rewrites the list when magpie's changes, but
// OpenMausBot writes back the one it held since it started when the user
// changes an engine in it, and an edit of magpie's engine there keeps the
// model picked alone (claude-endpoints.ts's updateClaudeEndpoint): either
// leaves the picker, and its search, without models picked in magpie
// (maxleebeta, 11-08: Antigravity's weren't found), and no catalog change
// follows to write the list again.
//
// So is an engine on the other driver than OpenMausBot's claude CLI asks
// for (ombSelectModels): a Claude endpoint with none to run never answered, and
// an OpenAI-compatible one once a claude is there gives the bots less than
// Claude Code does; nothing else writes either over.
//
// It is not a Check drift: that reads as unwired, and a port change
// rewires only agents without one.
func ombListStale(path, dir string) bool {
	raw, err := edit.Read(path)
	if err != nil {
		return false
	}
	raw = jsonc.ToJSON(raw)
	driver, _ := builtinomb.EngineRouting(gjson.GetBytes(raw, "instances").Raw)
	cli := ombClaudeCLI(raw, dir, unstashPeek(ombCLIKey(path)))
	if cli == ombCLIUnknown {
		return false
	}
	api, want := ombSelectModels(driver, cli)
	if len(want) == 0 {
		return false
	}
	if api != (driver == ombAPIDriver) {
		return true
	}
	have := ombSavedFor(path, driver)
	if len(have) != len(want) {
		return true
	}
	for _, m := range want {
		if !slices.Contains(have, m) {
			return true
		}
	}
	return false
}

// ombKeepEvery is how often KeepOpenMausBotListed looks.
const ombKeepEvery = 30 * time.Second

// KeepOpenMausBotListed writes magpie's models into OpenMausBot's engine
// again, while the gateway serves, when OpenMausBot wrote a list over
// them (ombListStale). The model picked in it stays. It also moves the
// bots' choices over to an OpenAI-compatible engine once OpenMausBot is
// closed (ombBotsPending).
func KeepOpenMausBotListed(ctx context.Context) { keepOMBListed(ctx, ombKeepEvery) }

// keepOMBListed is KeepOpenMausBotListed at an interval the tests can
// shorten; a failure is said once, not every round.
func keepOMBListed(ctx context.Context, every time.Duration) {
	said := ""
	for {
		msg := ""
		if err := ombListedOnce(); err != nil {
			msg = err.Error()
		}
		if msg != "" && msg != said {
			log.Print("OpenMausBot: ", msg)
		}
		said = msg
		select {
		case <-ctx.Done():
			return
		case <-beat.Next(every):
		}
	}
}

// ombListedOnce is one round of KeepOpenMausBotListed.
func ombListedOnce() error {
	home, _ := homes()
	a := openMausBot(home)
	if !a.Wired() {
		return nil
	}
	if ombListStale(a.Path, a.Dir) {
		return synced(a.Sync)
	}
	return extensionBaseMutation(home, a.ID, func() error {
		return ombMoveBotsIdle(a.Path, a.Dir)
	})
}

func ombChange(path, dir string, intent builtinomb.SettingsIntent) error {
	options := builtinomb.SettingsOptions{Intent: intent}
	claudeKey, cliKey := ombClaudeKey(path), ombCLIKey(path)
	saved := peek(ombFleetKey, claudeKey, cliKey)
	options.OwnsDefaultFleet = saved[ombFleetKey] != ""
	options.SavedClaude, options.LastCLI = saved[claudeKey], saved[cliKey]
	if intent != builtinomb.Off {
		options.Gateway = gateway.URL()
		options.Key = agentKeyAt("openmausbot", options.Gateway)
		options.ClaudeHome = filepath.Join(dir, "providers", magpieID)
	}
	var addedFleet bool
	updates := map[string]string{}
	file := extension.LinkedActionFile{Name: builtinomb.ConfigFile, Path: path, BeforeWrite: func(string) error {
		if addedFleet {
			return os.MkdirAll(dir, 0o700)
		}
		return nil
	}}
	err := extension.ApplyLinkedAgentPlanWithCommit(options, func(options builtinomb.SettingsOptions, snapshot sdk.ActionSettings) (sdk.AgentPlan, error) {
		raw := jsonc.ToJSON(edit.TrimBOM(snapshot.Files[0].Body))
		options.SelectModels = func(driver, inherited string) (bool, []string) {
			cli := ombClaudeCLI(raw, dir, options.LastCLI)
			if cli == ombCLIUnknown && intent == builtinomb.Sync {
				return driver == ombAPIDriver, nil
			}
			return ombSelectModels(driver, cli)
		}
		options.Remember = func(claude, cli string) {
			if claude != "" {
				updates[claudeKey] = claude
			}
			if cli != saved[cliKey] {
				updates[cliKey] = cli
			}
		}
		plan, added, err := builtinomb.PlanSettings(options, snapshot)
		addedFleet = added
		if err != nil {
			return sdk.AgentPlan{}, err
		}
		if added {
			updates[ombFleetKey] = "1"
		}
		if intent == builtinomb.Off {
			for key := range saved {
				updates[key] = ""
			}
		}
		return plan, nil
	}, func() error {
		if len(updates) == 0 {
			return nil
		}
		return stash(updates)
	}, file)
	if err == nil && intent != builtinomb.Off {
		return ombMoveBotsIdle(path, dir)
	}
	return err
}
