package agent

// Grok Build, xAI's grok CLI, keeps its settings in ~/.grok/config.toml (or
// $GROK_HOME's): the model new sessions start with under [models] default,
// and models of the user's own as [model."<id>"] tables. magpie adds one
// such table per catalog model, named "magpie/<provider>/<model>", pointing
// at the gateway with magpie's own key — a model with no key of its own
// would be sent the user's xAI sign-in — so the catalog joins Grok's own
// models in its /model picker.
//
// A signed-in Grok also takes remote "campaign" patches from xAI, applied
// above config.toml, and a launch campaign sets models.default (September
// 2026's grok-4.7-launch did): a default picked in magpie was ignored and
// every new session started on the campaign's model. So a default picked
// here turns campaigns off ([features] campaigns = false), and clearing it
// gives them back.

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/extension"
	builtingrok "github.com/yetone/magpie/internal/extension/builtin/grok"
	"github.com/yetone/magpie/internal/filememo"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// grokEfforts are the reasoning efforts Grok knows.
var grokEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// grokCompactAt is where Long conversations has Grok Build compact m, as
// it has Codex and Claude Code (codexcat's rule): the threshold set on the
// model or its provider, else settings' working window on a longer one,
// and the whole window under Full window (uk.jent on Discord: dozens of
// models told 1M, each set to 300K by hand). 0 when m's window isn't
// known.
func grokCompactAt(st settings.Settings, m catalog.Model) int {
	c := m.Context
	if c <= 0 {
		return 0
	}
	if m.Compact > 0 {
		return min(c, m.Compact)
	}
	return st.Working(c)
}

// grokPercent is the auto_compact_threshold_percent that has Grok Build
// compact at tokens on a window of window: 0 (Grok's own default) when it
// compacts at none of it. Grok Build's context_window is the model's
// window, sent to the model and shown as such, and it compacts at a
// percent of it, 85 unless [model.<id>] or [session]
// auto_compact_threshold_percent says otherwise (grok-build's
// resolve_auto_compact_threshold_percent). magpie once wrote the
// threshold as the window, so a 1M model told 300K compacted at 255K and
// never reached 300K (@xiancrong on X). Rounded down, so it never
// compacts later than tokens.
func grokPercent(tokens, window int) int {
	if tokens <= 0 || window <= 0 || tokens >= window {
		return 0
	}
	return max(1, tokens*100/window)
}

// grokPercentAt is grokPercent with the percent of that threshold the
// user picked for the agent (settings.AgentCompactPcts), 0 for none: 65
// under Full window, where the threshold is the whole window, is 65.
func grokPercentAt(tokens, window, pct int) int {
	if pct <= 0 || pct >= 100 || tokens <= 0 || window <= 0 {
		return grokPercent(tokens, window)
	}
	return max(1, min(tokens, window)*pct/window)
}

// grokOwnWindow is a context_window the user set in magpie's table for m
// themselves, which a sync keeps: one other than magpie last gave it. With
// no record of magpie's (wrote nil, a config an older magpie wrote, or a
// model new to the record), one other than the model's whole window, which
// an older magpie wrote, and other than w, which magpie gives it now.
func grokOwnWindow(m catalog.Model, w int, had, wrote map[string]int) (int, bool) {
	n, ok := had[m.ID]
	if !ok || n <= 0 || n == w {
		return 0, false
	}
	if prev, ok := wrote[m.ID]; ok {
		return n, n != prev
	}
	return n, n != m.Context
}

// grokOwnPercent is an auto_compact_threshold_percent the user set in
// magpie's table for m themselves: one other than magpie last gave it, or
// one magpie gave none (a magpie before this one never wrote the key).
func grokOwnPercent(m catalog.Model, had, wrote map[string]int) (int, bool) {
	n, ok := had[m.ID]
	if !ok || n < 0 || n > 100 {
		return 0, false
	}
	if prev, ok := wrote[m.ID]; ok && prev == n {
		return 0, false
	}
	return n, true
}

