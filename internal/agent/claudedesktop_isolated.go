package agent

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/desktopdir"
	"github.com/yetone/magpie/internal/desktopiso"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/proc"
	"github.com/yetone/magpie/internal/settings"
)

// The isolated Claude Desktop (#5671, baranwang on X): on a Mac magpie can
// run its 3p mode in a folder of its own, desktopdir.Isolated
// (~/Library/Application Support/Claude-Magpie-3p), started by
// ~/Applications/Claude Magpie.app (desktopiso), so the user's own
// Claude.app stays signed in with Anthropic and both run side by side.
// Off by default (settings.DesktopIsolated): a Desktop on magpie stays as
// it was for everyone who doesn't turn it on.

// desktopIsolatedKey ends the isolated Desktop's stash keys, beside the
// usual sets' "" and ".package".
const desktopIsolatedKey = ".isolated"

// desktopIsolatedOn says the user turned the isolated Desktop on; a var so
// a test needs no settings file.
var desktopIsolatedOn = func() bool { return settings.Shared().DesktopIsolated }

// desktopIsolatedSet is the isolated Desktop's folders on goos: its
// userData and its 3p folder are one, Claude-Magpie-3p. The language and
// the MCP servers it is given are those of the user's own Desktop (Find's
// Data), as for Claude-3p. false where Desktop can't run so (desktopdir.
// Isolated: only macOS).
func desktopIsolatedSet(goos, home string, getenv func(string) string) (desktopPaths, bool) {
	iso := desktopdir.Isolated(goos, home)
	if iso == "" {
		return desktopPaths{}, false
	}
	p := desktopPathsOf(iso, iso)
	p.key = desktopIsolatedKey
	own := desktopdir.Find(goos, home, getenv).Data
	p.app = filepath.Join(own, "config.json")
	p.mcpFrom = filepath.Join(own, "claude_desktop_config.json")
	return p, true
}

// The isolated Desktop's Code tab runs Claude Code, on ~/.claude like
// any other unless the user gives it a folder of its own (#6459, xMopf7RF
// on X): then Claude Magpie.app starts Desktop with CLAUDE_CONFIG_DIR set
// to desktopIsolatedClaudeDir (desktopiso.Script), which Desktop hands its
// sessions when its own Settings set no such variable (4.23118, 2.7032:
// its bundled Claude Code wrote .claude.json, backups, plugins and
// sessions there, ~/.claude untouched). The windows and capabilities of
// Desktop's models, which magpie writes into the settings.json of the
// Claude Code the Code tab runs (desktopOn in claude.go), go there too,
// and ~/.claude/settings.json gets none of them. The folder starts with
// none of ~/.claude's CLAUDE.md, skills, plugins or history. A Claude
// Magpie made new gets it unless the user chose otherwise
// (desktopIsoClaudeDefault); one made before keeps what it had.

// desktopIsolatedClaudeOn says the user gave the isolated Desktop's Code
// tab a folder of its own; a var so a test needs no settings file.
var desktopIsolatedClaudeOn = func() bool { return settings.Shared().DesktopIsolatedClaude }

// desktopIsolatedClaudeChosen says the user set that themselves; a var
// so a test needs no settings file.
var desktopIsolatedClaudeChosen = func() bool { return settings.Shared().DesktopIsolatedClaudeChosen }

// saveDesktopIsolatedClaude keeps that folder on or off, and chosen when
// the user set it; a var for tests.
var saveDesktopIsolatedClaude = func(on, chosen bool) error {
	return settings.Edit(func(s *settings.Settings) error {
		s.DesktopIsolatedClaude = on
		if chosen {
			s.DesktopIsolatedClaudeChosen = true
		}
		return nil
	})
}

