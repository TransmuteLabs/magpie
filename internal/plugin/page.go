package plugin

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/yetone/magpie/internal/windowmeta"
)

// Window metadata has one parser for legacy plugins and SDK modules.
type WindowSpec = windowmeta.WindowSpec
type PageSpec = windowmeta.PageSpec
type PanelSpec = windowmeta.PanelSpec
type ServiceSpec = windowmeta.ServiceSpec
type ActionSpec = windowmeta.ActionSpec

var (
	ActionMenus = windowmeta.ActionMenus
	PageReads   = windowmeta.PageReads
	PanelSlots  = windowmeta.PanelSlots
	Replaceable = windowmeta.Replaceable
)

const (
	maxActions = windowmeta.MaxActions
	maxPanels  = windowmeta.MaxPanels
)

// Window is what a plugin at target adds to magpie's window. Invalid parts
// are filtered out; only is true when it names neither main nor exports.
func Window(target string) (w *WindowSpec, only bool) {
	st, err := statAt(target, target)
	if err != nil || !st.IsDir() {
		return nil, false
	}
	b, err := readAt(target, filepath.Join(target, "package.json"))
	if err != nil {
		return nil, false
	}
	return WindowFromData(target, b)
}

// WindowFromData reads metadata already obtained by the caller. It never
// loads a plugin host.
func WindowFromData(target string, b []byte) (*WindowSpec, bool) {
	hooks, valid := gatewayHookPath(b)
	if !valid {
		return nil, false
	}
	window, only := windowmeta.WindowFromData(target, b)
	if window != nil {
		window.Hooks = hooks != ""
		if window.Page != nil {
			var pkg struct {
				Keywords any `json:"keywords"`
			}
			window.PagePlugin = json.Unmarshal(b, &pkg) == nil && keyword(pkg.Keywords, pageKeyword)
		}
	}
	return window, only
}

// pageKeyword is the keyword a page plugin's package.json gives itself.
// Every page in the plugins repository says it, and a provider or
// middleware with a page of settings beside it says it nowhere
// (plugins#1226).
const pageKeyword = "magpie-page"

// SaysPage is whether the plugin at target is a page plugin, as Discover
// reads a tagged repository (readTagged): it adds a page, and says
// "magpie-page" in its keywords. A module of its own (main, exports) is
// then the service its page talks to, not a provider, so its row on the
// Plugins page is a page's (NG_shiyu on X: a page with a local service
// was listed as a provider that signs in to nothing). The host still
// loads that module; this only says what the plugin is.
func SaysPage(target string) bool {
	w, _ := Window(target)
	return w != nil && w.PagePlugin
}

// FileIn is a file at rel inside dir, never a directory or a link outside it.
func FileIn(dir, rel string) (string, bool) {
	return windowmeta.FileIn(dir, rel)
}

// portOf keeps legacy host option handling on the shared port rules.
func portOf(v any) (int, bool) {
	return windowmeta.PortOf(v)
}

// SetPageOptions sets the options of a plugin from its page or a panel.
// One whose page and panels are all it has is never loaded by the host, so the host goes on as
// it was; any other (a middleware, an agent, a gateway hook, a provider) is SetOptions, which
// starts the host again for it.
func SetPageOptions(spec string, opts map[string]any) error {
	if err := optionsFit(opts); err != nil {
		return err
	}
	t := Target(spec)
	if p, _ := PrivacyModels(t); p != nil {
		return SetOptions(spec, opts)
	}
	if mw, _ := Middleware(t); mw != "" {
		return SetOptions(spec, opts)
	}
	if ag, _ := Agent(t); ag != "" {
		return SetOptions(spec, opts)
	}
	// a gateway hook is handed the options the host loaded it with
	if Gateway(t) != "" {
		return SetOptions(spec, opts)
	}
	if w, only := Window(t); w == nil || !only {
		return SetOptions(spec, opts)
	}
	// under plugins.json's lock too, as SetOptions is: another magpie's
	// change saved meanwhile stands (#4666)
	if !listFileMu.LockChecked() {
		return errPluginListBusy
	}
	listMu.Lock()
	defer listMu.Unlock()
	defer listFileMu.Unlock()
	l, err := LoadNow()
	if err != nil {
		return err
	}
	i := indexOf(l, spec)
	if i < 0 {
		return fmt.Errorf("no plugin %q", spec)
	}
	if len(opts) == 0 {
		opts = nil
	}
	l.Plugins[i].Options = opts
	return save(l)
}