// grokBackend is the api_backend a model of magpie's is asked on: the API
// its provider serves it on natively, so the gateway relays what Grok sent
// as it is instead of translating Chat Completions. Grok Build takes
// "chat_completions" (its default), "responses" and "messages" (Anthropic
// Messages) on each [model.*] table, and sends each to base_url's
// /chat/completions, /responses or /messages, so the one /v1 serves all
// three. A model whose native API is Chat or not known stays on Chat.
func grokBackend(m catalog.Model) string {
	switch {
	case slices.Contains(m.APIs, string(provider.Responses)):
		return "responses"
	case slices.Contains(m.APIs, string(provider.Anthropic)):
		return "messages"
	}
	return "chat_completions"
}

func grokPlanWithPct(agentID string, options builtingrok.Options, snap sdk.ActionSettings) (sdk.AgentPlan, builtingrok.Recovery, error) {
	if len(snap.Files) != 1 || snap.Files[0].Path != builtingrok.SettingsFile {
		return sdk.AgentPlan{}, builtingrok.Recovery{}, errors.New("Grok settings plan needs config.toml")
	}
	file := snap.Files[0]
	raw := edit.TrimBOM(file.Body)
	var body []byte
	var recovery builtingrok.Recovery
	var err error
	if options.Action == builtingrok.SyncCatalog {
		wired, err := edit.HasTOMLTablePrefix(file.Path, raw, builtingrok.ModelTablePrefix)
		if err != nil {
			return sdk.AgentPlan{}, builtingrok.Recovery{}, err
		}
		if !wired {
			return sdk.AgentPlan{}, builtingrok.Recovery{}, nil
		}
		_, models, err := edit.ReadTOMLTableSnapshot(file.Path, raw, "models")
		if err != nil {
			return sdk.AgentPlan{}, builtingrok.Recovery{}, err
		}
		work := raw
		if models.Scalar("default") != "" {
			_, features, err := edit.ReadTOMLTableSnapshot(file.Path, work, "features")
			if err != nil {
				return sdk.AgentPlan{}, builtingrok.Recovery{}, err
			}
			if features.Scalar("campaigns") != "false" {
				work, err = edit.RewriteTOMLKey(file.Path, work, "features", "campaigns", false)
				if err != nil {
					return sdk.AgentPlan{}, builtingrok.Recovery{}, err
				}
			}
		}
		body, recovery, err = grokRewriteCatalog(agentID, options, file.Path, work, "")
	} else {
		_, models, err := edit.ReadTOMLTableSnapshot(file.Path, raw, "models")
		if err != nil {
			return sdk.AgentPlan{}, builtingrok.Recovery{}, err
		}
		_, features, err := edit.ReadTOMLTableSnapshot(file.Path, raw, "features")
		if err != nil {
			return sdk.AgentPlan{}, builtingrok.Recovery{}, err
		}
		body, recovery, err = grokRewriteCatalog(agentID, options, file.Path, raw, models.Scalar("default_reasoning_effort"))
		if err == nil && features.Scalar("campaigns") != "false" {
			body, err = edit.RewriteTOMLKey(file.Path, body, "features", "campaigns", false)
		}
		if err == nil {
			body, err = edit.RewriteTOMLKey(file.Path, body, "models", "default", options.Value)
		}
	}
	if err != nil {
		return sdk.AgentPlan{}, builtingrok.Recovery{}, err
	}
	if bytes.Equal(body, raw) {
		return sdk.AgentPlan{}, recovery, nil
	}
	return sdk.AgentPlan{Files: []sdk.FileChange{{Path: file.Path, Body: body, BeforeHash: file.BeforeHash}}}, recovery, nil
}