// desktopIsoClaudeDefault gives a Claude Magpie made new a Claude Code
// folder of its own, like a phone's app twin (xMopf7RF on X): its Code
// tab then reads and writes nothing of ~/.claude. Made new is the app
// off and no Claude-Magpie-3p yet; one made before, with chats in that
// folder, keeps the ~/.claude its Code tab had, and a choice the user
// made either way stays theirs.
func desktopIsoClaudeDefault(iso desktopPaths) bool {
	return !desktopIsolatedOn() && !isDir(iso.dir3p) && !desktopIsolatedClaudeOn() && !desktopIsolatedClaudeChosen()
}

// desktopIsolatedFrom marks a Claude Magpie that the user's own Desktop's
// wiring moved into when it was turned on: turning it off moves that
// back. One made beside a Desktop not on magpie (the twin) leaves the
// user's own Desktop off magpie when it goes.
const desktopIsolatedFrom = "claude-desktop.isolated-from-own"

// desktopIsolatedClaudeDir is that folder: ~/.claude-magpie-desktop,
// beside ~/.claude, so it is a Claude Code row of its own on the Agents
// page (claudeDirAgents) once it holds a settings.json.
func desktopIsolatedClaudeDir(home string) string {
	return filepath.Join(home, ".claude-magpie-desktop")
}

// desktopCodeDir is the Claude Code folder Desktop's Code tab runs on
// when it isn't the usual one: the isolated Desktop's own while both it
// and its folder are on, else "".
func desktopCodeDir(home string) string {
	if desktopdir.Isolated(desktopdir.OS, home) == "" || !desktopIsolatedOn() || !desktopIsolatedClaudeOn() {
		return ""
	}
	return desktopIsolatedClaudeDir(home)
}

// desktopIsoClaudeArg preserves the selected Code folder when rebuilding a launcher.
func desktopIsoClaudeArg(home string) string {
	if desktopIsolatedClaudeOn() {
		return desktopIsolatedClaudeDir(home)
	}
	return ""
}

// DesktopTwinCode says a is the Claude Code row of Claude Magpie's Code
// tab folder (#6459) while Claude Magpie is on magpie. That tab runs its
// Claude Code with the provider managed by the host, so its requests go
// to magpie through Claude Magpie's own gateway whatever the row's
// settings.json says: the row isn't "not connected, on its own settings"
// then (xMopf7RF on X, 0.1.4111: right after Use Claude Magpie it read so,
// as if Claude Magpie had been left off).
func DesktopTwinCode(a *Agent) bool {
	// the settings read only for a claude# row: asked of every row
	if a.WSL != "" || !strings.HasPrefix(a.ID, "claude#") {
		return false
	}
	home, _ := os.UserHomeDir()
	d := desktopCodeDir(home)
	if d == "" || a.ID != "claude#"+claudeDirName(filepath.Base(d)) {
		return false
	}
	iso, ok := desktopIsolatedSet(desktopdir.OS, home, os.Getenv)
	return ok && desktopWired(iso)
}

// desktopClaudeRow is the Claude Code row of the isolated Desktop's
// folder, as claudeDirAgents makes it.
func desktopClaudeRow(home string) *Agent {
	dir := desktopIsolatedClaudeDir(home)
	return claudeIn(place{home: home, id: "claude#" + claudeDirName(filepath.Base(dir)), dir: dir})
}

// desktopClaudeSync writes the windows and capabilities of Desktop's
// models where its Code tab reads them now, and takes them out of the
// other folder: ~/.claude's Claude Code, and the isolated Desktop's own
// where it has one.
func desktopClaudeSync(home string) {
	_ = extensionBaseMutation(home, "claude", func() error { return claude(home).Sync() })
	if isDir(desktopIsolatedClaudeDir(home)) {
		row := desktopClaudeRow(home)
		_ = extensionBaseMutation(home, row.ID, row.Sync)
	}
}

// DesktopIsolated is the isolated Desktop as it is here: whether it can
// be (only on a Mac), whether it is on, and the app that starts it, ""
// while magpie hasn't made it. Claude is whether its Code tab has a
// Claude Code folder of its own, ClaudeDir that folder.
type DesktopIsolated struct {
	On        bool   `json:"on"`
	Launcher  string `json:"launcher,omitempty"`
	Claude    bool   `json:"claude"`
	ClaudeDir string `json:"claudeDir"`
}

// DesktopIsolatedHere is the isolated Desktop on this computer; false
// where Desktop can't run so.
func DesktopIsolatedHere() (DesktopIsolated, bool) {
	home, _ := os.UserHomeDir()
	if desktopdir.Isolated(desktopdir.OS, home) == "" {
		return DesktopIsolated{}, false
	}
	return DesktopIsolated{On: desktopIsolatedOn(), Launcher: desktopiso.Here(home), Claude: desktopIsolatedClaudeOn(), ClaudeDir: desktopIsolatedClaudeDir(home)}, true
}

// SetDesktopIsolatedClaude gives the isolated Desktop's Code tab a Claude
// Code folder of its own, or takes it back to ~/.claude. On, the folder
// is made with a settings.json, so magpie writes Desktop's model windows
// there and the Agents page lists it. Claude Magpie.app, when magpie has
// made it, is made again with the new folder (or none); a Desktop running
// from it keeps the one it started with until it is quit and opened
// again. The folder itself, with what Claude Code keeps in it, stays when
// turned off.
func SetDesktopIsolatedClaude(home string, on bool) error {
	iso, ok := desktopIsolatedSet(desktopdir.OS, home, os.Getenv)
	if !ok {
		return ErrDesktopIsolatedOS
	}
	var claudeDir, codeSettings string
	var files []extension.LinkedActionFile
	if on {
		claudeDir = desktopIsolatedClaudeDir(home)
		codeSettings = filepath.Join(claudeDir, "settings.json")
		files = append(files, extension.LinkedActionFile{Name: codeSettings, Path: codeSettings, Private: true})
	}
	save := func() error { return saveDesktopIsolatedClaude(on, true) }
	commit := func() error {
		if desktopiso.Here(home) == "" {
			return save()
		}
		app := desktopClaudeApp()
		if app == "" {
			return ErrDesktopNoApp
		}
		_, err := desktopIsoAdd(home, app, iso.dir3p, claudeDir, save)
		return err
	}
	if err := desktopSettingsAction(nil, commit, func(draft *desktopDraft) error {
		if on && !draft.files[codeSettings].Exists {
			draft.changes[codeSettings] = []byte("{}\n")
		}
		return nil
	}, files...); err != nil {
		return err
	}
	desktopClaudeSync(home)
	return nil
}

// Why the isolated Desktop can't be turned on.
var (
	ErrDesktopIsolatedOS = errors.New("Claude Desktop runs in a folder of its own on macOS only")
	ErrDesktopNoApp      = errors.New("Claude Desktop (Claude.app) isn't installed")
)

// desktopClaudeApp is the user's Claude.app, "" when none is installed,
// never Claude Magpie's own copy of it (desktopiso.Copy), which Spotlight
// may find too; a var for tests.
var desktopClaudeApp = func() string {
	home, _ := os.UserHomeDir()
	mine := desktopiso.Path(home) + string(filepath.Separator)
	for _, b := range macBundles(claudeDesktopApp) {
		if !strings.HasPrefix(b, mine) && bundleExecutable(b, claudeDesktopApp.id) != "" {
			return b
		}
	}
	return ""
}

// desktopTwinBundles is where the isolated Desktop runs from besides
// Claude.app: Claude Magpie's copy of it (desktopiso.Copy), while magpie's
// Claude Magpie.app is there.
func desktopTwinBundles() []string {
	home, _ := os.UserHomeDir()
	if desktopiso.Here(home) == "" {
		return nil
	}
	return []string{desktopiso.Copy(home)}
}