func grokRewriteCatalog(agentID string, options builtingrok.Options, path string, raw []byte, effort string) ([]byte, builtingrok.Recovery, error) {
	if options.Catalog == nil {
		return nil, builtingrok.Recovery{}, errors.New("Grok settings plan needs the visible catalog")
	}
	had, err := builtingrok.ReadModelSettings(raw)
	if err != nil {
		return nil, builtingrok.Recovery{}, edit.AtFile(path, err)
	}
	var previousWindows, previousPercents map[string]int
	_ = json.Unmarshal([]byte(options.Windows), &previousWindows)
	_ = json.Unmarshal([]byte(options.Percents), &previousPercents)
	visible := options.Catalog()
	st := settings.Load().ForAgent(agentID)
	compactPct := st.CompactPercent(agentID)
	var tables []edit.Table
	windows, percents := map[string]int{}, map[string]int{}
	for _, m := range visible.Models {
		kvs := []edit.KV{
			{Path: "model", Value: m.ID},
			{Path: "name", Value: m.Name},
			{Path: "base_url", Value: visible.URL},
			{Path: "api_key", Value: visible.Key},
			{Path: "api_backend", Value: grokBackend(m)},
		}
		window := 0
		if c := m.Context; c > 0 {
			windows[m.ID], window = c, c
			if n, ok := grokOwnWindow(m, c, had.Windows, previousWindows); ok {
				window = n
			}
			kvs = append(kvs, edit.KV{Path: "context_window", Value: window})
		}
		if p, ok := grokOwnPercent(m, had.Percents, previousPercents); ok {
			kvs = append(kvs, edit.KV{Path: "auto_compact_threshold_percent", Value: p})
		} else if p := grokPercentAt(grokCompactAt(st, m), window, compactPct); p > 0 && !had.SessionPercent {
			percents[m.ID] = p
			kvs = append(kvs, edit.KV{Path: "auto_compact_threshold_percent", Value: p})
		}
		var allowed []string
		for _, e := range grokEfforts {
			if slices.Contains(m.Efforts, e) {
				allowed = append(allowed, strconv.Quote(e))
			}
		}
		if len(allowed) > 0 {
			kvs = append(kvs, edit.KV{Path: "reasoning_efforts", Value: edit.Raw("[" + strings.Join(allowed, ", ") + "]")})
		}
		tables = append(tables, edit.Table{Name: "model." + strconv.Quote(magpieID+"/"+m.ID), KVs: kvs})
	}
	body, err := edit.RewriteTOMLTablesMatching(path, raw, nil, []string{builtingrok.ModelTablePrefix}, tables)
	if err != nil {
		return nil, builtingrok.Recovery{}, err
	}
	if effort != "" {
		if allowed := catalog.Efforts(visible.Models, options.GatewayModel); allowed != nil && !slices.Contains(allowed, effort) {
			nearest := catalog.NearestEffort(effort, allowed)
			if !slices.Contains(allowed, nearest) {
				nearest = ""
			}
			if nearest == "" {
				body, err = edit.RewriteTOMLWithoutKey(path, body, "models", "default_reasoning_effort")
			} else {
				body, err = edit.RewriteTOMLKey(path, body, "models", "default_reasoning_effort", nearest)
			}
			if err != nil {
				return nil, builtingrok.Recovery{}, err
			}
		}
	}
	var recovery builtingrok.Recovery
	if options.Windows == "" || !maps.Equal(windows, previousWindows) {
		b, _ := json.Marshal(windows)
		recovery.Windows = string(b)
	}
	if options.Percents == "" || !maps.Equal(percents, previousPercents) {
		b, _ := json.Marshal(percents)
		recovery.Percents = string(b)
	}
	return body, recovery, nil
}

func grok(home string) *Agent { return grokIn(here(home)) }

// grokIn is Grok Build at a place: this machine's home, or a WSL distro's
// (see wsl.go), where GROK_HOME isn't read and its models name the gateway
// as the distro reaches it.
func grokIn(at place) *Agent {
	return grokLikeIn(grokBuild, at)
}

// grokKind is an agent that keeps Grok Build's config.toml: Grok Build
// itself, or a fork of it (Kigi) with a home and a name of its own.
type grokKind struct {
	id, name, icon string
	aliases, ua    []string
	// env names the home it is moved to, else dir under the user's home
	env, dir string
	// proc is the pattern of its running process (Running), and notice
	// what it says after a change while one runs
	proc   string
	notice notice
	// options are its own models and magpie's, for the model field
	options func(dir, path, cur string) []Option
}