// KeepClaudeMagpieCurrent makes Claude Magpie.app again when magpie made
// it before it ran Desktop from a copy of its own (desktopiso.Outdated):
// such an app runs Desktop from the user's Claude.app, which then won't
// open beside it. A Desktop already running from it keeps running until
// it is quit and Claude Magpie opened again. Run once as magpie starts
// serving.
func KeepClaudeMagpieCurrent(context.Context) {
	home, err := os.UserHomeDir()
	if err != nil || desktopdir.Isolated(desktopdir.OS, home) == "" {
		return
	}
	p := desktopiso.Here(home)
	if p == "" || !desktopiso.Outdated(p) {
		return
	}
	app := desktopClaudeApp()
	if app == "" {
		return
	}
	iso, ok := desktopIsolatedSet(desktopdir.OS, home, os.Getenv)
	if !ok {
		return
	}
	if err := desktopIsoRebuild(home, app, iso.dir3p, func() string { return desktopIsoClaudeArg(home) }); err != nil {
		log.Printf("claude magpie: making it again: %v", err)
	}
}

// desktopIsoAdd is desktopiso.AddWithCommit; a test sets it, so no app is
// registered with Launch Services.
var desktopIsoAdd = desktopiso.AddWithCommit
var desktopIsoRebuild = desktopiso.RebuildOutdated

// saveDesktopIsolated keeps the user's choice; a var for tests.
var saveDesktopIsolated = settings.SetDesktopIsolation

// SetDesktopIsolated turns the isolated Desktop on or off for home. On:
// Claude Magpie.app is made (made new, with a Claude Code folder of its
// own: desktopIsoClaudeDefault), and a Desktop on magpie moves there: the
// user's own Desktop is put back as it was before magpie (desktopDisconnect),
// and Claude-Magpie-3p gets magpie's 3p mode. Off: the app is taken away,
// and Claude-Magpie-3p goes off magpie; the wiring goes back to the
// user's own Desktop only if it came from there (desktopIsolatedFrom), so
// a twin made beside a Desktop not on magpie never puts that one on it.
// Claude-Magpie-3p itself, with the chats in it, stays. It returns the
// app's path when on.
func SetDesktopIsolated(home string, on bool) (string, error) {
	iso, ok := desktopIsolatedSet(desktopdir.OS, home, os.Getenv)
	if !ok {
		return "", ErrDesktopIsolatedOS
	}
	usual := desktopUsualSets(desktopdir.OS, home, os.Getenv)
	if on {
		app := desktopClaudeApp()
		if app == "" {
			return "", ErrDesktopNoApp
		}
		defaultClaude, currentClaude := desktopIsoClaudeDefault(iso), desktopIsolatedClaudeOn()
		var claudeDir, codeSettings string
		var files []extension.LinkedActionFile
		if currentClaude || defaultClaude {
			claudeDir = desktopIsolatedClaudeDir(home)
			codeSettings = filepath.Join(claudeDir, "settings.json")
			files = append(files, extension.LinkedActionFile{Name: codeSettings, Path: codeSettings, Private: true})
		}
		var launcher string
		commit := func() error {
			if err := os.MkdirAll(iso.dir3p, 0o755); err != nil {
				return err
			}
			var err error
			launcher, err = desktopIsoAdd(home, app, iso.dir3p, claudeDir, func() error {
				return saveDesktopIsolated(true, currentClaude, defaultClaude)
			})
			return err
		}
		if src := desktopLocaleFrom(usual); src != "" {
			iso.app = src
		}
		paths := append([]desktopPaths{iso}, usual...)
		err := desktopSettingsAction(paths, commit, func(draft *desktopDraft) error {
			for _, p := range usual {
				delete(draft.saved, desktopPostQuit3p+p.key)
			}
			fromWired, err := draft.wired(usual...)
			if err != nil {
				return err
			}
			toWired, err := draft.wired(iso)
			if err != nil {
				return err
			}
			if codeSettings != "" && !draft.files[codeSettings].Exists {
				draft.changes[codeSettings] = []byte("{}\n")
			}
			if !fromWired || toWired {
				return nil
			}
			if err := desktopConnect(draft, iso); err != nil {
				return err
			}
			for _, p := range usual {
				if err := desktopDisconnect(draft, p); err != nil {
					return err
				}
				delete(draft.saved, desktopPostQuit3p+p.key)
			}
			draft.saved[desktopIsolatedFrom] = "1"
			return nil
		}, files...)
		if err != nil {
			return "", err
		}
		desktopClaudeSync(home)
		return launcher, nil
	}
	src := desktopLocaleFrom(usual)
	commit := func() error {
		_, err := desktopiso.RemoveWithCommit(home, func() error { return saveDesktopIsolated(false, false, false) })
		return err
	}
	if err := desktopSettingsAction(append(slices.Clone(usual), iso), commit, func(draft *desktopDraft) error {
		wired, err := draft.wired(iso)
		if err != nil {
			return err
		}
		if wired && draft.saved[desktopIsolatedFrom] != "" {
			for _, p := range usual {
				if src != "" {
					p.app = src
				}
				if err := desktopConnect(draft, p); err != nil {
					return err
				}
			}
		}
		delete(draft.saved, desktopIsolatedFrom)
		if err := desktopDisconnect(draft, iso); err != nil {
			return err
		}
		delete(draft.saved, desktopPostQuit3p+iso.key)
		return nil
	}); err != nil {
		return "", err
	}
	desktopClaudeSync(home)
	return "", nil
}