var grokBuild = grokKind{
	id: "grok", name: "Grok Build", icon: "xai",
	aliases: []string{"grok-build", "grok-cli"},
	ua:      []string{"grok-shell", "grok-pager", "xai-grok-build"}, // grok-pager: its terminal front end
	env:     "GROK_HOME", dir: ".grok",
	proc: `(^|/)grok( |$)`, notice: noticeGrok,
	options: func(dir, path, cur string) []Option {
		// magpie's rows for the account Grok Build is signed in
		// to are its own models a second time: they fold into
		// one row (Fate on Discord: grokbuild 在登录态下会加载重复的模型)
		return joinedVia(grokOwnOptions(dir, path, cur), grokVia(), [2]string{"grok same", dir + "\x00" + path})
	},
}

// grokLikeIn is the agent of kind k at a place.
func grokLikeIn(k grokKind, at place) *Agent {
	dir := at.getenv(k.env)
	if dir == "" {
		dir = at.join(k.dir)
	}
	path := filepath.Join(dir, builtingrok.SettingsFile)
	get := func(key string) (string, error) {
		models, err := edit.GetTOMLTable(path, "models")
		return models[key], err
	}
	keyWindows, keyPercents := k.id+":"+path+":windows", k.id+":"+path+":percents"
	apply := func(action builtingrok.Action, value string) error {
		options := builtingrok.Options{
			Action: action, Name: k.name, Value: value,
		}
		if action == builtingrok.SelectModel {
			if ref, ok := cutMagpie(value); ok {
				options.GatewayModel = ref
			}
		}
		if options.GatewayModel != "" || action == builtingrok.SyncCatalog {
			saved := stashShared()
			options.Windows, options.Percents = saved[keyWindows], saved[keyPercents]
			options.Catalog = func() builtingrok.Catalog {
				url := at.v1()
				return builtingrok.Catalog{
					URL: url, Key: keyAt(url), Models: sharedModels(k.id),
					Working: settings.Load().ForAgent(k.id).Working,
				}
			}
		}
		var recovery builtingrok.Recovery
		err := extension.ApplyLinkedAgentPlan(options, func(options builtingrok.Options, snap sdk.ActionSettings) (sdk.AgentPlan, error) {
			var plan sdk.AgentPlan
			var pending builtingrok.Recovery
			var err error
			if options.GatewayModel != "" || options.Action == builtingrok.SyncCatalog {
				plan, pending, err = grokPlanWithPct(k.id, options, snap)
			} else {
				plan, pending, err = builtingrok.Plan(options, snap)
			}
			recovery = pending
			return plan, err
		}, extension.LinkedActionFile{Name: builtingrok.SettingsFile, Path: path})
		if err != nil {
			return err
		}
		if recovery.Forget {
			forget(keyWindows, keyPercents)
		} else if recovery.Windows != "" || recovery.Percents != "" {
			put := map[string]string{}
			if recovery.Windows != "" {
				put[keyWindows] = recovery.Windows
			}
			if recovery.Percents != "" {
				put[keyPercents] = recovery.Percents
			}
			stash(put)
		}
		return nil
	}
	// the efforts of a model through magpie, as its catalog entry has them
	efforts := func(model string) []string {
		ref, ok := strings.CutPrefix(model, magpieID+"/")
		if !ok {
			return nil
		}
		return catalog.Efforts(sharedModels(k.id), ref) // only read
	}
	agent := &Agent{
		ID: k.id, Name: k.name, Icon: k.icon, Aliases: k.aliases, Spelled: prefixed,
		UA:  k.ua,
		Dir: dir, Path: path,
		Sync: func() error { return apply(builtingrok.SyncCatalog, "") },
		Notice: func() string {
			if Running(k.proc) {
				return k.notice.String()
			}
			return ""
		},
		Check: func() string {
			v, err := get("default")
			if err != nil {
				return err.Error()
			}
			if !usesMagpie(v) {
				return ""
			}
			t, err := edit.GetTOMLTable(path, "model."+strconv.Quote(v))
			if err != nil {
				return err.Error()
			}
			if t == nil {
				return k.name + "'s [model." + strconv.Quote(v) + "] (config.toml) is gone, so it no longer reaches magpie"
			}
			return wiringOff(k.name, path, func(k string) (string, bool) { v, ok := t[k]; return v, ok },
				"base_url", at.v1(), "api_key", at.gwKey())
		},
		Fields: []Field{
			{
				Key: "model", Label: "model",
				Get: func() string { v, _ := get("default"); return v },
				Set: func(v string) error { return apply(builtingrok.SelectModel, v) },
				Options: func(cur map[string]string) []Option {
					return k.options(dir, path, cur["model"])
				},
			},
			{
				// the effort new sessions start with; Grok applies it to a
				// model that supports it and ignores it otherwise
				Key: "effort", Label: "effort",
				Get: func() string { v, _ := get("default_reasoning_effort"); return v },
				Set: func(v string) error { return apply(builtingrok.SetEffort, v) },
				Options: func(cur map[string]string) []Option {
					if es := efforts(cur["model"]); es != nil {
						return static(es...)
					}
					return static("low", "medium", "high")
				},
			},
		},
	}
	extensionFenceLocalAtomic(agent, []string{path})
	return agent
}