// Keep the launcher if saving the new isolation setting fails.
var desktopIsoRemove = func(home string) (string, error) {
	return desktopiso.RemoveWithCommit(home, func() error {
		if !desktopIsolatedOn() {
			return nil
		}
		return saveDesktopIsolated(false, false, false)
	})
}

// desktopTwinLeave takes Claude Magpie away after the user disconnected
// Claude Desktop (Agent.Left), as turning the Separate app off does:
// Claude-Magpie-3p off magpie, the app removed (a Desktop running from its
// copy quit first) and the choice saved off, so the row is Claude Desktop
// again with Use Claude Magpie beside it. Before, the app stayed in
// Applications, Spotlight and Launchpad, a Desktop on no gateway and
// signed in to nothing (Armitage on Discord: "Claude Magpie是什么，如何从
// Spotlight中删除"). Nothing of the user's own Desktop is put on magpie,
// whichever Desktop the wiring came from. Claude-Magpie-3p, with its
// chats, stays, for Use Claude Magpie to find again. The app goes before
// the choice is saved: one that can't go (still running) leaves the
// Separate app on, its switch there to try again.
func desktopTwinLeave(home string) error {
	iso, ok := desktopIsolatedSet(desktopdir.OS, home, os.Getenv)
	if !ok || !desktopIsolatedOn() && desktopiso.Here(home) == "" {
		return nil
	}
	commit := func() error {
		_, err := desktopIsoRemove(home)
		return err
	}
	if err := desktopSettingsAction([]desktopPaths{iso}, commit, func(draft *desktopDraft) error {
		if err := desktopDisconnect(draft, iso); err != nil {
			return err
		}
		delete(draft.saved, desktopIsolatedFrom)
		delete(draft.saved, desktopPostQuit3p+iso.key)
		return nil
	}); err != nil {
		return err
	}
	desktopClaudeSync(home)
	return nil
}

// LeaveClaudeMagpie takes Claude Magpie away as magpie is uninstalled,
// connected or not (desktopTwinLeave): uninstalling disconnects only the
// agents on magpie, and one turned on with Desktop off magpie stayed in
// Applications. It says whether there was one.
func LeaveClaudeMagpie() (bool, error) {
	home, err := os.UserHomeDir()
	if err != nil || desktopdir.Isolated(desktopdir.OS, home) == "" {
		return false, nil
	}
	if !desktopIsolatedOn() && desktopiso.Here(home) == "" {
		return false, nil
	}
	return true, desktopTwinLeave(home)
}