// grokOwnOptions are the models Grok Build offers its signed-in account: as
// it last listed them itself (models_cache.json in its home), and as magpie
// last listed them for a Grok subscription; then the models of the user's
// own config.toml tables, and the current one. Grok asks for them itself,
// on its sign-in or their own key, so each says so (Direct): a row not
// connected listed nothing of Grok's own, only magpie's, unless a Grok
// subscription was signed in in magpie (EZN7L2C3, #834).
// grokVia is magpie's rows for Grok Build, each marked Same where it is
// the account Grok Build is signed in to, kept as viaMagpieShared keeps
// its list: a copy marked again for every look was most of what the
// window's state spent on Grok Build. Read only.
func grokVia() []Option {
	return builtOptions.shared("grok\x00"+magpieID+"/\x00same", func() []Option {
		opts := buildVia("grok", magpieID+"/")
		for i := range opts {
			opts[i].Same = opts[i].own
		}
		return opts
	})
}

// grokCached is a model in Grok Build's models_cache.json that it shows.
type grokCached struct{ id, name string }

// grokCache is models_cache.json's shown models, read again only once the
// file changed: it is a few hundred KB, read and walked for every look.
func grokCache(path string) []grokCached {
	ms, _ := filememo.Read("grok models cache", path, func(raw []byte) ([]grokCached, error) {
		var out []grokCached
		gjson.GetBytes(raw, "models").ForEach(func(k, v gjson.Result) bool {
			if !v.Get("info.hidden").Bool() {
				out = append(out, grokCached{k.String(), v.Get("info.name").String()})
			}
			return true
		})
		return out, nil
	})
	return ms
}

func grokOwnOptions(dir, path, cur string) []Option {
	seen := map[string]bool{}
	var out []Option
	add := func(id, name, direct string) {
		if id == "" || seen[id] || strings.HasPrefix(id, magpieID+"/") {
			return
		}
		seen[id] = true
		o := Option{Value: id, Icon: "xai", Direct: direct}
		if name != "" && name != id {
			o.Label = name
		}
		out = append(out, o)
	}
	// dir and path empty: a stopped distro's, whose files aren't read (#3896)
	if dir != "" {
		for _, m := range grokCache(filepath.Join(dir, "models_cache.json")) {
			add(m.id, m.name, "xAI")
		}
	}
	ms, _, _ := catalog.Live("grok")
	for _, m := range ms {
		add(m.ID, "", "xAI")
	}
	// the user's own [model."<id>"] tables, each on its own endpoint
	if path != "" {
		_ = edit.EachTOMLTable(path, func(t edit.TOMLTable) {
			id, ok := strings.CutPrefix(t.Name(), "model.")
			if !ok {
				return
			}
			if u, err := strconv.Unquote(id); err == nil {
				id = u
			}
			direct := "xAI"
			if h := hostOf(t.Scalar("base_url")); h != "" {
				direct = h
			}
			add(id, t.Scalar("name"), direct)
		})
	}
	if cur != "" && !seen[cur] && !strings.HasPrefix(cur, magpieID+"/") {
		out = append([]Option{{Value: cur, Icon: modelIcon("", cur), Direct: "xAI"}}, out...)
	}
	return group("Grok Build", out)
}

// what grok says after a change (notice.go)
var (
	noticeGrok = newNotice("Grok Build reads its settings at start-up — restart open grok sessions to use this.")
)