// desktopInstance says whether a Claude.app process's command line is the
// Desktop magpie wires: the isolated one's (--user-data-dir on
// Claude-Magpie-3p) while it is on, else one on its own folders (no
// --user-data-dir at all). The other runs too, and isn't magpie's to
// restart.
func desktopInstance(cmd string) bool {
	home, _ := os.UserHomeDir()
	iso := desktopdir.Isolated(desktopdir.OS, home)
	if iso != "" && desktopIsolatedOn() {
		return desktopOnDir(cmd, iso)
	}
	return desktopOrdinaryInstance(cmd)
}

func desktopOrdinaryInstance(cmd string) bool { return !strings.Contains(cmd, " --user-data-dir=") }

// desktopOnDir says cmd runs with --user-data-dir set to dir.
func desktopOnDir(cmd, dir string) bool {
	i := strings.Index(cmd, " --user-data-dir="+dir)
	if i < 0 {
		return false
	}
	rest := cmd[i+len(" --user-data-dir=")+len(dir):]
	return rest == "" || rest[0] == ' '
}

// desktopIsoQuit asks the isolated Desktop, whose main executable is exe,
// to quit: SIGTERM to that process, which Electron takes as a quit
// (before-quit, will-quit; ~2s on the Mac mini). macOS's quit by bundle
// can't tell the two Desktops apart, both being Claude.app. A var for
// tests.
var desktopIsoQuit = func(ctx context.Context, exe, dir string) error {
	pat := "^" + regexp.QuoteMeta(exe) + " .*--user-data-dir=" + regexp.QuoteMeta(dir) + "( |$)"
	_, err := proc.Ask(ctx, "/usr/bin/pkill", "-TERM", "-f", pat)
	return err
}

// reopenIsolated quits the isolated Desktop and opens Claude Magpie.app
// again, which starts it on its folder.
func reopenIsolated(ctx context.Context, a *Agent, r restartable, exe string, desktop desktopPaths) error {
	home, _ := os.UserHomeDir()
	launcher := desktopiso.Here(home)
	if launcher == "" || desktop.dir3p == "" {
		return restartErr(noticeRestartNotHere, a)
	}
	reconcile, err := desktopBeforeQuit([]desktopPaths{desktop})
	if err != nil {
		return err
	}
	if err := desktopIsoQuit(ctx, exe, desktop.dir3p); err != nil {
		return restartErr(noticeRestartAsk, a)
	}
	end := time.Now().Add(appQuitWait)
	for {
		if _, ok := findRestartable(r); !ok {
			break
		}
		if time.Now().After(end) {
			return restartErr(noticeRestartStillOpen, a)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(appPoll):
		}
	}
	if err := reconcile(); err != nil {
		return err
	}
	if err := appOpen(ctx, launcher); err != nil {
		return restartErr(noticeRestartNoOpen, a)
	}
	return nil
}

// DesktopTwinID is the id the library knows Claude Magpie, the isolated
// Desktop, by.
const DesktopTwinID = "claude-desktop#magpie"

// DesktopTwinApp is Claude Magpie, the isolated Desktop (desktopiso), as
// an app of its own to the library, as an Android app's twin is (xMopf7RF
// on X): its MCP servers in Claude-Magpie-3p's claude_desktop_config.json,
// the only file it reads them from, and its Cowork skills in that folder's
// skills-plugin, neither shared with the user's own Desktop. nil where it
// can't be (only on a Mac); here only while it is on and its folder there.
func DesktopTwinApp(home string) *Agent {
	p, ok := desktopIsolatedSet(desktopdir.OS, home, os.Getenv)
	if !ok {
		return nil
	}
	return &Agent{
		ID: DesktopTwinID, Name: desktopiso.Name, Icon: "claude-color",
		Dir: p.dir3p, Path: p.config3p,
		detect: func() bool { return desktopIsolatedOn() && isDir(p.dir3p) },
	}
}
