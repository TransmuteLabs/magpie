package agent

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/jsonc"
	"github.com/yetone/magpie/internal/agentenv"
	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/desktopdir"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/extension"
	builtinclaude "github.com/yetone/magpie/internal/extension/builtin/claude"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/lazyre"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// Claude Code reads its endpoint from the `env` block of settings.json.
// Pointing ANTHROPIC_BASE_URL at the gateway and naming a catalog model as
// its model (and in the variables the aliases opus/sonnet/haiku resolve
// through) is all it takes to run it on any provider.

var claudeAboutEnv = builtinclaude.TierLabelKeys(claudeTiers)

// claudeOwnEnv are the models a user may have set for their
// own endpoint, which magpie's take the place of while it is wired in and
// gives back when it steps out, with what the user's env says about each
// tier's model. ANTHROPIC_MODEL, their main model, too: magpie takes it
// out while wired in (writeTiers), and it was lost for good. So is their
// auto mode classifier's model (claudeAutoModeEnv): one set while magpie
// is wired in is left to the user.
var claudeOwnEnv = slices.Concat(claudeModelEnv, claudeAboutEnv)

// claudeAutoModeEnv is the model Claude Code's client-side auto mode
// classifier runs on, the one that judges each action before it runs
// (2.1.302; Linka on Discord). Unset, Claude Code picks its own (the
// sonnet tier's model, else Sonnet). It doesn't move server-side auto
// mode, and a classifier model Anthropic configures for the account
// comes before it.
const claudeAutoModeEnv = builtinclaude.AutoModeEnv

// claudeAdvisorEnv turns Claude Code's advisor (/advisor, settings.json's
// advisorModel) on for any model (2.1.316): without it, Claude Code sends
// the advisor only for Anthropic's own models by their public names, and
// a model on magpie gets none. The advisor field writes it, and magpie's
// gateway runs the advisor for a model whose upstream can't
// (internal/gateway/advisor_serve.go).
const claudeAdvisorEnv = builtinclaude.AdvisorEnv

// claudeNoClassifier are the Claude models Claude Code 2.1.303 won't run
// its classifier on from claudeAutoModeEnv ("the API's safeguards refuse
// the classifier's escalated check on it"): it warns and takes its own
// pick instead, so the auto mode field doesn't offer them.
var claudeNoClassifier = []string{"claude-sonnet-5-5", "claude-opus-5-5", "claude-opus-5"}

// claudeClouds are the clouds Claude Code's provider switches
// (agentenv.ClaudeProviders) send its requests to, named as Claude Code
// 2.1.300 names them. Each has an endpoint variable of its own
// (ANTHROPIC_BEDROCK_BASE_URL, …), and ANTHROPIC_BASE_URL is passed over,
// so a Claude Code with one on never reaches magpie: Bedrock refused
// magpie's model ids (jw1dev on X).
var claudeClouds = map[string]string{
	"CLAUDE_CODE_USE_BEDROCK":                "Amazon Bedrock",
	"CLAUDE_CODE_USE_VERTEX":                 "Google Vertex AI",
	"CLAUDE_CODE_USE_FOUNDRY":                "Microsoft Foundry",
	"CLAUDE_CODE_USE_ANTHROPIC_AWS":          "Claude Platform on AWS",
	"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD": "Claude Platform on Google Cloud",
	"CLAUDE_CODE_USE_MANTLE":                 "Amazon Bedrock (Mantle)",
}

// claudeShellEnv is a variable as a Claude Code started in a terminal has
// it: the login shell's, else magpie's own; a var so tests can say.
var claudeShellEnv = func(k string) string {
	if v := loginEnv(k); v != "" {
		return v
	}
	return os.Getenv(k)
}

// claudeCloud says which provider switch (claudeClouds) takes the Claude
// Code whose settings.json is at path onto a cloud, past magpie, and where
// it is set; "" when none is on. Claude Code puts the env of .claude.json,
// then of the user's settings, then of an administrator's managed settings
// over the environment it was started in, so the last of those that has
// the variable is the one it goes by. A project's .claude/settings.json is
// not looked at: magpie doesn't know which folders Claude Code runs in.
func claudeCloud(at place, path string) string {
	_, why := claudeCloudAt(at, path)
	return why
}

// claudeSwitchOn reports whether a Claude Code switch value is turned on.
func claudeSwitchOn(v string) bool { return builtinclaude.CloudSwitchOn(v) }

// claudeCloudAt is claudeCloud with the file the switch is set in, as
// given ("" for the shell): one in path itself is what connecting Claude
// Code takes out (dropClouds), so Check's, and one elsewhere Outside's.
func claudeCloudAt(at place, path string) (string, string) {
	for _, k := range agentenv.ClaudeProviders {
		v, f, set := claudeEnvAt(at, path, k)
		if set && builtinclaude.CloudSwitchOn(v) {
			return f, noticeClaudeCloudFile.say("file", at.native(f), "var", k, "cloud", claudeClouds[k])
		}
		// a distro's environment magpie can't read
		if !set && at.spell == nil && builtinclaude.CloudSwitchOn(claudeShellEnv(k)) {
			return "", noticeClaudeCloudShell.say("var", k, "cloud", claudeClouds[k])
		}
	}
	return "", ""
}

// claudeEnvAt is the value of the variable k that the Claude Code whose
// settings.json is at path goes by from its settings files, and the file
// it is set in, as given: Claude Code puts the env of .claude.json, then
// of the user's settings, then of an administrator's managed settings over
// the environment it was started in, so the first of managed, path and
// .claude.json that has k is the one. set is false when none has it (or
// can be read), and the environment it was started in decides.
func claudeEnvAt(at place, path, k string) (v, file string, set bool) {
	for _, f := range []string{claudeManagedAt(at), path, claudeGlobal(at, filepath.Dir(path))} {
		if v, has := edit.GetJSON(f, "env."+k); has {
			return v, f, true
		}
	}
	return "", "", false
}

// claudeManagedAt is the managed settings file (an administrator's) of
// the Claude Code at at, which wins over every other settings file and a
// --settings flag.
func claudeManagedAt(at place) string {
	if at.sys != nil {
		return at.sys("/etc/claude-code/managed-settings.json")
	}
	return claudeManaged()
}

// claudeBaseURLIn says which of files, given in Claude Code's precedence
// (managed, then settings.json, then .claude.json), is the first to name
// an ANTHROPIC_BASE_URL, when that one isn't the gateway: the file as
// given and the URL, both "" when the first that names one is magpie's or
// none does. Claude Code puts the env of .claude.json, then the user's
// settings, then managed settings over the environment it was started in
// (claudeCloud), so an outer tool's env (T3 Code's instance env) loses to
// them. A base URL that reaches magpie another way (a reverse proxy,
// reachesMagpie) is magpie's. The shell isn't read: an outer tool's env
// overwrites a base URL exported there, so only these files win over it.
func claudeBaseURLIn(at place, files ...string) (string, string) {
	for _, f := range files {
		v, has := edit.GetJSON(f, "env.ANTHROPIC_BASE_URL")
		if !has {
			continue
		}
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		if sameAddress(v, at.gw()) || reachesMagpie(v, at.gw()) {
			return "", ""
		}
		return f, v
	}
	return "", ""
}

// claudeGlobal is the global config of the Claude Code whose folder is dir
// (its .claude.json), where Claude Code 2.1.316 reads it: a .config.json in
// the folder that isn't empty, left by an older Claude Code, else
// .claude.json in $CLAUDE_CONFIG_DIR, else in the home folder.
func claudeGlobal(at place, dir string) string {
	if fi, err := os.Stat(filepath.Join(dir, ".config.json")); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
		return filepath.Join(dir, ".config.json")
	}
	if dir == at.join(".claude") && (at.dir != "" || at.getenv("CLAUDE_CONFIG_DIR") == "") {
		return at.join(".claude.json")
	}
	return filepath.Join(dir, ".claude.json")
}

// claudeOnboardMark is what Claude Code keeps in its global config once
// its first run is done: until then each start opens on the theme picker,
// then, signed in nowhere, the choice of a sign-in (KoiLx0 on X: Claude
// Code through magpie still asked for both on a computer it hadn't run on).
const claudeOnboardMark = "hasCompletedOnboarding"

// claudeOnboard marks Claude Code's first run done in its global config at
// file, where it isn't marked either way; true when it wrote the mark. A
// file it can't read or parse is left alone, as is every other key in it.
func claudeOnboard(file string) bool {
	if edit.HasJSON(file, claudeOnboardMark) {
		return false
	}
	// SetJSON writes nothing to a file it can't read or parse
	return edit.SetJSON(file, edit.KV{Path: claudeOnboardMark, Value: true}) == nil
}

// claudeUnonboard takes out the mark claudeOnboard wrote, back to Claude
// Code as installed, whose first run then signs it in to Anthropic; kept
// once Claude Code has a sign-in or ran its own first run there since.
func claudeUnonboard(file string) {
	v, has := edit.GetJSON(file, claudeOnboardMark)
	if !has || v != "true" {
		return
	}
	for _, k := range []string{"oauthAccount", "lastOnboardingVersion"} {
		if edit.HasJSON(file, k) {
			return
		}
	}
	_ = edit.DelJSON(file, claudeOnboardMark)
}

// claudeTiers are the aliases Claude Code resolves (/model opus, a
// subagent's "model: haiku", …), each of which can have a model of its own.
// A tier that has none follows the main model.
var claudeTiers = []string{"opus", "sonnet", "haiku", "fable"}

// ClaudeTier reports whether v is one of Claude Code's aliases
// (claudeTiers), as a subagent's file names its model.
func ClaudeTier(v string) bool { return slices.Contains(claudeTiers, v) }

// claudeEfforts are the levels Claude Code starts with: settings.json
// keeps the first four, max is claudeEffortEnv.
var claudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// claudeEffortEnv is the effort every Claude Code session asks for, max
// among them. It outranks /effort, so only max, which settings.json can't
// keep, is written there.
const claudeEffortEnv = builtinclaude.EffortEnv

// claudeNameRe finds the Claude model an id names, as Claude Code matches it
// to its settings: claude-opus-5-5 in claude-opus-5-5[1m], in a dated id or
// under a provider's prefix (anthropic/…).
var claudeNameRe = lazyre.New(`claude-(opus|sonnet|haiku|fable)-(\d+)(?:-(\d{1,2}))?(?:[^0-9]|$)`)

// claudeName is the Claude model a model id names, "" for another vendor's,
// an alias (opus) or none. A version written with a dot (claude-opus-4.6)
// is the one Claude Code is given with dashes (provider.ClaudeSpelled).
func claudeName(model string) string {
	m := claudeNameRe.FindStringSubmatch(strings.ToLower(provider.ClaudeDashed(model)))
	if m == nil {
		return ""
	}
	name := "claude-" + m[1] + "-" + m[2]
	if m[3] != "" {
		name += "-" + m[3]
	}
	return name
}

// ClaudeNative1M reports whether model is a Claude model that Claude Code
// runs with a native 1M context window by default without a [1m] suffix
// (Fable models, Sonnet 5+, Haiku 5.5+, and Opus 4.7+). Opus 4.6 and
// Sonnet 4.6 reach 1M only through [1m] and return false here.
func ClaudeNative1M(model string) bool {
	m := claudeNameRe.FindStringSubmatch(strings.ToLower(provider.ClaudeDashed(model)))
	if m == nil {
		return false
	}
	major, _ := strconv.Atoi(m[2])
	minor, _ := strconv.Atoi(m[3])
	switch m[1] {
	case "fable":
		return true
	case "sonnet":
		return major >= 5
	case "haiku":
		return major > 5 || (major == 5 && minor >= 5)
	case "opus":
		return major > 4 || (major == 4 && minor >= 7)
	default:
		return false
	}
}

// claudeEffortsFor is the levels Claude Code sends a model at, as 2.1.285
// sends them: Opus 4.5 takes up to high, Opus and Sonnet 4.6 skip xhigh, the
// Haiku and older Claude models none; any higher level runs as the highest
// below it. A model it doesn't know (another vendor's through magpie, a Claude
// newer than it) gets the level as set.
func claudeEffortsFor(model string) []string {
	switch claudeName(model) {
	case "claude-opus-4-5":
		return []string{"low", "medium", "high"}
	case "claude-opus-4-6", "claude-sonnet-4-6":
		return []string{"low", "medium", "high", "max"}
	case "claude-haiku-4-5", "claude-sonnet-4-5", "claude-opus-4", "claude-sonnet-4":
		return nil
	case "":
		if strings.Contains(strings.ToLower(model), "claude-3") {
			return nil
		}
	}
	return claudeEfforts
}

// claudeTopEffort is the models the effortLevel at the top of the user's
// settings.json applies to: Opus 5, Fable 5.1 and those before them. Opus
// 5.5, Fable 5.2 and every Claude model after them (any Claude Code doesn't
// know) read only modelSettings.<model>.effortLevel (2.1.251 on; 2.1.321's
// list of models that read the top one ends at Fable 5.1 and Mythos 5.1);
// another vendor's reads the top one.
var claudeTopEffort = []string{
	"claude-opus-4", "claude-sonnet-4", "claude-opus-4-5", "claude-sonnet-4-5", "claude-haiku-4-5",
	"claude-opus-4-6", "claude-sonnet-4-6", "claude-opus-4-7", "claude-opus-4-8",
	"claude-opus-5", "claude-sonnet-5", "claude-fable-5", "claude-fable-5-1",
}

func claudeReadsTop(model string) bool {
	n := claudeName(model)
	return n == "" || contains(claudeTopEffort, n)
}

// claudeClamp is the level Claude Code runs a model at when set to v: the
// highest the model takes at or below it, "" when it takes none.
func claudeClamp(v string, levels []string) string {
	if v == "" || len(levels) == 0 || contains(levels, v) {
		if len(levels) == 0 {
			return ""
		}
		return v
	}
	at := slices.Index(claudeEfforts, v)
	if at < 0 {
		return v
	}
	out := levels[0]
	for _, l := range levels {
		if slices.Index(claudeEfforts, l) <= at {
			out = l
		}
	}
	return out
}

// claudeAliases are the names Claude Code takes for a model besides ids.
var claudeAliases = []string{"default", "best", "opus", "sonnet", "haiku", "fable", "opusplan"}

// claudeContextEnv is the context window Claude Code takes a model it
// doesn't know for (any but Claude's own names); without it, 200K. Its
// auto-compact window (CLAUDE_CODE_AUTO_COMPACT_WINDOW, the autoCompactWindow
// setting) is only ever the smaller of its own value and this one, so this
// is what tells it where a 128K or a 400K model runs out. A name marked [1m]
// is 1M whatever it says. It is the one window Claude Code knows for any
// such model (2.1.293: none is taken from a gateway), Claude Desktop's Code
// tab's too, which runs on this settings.json (claudeDesktopWindow).
const claudeContextEnv = builtinclaude.ContextEnv

// claudeCompactEnv is where Claude Code compacts a conversation, the smaller
// of it and the model's window, a [1m] one's too. magpie sets it to
// settings.WorkingWindow, so a 1M model isn't run to 1M with every turn
// sending all of it (X: Chen, turns of ~550K tokens waiting 70–90s for a
// first token); settings.FullContext leaves it out, and so does a Claude
// model, which Anthropic runs to its whole window.
const claudeCompactEnv = builtinclaude.CompactEnv

// claudeOutputEnv is the longest reply Claude Code asks a model for. One it
// doesn't know (any but Claude's own names) it asks for 32000 at most
// (claudeUnknownOutput), whatever the model can write, so a model that
// writes more — a reasoning one, whose thinking counts toward the reply —
// stopped at "Claude's response exceeded the 32000 output token maximum"
// (H20 on Discord, DeepSeek through WorkBuddy). Claude Code caps the value
// at 128000 for such a model, and at its own maximum for a Claude model.
const claudeOutputEnv = builtinclaude.OutputTokensEnv

// claudeUnknownOutput is the reply Claude Code asks a model it doesn't know
// for without claudeOutputEnv (2.1.291).
const claudeUnknownOutput = 32000

// claudeCapsEnv tells Claude Code what a model it doesn't know can do, as
// "<model>=effort,xhigh_effort;<model>=…" (a trailing * a prefix, [1m]
// taken off the model first, the model lowercased, the pattern not). Run on
// a gateway (CLAUDE_CODE_USE_GATEWAY, as Claude Desktop's Code tab runs it)
// it otherwise takes no model of magpie's for one with effort, xhigh or max,
// so "ultracode": true, which needs xhigh, did nothing (#430). Each magpie
// model is said to have only the levels magpie knows it has, and xhigh
// with max: the gateway runs xhigh at max for one without it, and without
// xhigh_effort Claude Code turns Ultracode down (leesunrise2364 on Discord).
const claudeCapsEnv = builtinclaude.CapabilitiesEnv

// claudeReviewEnv is whether Claude Code's auto mode asks the API to review
// its actions (the dangerous-tool-use beta and `safeguards`), "0" for no.
// Behind a gateway whose model doesn't answer, 2.1.316 and earlier
// classified locally anyway and named the gateway in a notice ("this
// session isn't eligible because your requests go through
// 127.0.0.1:3425…", 1EFLOPS on X). 2.1.322, with its telemetry or
// feature flags off, refuses every action the check would judge instead
// ("Auto mode can't check actions in this session", JoyYoung2Lucky on X),
// a Claude model's on a relay too, unless this is "0"
// (gateway/automode.go). Anthropic's page on it says to set it to 0 for a
// gateway that can't run the checks: magpie does unless every model Claude
// Code can reach through it surely answers the review (claudeReviewed),
// and leaves it unset while each does. One the user set is theirs.
const claudeReviewEnv = string(builtinclaude.ReviewFlag)

// claudeSearchEnv turns Claude Code's tool search on: MCP tools are named
// in a reminder and loaded by ToolSearch when the model needs them, not
// sent whole on every request. Before 2.1.304 Claude Code kept it off
// behind an ANTHROPIC_BASE_URL other than Anthropic's, so magpie's MCP
// router sent its 245 tools' definitions, 124K tokens, on every request
// (cybercaius on Discord). 2.1.304 and later turn it on there themselves;
// "true" also keeps it on in a conversation begun without it, which
// Claude Code otherwise holds off until it is compacted. The gateway
// carries deferred tools to Anthropic upstreams and loads them in place on
// a Responses upstream that takes it (#2660); elsewhere a loaded tool is
// declared from its load on (a load changes the tools, so an OpenAI-style
// prompt cache starts again there). It never turns them away: Claude Code
// would keep tool search off for that conversation (lightwlh on X).
// One the user set is theirs: false keeps every tool declared and the cache.
const claudeSearchEnv = string(builtinclaude.SearchFlag)

// claudeReviewed reports whether every model Claude Code can reach
// through magpie has its actions reviewed, the results coming back
// (gateway.AutoModeAnswered: a Claude model on Anthropic's own API or the
// Claude subscription): each one shown to the agents in catalogs (Claude
// Code, Claude Desktop whose Code tab is Claude Code, T3 Code's instance of
// it), each member of a routing group, each provider's fallback, and each
// of models (those it is set to), judged where it resolves to. One that
// isn't turns the review off, as /model can take a session there, and
// 2.1.322 with its telemetry off then has no check at all.
func claudeReviewed(catalogs []string, models ...string) bool {
	var entries []provider.Entry
	for _, c := range catalogs {
		shown, _ := provider.CatalogFor(c)
		entries = append(entries, shown...)
	}
	answered := func(p provider.Provider, model string) bool {
		if !gateway.AutoModeAnswered(p, model) {
			return false
		}
		return !slices.ContainsFunc(provider.FallbackModels(p), func(m provider.Member) bool {
			return !gateway.AutoModeAnswered(m.Provider, m.Model)
		})
	}
	every := func(ms []provider.Member) bool {
		return len(ms) > 0 && !slices.ContainsFunc(ms, func(m provider.Member) bool { return !answered(m.Provider, m.Model) })
	}
	find := provider.GroupFinder()
	for _, e := range entries {
		if e.Group == "" {
			if !answered(*e.Provider, e.Model) {
				return false
			}
			continue
		}
		if _, ms, _ := find(e.ID); !every(ms) {
			return false
		}
	}
	judged := 0
	for _, id := range models {
		if id == "" {
			// a slot Claude Code isn't set to (no small model, say)
			continue
		}
		judged++
		if _, ms, ok := find(id); ok {
			if !every(ms) {
				return false
			}
			continue
		}
		if p, m, ok := provider.Resolve(id); ok {
			if !answered(p, m) {
				return false
			}
			continue
		}
		// Not one magpie knows: judged by its name, as the gateway would
		// judge a request for it.
		if !gateway.AutoModeReviewed(provider.Provider{}, id) {
			return false
		}
	}
	return len(entries)+judged > 0
}

// claudeCapsMax bounds claudeCapsEnv: the models Claude Code is set to go
// first, and those that don't fit after them are left as Claude Code takes
// them.
const claudeCapsMax = 8000

// claudeCaps is what Claude Code is told a model at these levels can do:
// effort for any, xhigh_effort and max_effort for those levels.
func claudeCaps(levels []string) string {
	var caps []string
	if slices.ContainsFunc(levels, func(l string) bool { return contains(claudeEfforts, l) }) {
		caps = append(caps, "effort")
		if contains(levels, "xhigh") {
			caps = append(caps, "xhigh_effort")
		}
		if contains(levels, "max") {
			caps = append(caps, "max_effort")
		}
	}
	return strings.Join(caps, ",")
}

// claudeCapabilities is claudeCapsEnv's value for magpie's models as Claude
// Code is shown them, and with desktop, as Claude Desktop hands them to it
// (mythos-magpie-<number>); first are the models it is set to, which go in
// before the rest. own leaves out the models Claude Code itself is shown,
// for when only Desktop runs on magpie. A model of Claude's it knows is
// said to have no more than it gives it, one with no levels isn't named.
func claudeCapabilities(first []string, own, desktop bool) string {
	type seg struct{ id, caps string }
	var segs []seg
	add := func(id string, levels []string) {
		// as Claude Code is given it (provider.ClaudeSpelled)
		id = strings.ToLower(strings.TrimSuffix(provider.ClaudeSpelled(id), "[1m]"))
		if id == "" || strings.ContainsAny(id, ";=,") || strings.HasSuffix(id, "*") {
			return
		}
		levels = slices.DeleteFunc(slices.Clone(levels), func(l string) bool { return !contains(claudeEffortsFor(id), l) })
		// one that reaches max without xhigh runs xhigh at max (the
		// gateway's fitEffort), and Claude Code's Ultracode needs
		// xhigh_effort (2.1.299: "Ultracode isn't available on …")
		if contains(levels, "max") && !contains(levels, "xhigh") && contains(claudeEffortsFor(id), "xhigh") {
			levels = append(levels, "xhigh")
		}
		if c := claudeCaps(levels); c != "" && !slices.ContainsFunc(segs, func(s seg) bool { return s.id == id }) {
			segs = append(segs, seg{id, c})
		}
	}
	if own {
		shown, _ := provider.CatalogFor("claude")
		for _, e := range shown {
			add(e.ID, e.Efforts)
		}
	}
	if desktop {
		shown, _ := provider.CatalogFor("claude-desktop")
		again := gateway.DesktopTierAliases()
		for _, e := range shown {
			// one named as a Claude model Claude Code knows on its own;
			// a model picked for two tiers is listed for the second too
			for _, id := range append([]string{gateway.DesktopID(e)}, again[e.ID]...) {
				if claudeName(id) == "" {
					add(id, e.Efforts)
				}
			}
		}
	}
	rank := func(s seg) int {
		if slices.ContainsFunc(first, func(f string) bool {
			return strings.ToLower(strings.TrimSuffix(provider.ClaudeSpelled(f), "[1m]")) == s.id
		}) {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(segs, func(a, b seg) int { return rank(a) - rank(b) })
	var b strings.Builder
	for _, s := range segs {
		part := s.id + "=" + s.caps
		if b.Len() > 0 {
			part = ";" + part
		}
		if b.Len()+len(part) > claudeCapsMax {
			break
		}
		b.WriteString(part)
	}
	return b.String()
}

// follow is the model tier takes while it follows the main model main:
// main, but for haiku, on a Claude model, the Haiku its provider serves.
// Claude Code runs its own small asks on the haiku tier — a session's
// title, Explore subagents, WebFetch's reading — on Haiku, which on a Claude
// subscription costs a fraction of Opus's limits (X, AncientTwo: the limits
// went much faster through magpie than in Claude Code itself).
//
// For fable, on any model that is no Fable, it is none: the fable tier is
// left unset. Claude Code takes the model ANTHROPIC_DEFAULT_FABLE_MODEL
// names for a Fable model (2.1.293: a model id equal to it is Fable), so the
// main model written there made it a Fable model to Claude Code, and on a
// Claude Pro sign-in without Fable it asked for usage credits before the
// first turn: Claude Opus fell back to Haiku (Zhenzhen on Discord), and
// another vendor's model, GPT-6.1 Sol through Codex, didn't run at all
// (#2090). Claude Code's own /model fable, asked of the gateway, still runs
// on the main model (claudeStandInAt).
func follow(tier, main string) string {
	switch tier {
	case "haiku":
		if l := claudeLight(main); l != "" {
			return l
		}
	case "fable":
		if !strings.HasPrefix(claudeName(main), "claude-fable-") {
			return ""
		}
	}
	return main
}

// followAt is the model tier takes, fixed at effort, while it follows the
// main model main: follow's, but at an effort of its own on the main model
// where follow has none, the effort being the user's pick for the tier.
func followAt(tier, main, effort string) string {
	m := follow(tier, main)
	if m == "" && effort != "" {
		m = main
	}
	return tierWith(m, effort)
}

// claudeLight is the newest Haiku served where the Claude model main is —
// the same provider, the same routing group naming (group/auto-claude-…), the
// same vendor on a router (openrouter/anthropic/claude-…) — "" when main is
// no Claude model, is a Haiku already, or there is none. Of one model's
// names it takes the one without a date.
func claudeLight(main string) string {
	ref := strings.TrimSuffix(main, "[1m]")
	i := strings.Index(ref, "/claude-")
	if j := strings.Index(ref, "-claude-"); i < 0 || j >= 0 && j < i {
		i = j
	}
	if i < 0 || strings.Contains(ref[i:], "haiku") {
		return ""
	}
	prefix := ref[:i+1] + "claude-haiku-"
	undated := func(id string) string {
		if k := strings.LastIndex(id, "-"); k >= 0 && len(id)-k == 9 && strings.Trim(id[k+1:], "0123456789") == "" {
			return id[:k]
		}
		return id
	}
	best := ""
	for _, m := range sharedModels("claude") {
		if !strings.HasPrefix(m.ID, prefix) {
			continue
		}
		if u, b := undated(m.ID), undated(best); best == "" || u > b || u == b && len(m.ID) < len(best) {
			best = m.ID
		}
	}
	return best
}

func tierEnv(tier string) string { return builtinclaude.TierModelEnv(tier) }

func budgetKey(id string) string { return builtinclaude.BudgetKey(id) }

// budgetsRead keeps the original model IDs for matching saved claims. Only
// user-owned windows are compared by Claude Code's normalized budgetKey.
func budgetsRead(raw string) map[string]string {
	var per map[string]map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &per) != nil {
		return nil
	}
	windows := make(map[string]string, len(per))
	for id, fields := range per {
		value, ok := fields["autoCompactWindow"]
		if !ok {
			continue
		}
		var text string
		if json.Unmarshal(value, &text) != nil {
			text = string(value)
		}
		windows[id] = text
	}
	return windows
}

// claudeModelEnv are the keys of Claude Code's env that name a model, each
// written as Claude Code is given it (provider.ClaudeSpelled).
var claudeModelEnv = []string{
	"ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL", claudeAutoModeEnv,
	"ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL",
}

// claudeMagpieModel says a model in Claude Code's env or its model, as
// written there, is one of magpie's: a provider/model name only magpie's
// gateway serves, at an effort or marked 1M or not. On Anthropic's own
// endpoint it is a 404, "There's an issue with the selected model"
// (roswellcsy on X).
func claudeMagpieModel(v string) bool {
	m, _ := tierAt(provider.ClaudeRead(v))
	return isMagpie(strings.TrimSuffix(m, "[1m]"))
}

// claudeSameModel says two of a tier's models as written are one model,
// whatever effort each is fixed at and however its 1M is marked: what the
// env says about the one is about the other.
func claudeSameModel(a, b string) bool {
	ma, _ := tierAt(a)
	mb, _ := tierAt(b)
	return strings.EqualFold(strings.TrimSuffix(ma, "[1m]"), strings.TrimSuffix(mb, "[1m]"))
}

// A tier (and the subagents' model) may run at an effort of its own (#536):
// the model it is on, as Claude Code is given it, is "<model>:<level>"
// (before a [1m] mark, which Claude Code takes off), and magpie's gateway
// asks that model for that level whatever Claude Code asked, as it does a
// routing group's member fixed at one (#189). Claude Code has one effort for
// a session, the main model's; the tier's model at that level is a model id
// of its own to it, so nothing else in its settings changes.

// tierAt splits a tier's model as written into the model, [1m] mark and
// all, and the effort it is fixed at, "" for none.
func tierAt(v string) (model, effort string) {
	const mark = "[1m]"
	bare, marked := strings.CutSuffix(v, mark)
	m, e := provider.MemberEffort(bare)
	if e == "" {
		return v, ""
	}
	if marked {
		m += mark
	}
	return m, e
}

// tierWith is model fixed at effort, as tierAt reads it back.
func tierWith(model, effort string) string {
	if model == "" || effort == "" {
		return model
	}
	const mark = "[1m]"
	bare, marked := strings.CutSuffix(model, mark)
	v := bare + ":" + effort
	if marked {
		v += mark
	}
	return v
}

// tierEfforts are the levels a tier on model can be fixed at: the ones
// magpie knows the model has, else those Claude Code sends it.
func tierEfforts(model string) []string {
	id := strings.TrimSuffix(model, "[1m]")
	for _, m := range sharedModels("claude") {
		if m.ID == id && len(m.Efforts) > 0 {
			return slices.DeleteFunc(slices.Clone(m.Efforts), func(l string) bool { return !contains(provider.MemberEfforts, l) })
		}
	}
	return claudeEffortsFor(model)
}

// claude is Claude Code on this machine. Cindy's bundled copy runs with
// the user's ~/.claude and ~/.claude.json and makes them on its first run,
// so with only that copy here they are Cindy's, no Claude Code to list
// (otherCopy, T_t__biu on X, #7872); its row in the Library stays, as
// Cindy's copy reads CLAUDE.md, the MCP servers in ~/.claude.json and the
// skills as Claude Code does (shared, sharedApp).
func claude(home string) *Agent {
	a := claudeIn(here(home))
	a.otherCopy = func() bool { return claudeOnlyCindys(a, home) }
	a.shared = a.Name
	a.sharedApp = cindyClaudeHere
	return a
}

// claudeRouted says the Claude Code at a place, its settings.json at path,
// sends its requests to magpie's gateway: its ANTHROPIC_BASE_URL is the
// gateway, or a proxy to it where magpie has answered (#1985,
// claudeProxied). Whatever its model and however it signs in to magpie.
func claudeRouted(at place, path string) bool {
	u, _ := edit.GetJSON(path, "env.ANTHROPIC_BASE_URL")
	return sameAddress(u, at.gw()) || claudeProxied(at, path, u)
}

// claudeIn is Claude Code as it lives at a place: this machine's home, or
// a WSL distro's (see wsl.go), its settings.json naming the gateway as it
// reaches it from there.
func claudeIn(at place) *Agent {
	path := filepath.Join(at.claudeDir(), "settings.json")
	// a model in the env is read as magpie serves it, its dashed spelling
	// taken back (claudeModelEnv)
	rawEnv := func(k string) string { v, _ := edit.GetJSON(path, "env."+k); return v }
	env := func(k string) string {
		v := rawEnv(k)
		if contains(claudeModelEnv, k) {
			v = claudeReadOwn(v)
		}
		return v
	}
	// spell is a model of magpie's as Claude Code is given it: a dotted
	// Claude version dashed, which it would read as Claude Opus 4
	// and on this computer's own file a Claude model of Claude Code's own
	// subscription is Anthropic's bare id (ClaudeBare), which Desktop's Code
	// tab can send to Anthropic as it is
	spell := func(ref string) string {
		if at.id == "" {
			ref = provider.ClaudeBare(ref)
		}
		return provider.ClaudeSpelled(ref)
	}
	model := jsonGet(path, "model")
	// routed: on magpie's gateway, or on a proxy to it where magpie has
	// answered (#1985, claudeProxied), which a pick keeps (gwAt)
	routed := func() bool { return claudeRouted(at, path) }
	// the main model while routed: settings.json's model, which Claude
	// Code's /model saves, so a model picked there holds for its next
	// sessions too (the owner: 去掉 ANTHROPIC_MODEL，让 /model 的选择对新会话也生效)
	mainModel := func() string { return claudeMain(path) }
	// the main model magpie last wrote: a tier or the subagents on it follow
	// the main model, as they do on none; on another they have one of their
	// own. A pick in /model moves the main model alone, and those following
	// it go with it when magpie next looks (Follow).
	mainKey := at.key("claude.main")
	wroteMain := func() string { return cmp.Or(stashShared()[mainKey], env("ANTHROPIC_MODEL")) }
	// mainWordKey is the word RouteModels.MainWord last wrote, so the alias magpie
	// wrote, and only that, goes back to the id once Desktop no longer
	// asks for it (Sync)
	mainWordKey := at.key("claude.main_word")
	// how Claude Code signs in to magpie (its sign-in field): with magpie's
	// key, or ("claudeai") with its own claude.ai sign-in, which it keeps
	// so: an empty ANTHROPIC_AUTH_TOKEN leaves it signed in, where a key
	// signs it out of claude.ai, and the gateway never passes the sign-in
	// on. Only where the gateway takes any key: from another machine,
	// magpie shared, it takes its sharing key alone. On this computer
	// while a key is asked here too (Settings › Network and sharing ›
	// Advanced, mrchi110108 on X), the local key goes first in its
	// address instead (claudeGW), as Claude Science's and Codex's beside
	// their own sign-ins, which the gateway takes off at its door
	// (gateway.takeLocalPathKey): its requests upstream are as before,
	// and it stays signed in when that is turned on or off. Not behind a
	// proxy or billion-context's lane, which magpie doesn't make forward
	// a path of its own: there the key takes the sign-in's place.
	// Kept in the stash, where set("") and Unwire leave it for the next
	// time it is routed.
	loginKey := at.key("claude.login")
	signInHere := func() bool {
		if at.gwKey() == gateway.Token {
			return true
		}
		if keyPathAt(at.gw()) == "" {
			return false
		}
		u := env("ANTHROPIC_BASE_URL")
		_, _, bili := biliLane(u)
		return !bili && !claudeProxied(at, path, u)
	}
	keepSignIn := func() bool { return stashShared()[loginKey] == "claudeai" && signInHere() }
	// claudeGW is the gateway's address as Claude Code is given it: with
	// the local key first in its path while it keeps its claude.ai
	// sign-in and a key is asked here (keyPathAt; "" otherwise)
	claudeGW := func() string {
		if keepSignIn() {
			return at.gw() + keyPathAt(at.gw())
		}
		return at.gw()
	}
	gwAt := func(keep bool) string {
		u := env("ANTHROPIC_BASE_URL")
		if claudeProxied(at, path, u) {
			return u
		}
		// behind billion-context's lane (its plugin's …/bili/<upstream>):
		// the gateway takes the upstream's place, so Claude Code goes
		// through bili to magpie whether bili or magpie came first, and
		// after the gateway's port moved (XueYukii on X, #7846). What it
		// forwarded to before is stashed with the user's endpoint and
		// comes back behind the lane on Disconnect.
		if p, _, ok := biliLane(u); ok {
			return p + at.gw()
		}
		if keep {
			return at.gw() + keyPathAt(at.gw())
		}
		return at.gw()
	}
	wiredKey := func() string {
		if keepSignIn() {
			return ""
		}
		return at.claudeKey()
	}
	// the gateway address magpie last wrote as Claude Code's base URL
	wroteAt := at.key("claude" + wiredAt)
	// the key in env is one magpie wrote, at this gateway address or an
	// older one: its own, or the empty one of the claude.ai sign-in kept,
	// beside the address magpie wrote with it. An empty key at an endpoint
	// of the user's own is theirs, though magpie once kept the sign-in.
	keyOurs := func() bool {
		tok, has := edit.GetJSON(path, "env.ANTHROPIC_AUTH_TOKEN")
		if ourKey(tok) || tok == at.claudeKey() {
			return true
		}
		st := stashLoad()
		u := env("ANTHROPIC_BASE_URL")
		return has && tok == "" && st[loginKey] == "claudeai" && u != "" && sameAddress(u, st[wroteAt])
	}
	// Claude Code's first run, marked done where magpie wires its key in,
	// so it starts straight into a session (claudeOnboard); claude-magpie's
	// launch folder is no config folder of Claude Code's. The stash says
	// magpie wrote the mark, for Unwire to take it out again.
	onboardKey := at.key("claude.onboarded")
	onboard := func() {
		if at.id == ClaudeLaunchID || wiredKey() == "" {
			return
		}
		if claudeOnboard(claudeGlobal(at, filepath.Dir(path))) {
			stash(map[string]string{onboardKey: "1"})
		}
	}
	unonboard := func() {
		if stashShared()[onboardKey] == "" {
			return
		}
		claudeUnonboard(claudeGlobal(at, filepath.Dir(path)))
		forget(onboardKey)
	}
	// a tier (or the subagents, "subagent") the user gave a model of their
	// own, though it is the one it would follow: it stays when the main
	// model changes
	ownKey := func(t string) string { return at.key("claude.tier_own." + t) }
	own := func(t string) bool { return stashShared()[ownKey(t)] != "" }
	// follows says a tier on model m (its effort apart) follows the main
	// model: on none, on the main model magpie last wrote, or on the model
	// it takes after that one (follow)
	follows := func(t, m string) bool {
		if own(t) {
			return false
		}
		was := strings.TrimSuffix(wroteMain(), "[1m]")
		m = strings.TrimSuffix(m, "[1m]")
		return m == "" || m == was || m == follow(t, was)
	}

	// wroteAlias says "model" is the alias magpie wrote for the main model
	// it last wrote (RouteModels.MainWord), still on that model: a tier alias the user
	// picked since stands for another model, or none of magpie's
	wroteAlias := func() bool {
		m, _ := edit.GetJSON(path, "model")
		alias := strings.TrimSuffix(m, "[1m]")
		if at.id != "" || (!contains(claudeTiers, alias) && builtinclaude.VersionedTierAlias(alias) == "") {
			return false
		}
		was := strings.TrimSuffix(stashShared()[mainKey], "[1m]")
		return was != "" && isMagpie(was) && strings.TrimSuffix(mainModel(), "[1m]") == was
	}

	// the value shown: the catalog ref while routed, else Claude's own model.
	get := func() string {
		if routed() || wroteAlias() {
			if m := mainModel(); m != "" {
				return m
			}
		}
		return model()
	}
	// the reply length magpie last wrote, kept apart from the user's own
	// in the same way
	outputKey := at.key("claude.output_tokens")
	routeClaimsKey := at.key("claude" + wireClaims)
	// Claude Code's /model lists what modelPicker says (2.1.287): while it
	// runs on magpie, that is every one of magpie's models, the routing
	// groups first as viaMagpie lists them, so the user picks among them
	// in Claude Code itself. Groups were left out, so one magpie had just
	// made the main model and every tier wasn't in /model (#1575). One the
	// user wrote is theirs. One whose every row says "via magpie" is
	// magpie's though its mark is gone (an older magpie's stash lost it),
	// so it is kept up to date rather than left as the user's: a WSL
	// Claude Code's /model kept a list without the models added since
	// (#2046, cjyrainbow).
	modelPicker := func(tiers map[string]string, customOption bool) builtinclaude.ModelPicker {
		mark1M := claude1M()
		// a model a tier is on is in /model as that tier: Claude Code
		// leaves out a picker row naming a tier's model, but compares the
		// ids whole, so a tier fixed at an effort (codex/gpt-6-luna:max)
		// kept its model's row as a second entry (#1616, iTanX). That row
		// is left out here; a tier at no effort Claude Code matches itself.
		// With the own-models switch on, replaceBuiltInOptions takes the
		// tier rows out of /model with the built-in lineup (Claude Code
		// keeps only the Default row and the picker's own), so a tier's
		// model keeps its row then, or it would be in /model nowhere.
		//
		// A list narrowed in magpie (only the picked models, or some taken
		// out) asks the same: the built-in lineup's rows go to magpie too
		// while Claude Code runs on it, and the one no tier names (Fable,
		// left unset for a main of no Fable) listed a model the user had
		// not picked beside the routing groups they had (yyhhyyyyyy on
		// Discord). A custom option of the user's own
		// (ANTHROPIC_CUSTOM_MODEL_OPTION), which the flag hides too, keeps
		// the lineup.
		// ownOption: the user's custom row, in settings.json's env or, for
		// this computer's Claude Code, the login shell's (a distro's
		// environment magpie can't read)
		ownOption := func() bool { return customOption || at.spell == nil && claudeShellEnv(claudeCustomOptionEnv) != "" }
		replace := provider.OwnModelsHidden("claude") || claudeNarrowed() && !ownOption()
		// With the lineup replaced, each tier a model is on gets a row of
		// its own too, its model the tier's word, as the lineup's tier rows
		// are: without one, "sonnet" named no row, and an app that runs
		// Claude Code with "sonnet" and matches it against /model's rows by
		// name (claude-agent-acp's resolveModelPreference, AWS Quick) took
		// "Claude Sonnet 5.5", the real Claude model, while the user had
		// put Sonnet on DeepSeek in magpie (LBaoheng24070 on X). The
		// tier's model keeps its own row, by its id, for an app that
		// lists the models by id (T3 Code: the model was in its list
		// nowhere, #8378), and the tier rows come after the models', each
		// named for its tier, so three tiers on one model aren't three
		// rows of one name.
		var onTier, tierWords []string
		for _, t := range claudeTiers {
			v := claudeReadOwn(spell(tiers[t]))
			if v == "" {
				continue
			}
			if replace {
				if !provider.PickerTiersHidden("claude") {
					tierWords = append(tierWords, t)
				}
			} else if _, e := tierAt(v); e != "" {
				onTier = append(onTier, v)
			}
		}
		// each row's label is the model's name as every agent's list calls
		// it, by the Provider in model names setting (provider.Labels): the
		// picker took the name alone, so none of the setting's three ways
		// changed /model (love1sbug on X). Its description is what the
		// label doesn't say (pickerNote).
		labels := listLabels("claude")
		var rows []builtinclaude.ModelPickerRow
		via := viaMagpieShared(at.list("claude"), "")
		alike := map[string]int{}
		for _, o := range via {
			alike[cmp.Or(labels[o.Ref], o.Label, o.Value)]++
		}
		// named is the label and description of o's row
		named := func(o Option) (label, note string) {
			label = cmp.Or(labels[o.Ref], o.Label, o.Value)
			return label, pickerNote(o, label, alike[label] > 1)
		}
		sameAs := func(v string, o Option) bool {
			return claudeSameModel(v, o.Value) || claudeSameModel(v, spell(o.Value))
		}
		for _, o := range via {
			if slices.ContainsFunc(onTier, func(v string) bool { return sameAs(v, o) }) {
				continue
			}
			label, note := named(o)
			rows = append(rows, builtinclaude.ModelPickerRow{Model: spell(mark1M(o.Value)), Label: label, Description: note})
		}
		// a tier's row is named as its model's would be, with the tier
		for _, t := range tierWords {
			v := claudeReadOwn(spell(tiers[t]))
			label, note := v, provider.ViaMagpie
			if i := slices.IndexFunc(via, func(o Option) bool { return sameAs(v, o) }); i >= 0 {
				label, note = named(via[i])
			}
			rows = append(rows, builtinclaude.ModelPickerRow{Model: t, Label: label + " (" + strings.ToUpper(t[:1]) + t[1:] + ")", Description: note})
		}
		// the switch that leaves a picker's own models out (#1642) reaches
		// here too (#4548, raclen): /model is fed by magpie all the same, so
		// with the switch off it says replaceBuiltInOptions, which takes
		// Claude Code's built-in lineup rows back out of /model — the Default
		// row stays, Claude Code keeping it as its own fallback. The flag
		// goes again with the switch on, the whole picker written either way.
		return builtinclaude.ModelPicker{Options: rows, ReplaceBuiltInOptions: replace}
	}
	// pickerRefs are the models shown in /model, as the picker lists
	// them ("[1m]" on a 1M one), none while the picker is the user's.
	// Claude Code runs a model picked there on the window it was told, and
	// beside a Claude main it was told none: a routing group of a 500K GPT
	// and a 1M Claude picked in /model ran at Claude Code's own 200K
	// (young02036 on Discord)
	pickerRefs := func() []string {
		if raw, has := edit.GetJSON(path, "modelPicker"); has && !builtinclaude.PickerOwned(raw, stashShared()[at.key(claudePickerKey)]) {
			return nil
		}
		mark1M := claude1M()
		var refs []string
		for _, o := range viaMagpieShared(at.list("claude"), "") {
			refs = append(refs, mark1M(o.Value))
		}
		return refs
	}
	desktopOn := func() bool {
		// a distro's: Claude Desktop on Windows runs a Code tab session
		// whose host is WSL on the distro's Claude Code, which reads
		// ${CLAUDE_CONFIG_DIR:-$HOME/.claude} there (4.29.0's remote
		// probe), not Windows' settings.json, and is handed the same
		// mythos-magpie id and no window; only Windows' Desktop wired
		// tells (young02036 on Discord: 500K group at "/ 200k" in WSL)
		if at.sys != nil {
			return desktopWiredAny(desktopSetsHere())
		}
		// the isolated Desktop's Code tab on a folder of its own (#6459):
		// that folder's Claude Code, and ~/.claude's no more
		if d := desktopCodeDir(at.home); d != "" {
			return at.dir != "" && filepath.Clean(at.dir) == filepath.Clean(d) && desktopWiredAny(desktopSets(desktopdir.OS, at.home, os.Getenv))
		}
		return at.id == "" && desktopWiredAny(desktopSets(desktopdir.OS, at.home, os.Getenv))
	}
	// reclaimBudgets takes back the modelSettings windows magpie wrote for
	// Claude Desktop's ids whose record (budgetsKey) is gone: lost to a
	// write of stash.json by another magpie before it was locked across
	// processes, or a cleared stash. Read as the user's, they were never
	// written again nor taken out, and held a 1M model Desktop lists to
	// 272000 with Full window on (#4574). Only a row nobody else writes
	// is taken back: one under an id magpie makes for Desktop
	// (gateway.MagpieAlias) whose value is one magpie writes whatever its
	// settings, its working window or Long conversations' value as
	// written, as reclaim takes the auto-compact window back. A row with
	// a record, any other value (an /autocompact the user ran under that
	// id), and every row when the stash can't be read for sure, are left
	// as they are.
	reclaimBudgets := func() {
		raw, ok := edit.GetJSON(path, "modelSettings")
		if !ok {
			return
		}
		long := claudeCompactCap(settings.Load().ForAgent("claude").Compact())
		ours := func(v string) bool {
			return v == strconv.Itoa(settings.WorkingWindow) || long > 0 && v == strconv.Itoa(long)
		}
		budgetsKey := at.key("claude.model_budgets")
		windows := budgetsRead(raw)
		marked := claudeWindowOptions(at, "", false).Previous.Budgets
		pending := false
		for k, v := range windows {
			if _, has := marked[k]; !has && ours(v) && gateway.MagpieAlias(k) {
				pending = true
				break
			}
		}
		if !pending || isGenKey(budgetsKey) {
			return
		}
		// the stash read again, for sure: one that can't be read is no
		// proof a record is gone. Hold the lock through the merge so
		// another writer's claims cannot be lost.
		stashMu.Lock()
		defer stashMu.Unlock()
		m, err := stashLoadChecked()
		if err != nil {
			return
		}
		var rec map[string]int
		if s := m[budgetsKey]; s != "" && json.Unmarshal([]byte(s), &rec) != nil {
			return
		}
		if rec == nil {
			rec = map[string]int{}
		}
		took := false
		for k, v := range windows {
			if _, has := rec[k]; has || !ours(v) || !gateway.MagpieAlias(k) {
				continue
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				continue
			}
			rec[k], took = n, true
		}
		if took {
			b, _ := json.Marshal(rec)
			m[budgetsKey] = string(b)
			_ = stashWrite(m)
		}
	}
	// reclaim takes back the window and the auto-compact window an older
	// magpie wrote whose record its stash lost (written before the stash
	// was locked, 270b52573a, or by a magpie whose stash.json was cleared):
	// each read as the user's own ever after, so a 272000 held a 1M model
	// to 272K in Desktop's Code tab whatever was set in magpie, and a 4000
	// from a 4K model's window (claudeDesktopWindow) stayed in the env
	// (Discord, 12-03). Only a value nobody else writes is taken back, as
	// magpiesPicker takes back a /model list (#2046): magpie's working
	// window or Long conversations' value as written for the auto-compact
	// window, and for the window one under any Claude Code takes
	// (claudeCompactMin) that is exactly the least window of the models
	// Desktop lists. A value with a record, or with none read for sure,
	// is left to compactOurs and windowOurs.
	reclaim := func() {
		compactKey := at.key("claude.compact_window")
		windowKey := at.key("claude.context_tokens")
		compactLongKey := at.key("claude.compact_long")
		cv, wv := env(claudeCompactEnv), env(claudeContextEnv)
		sh := stashShared()
		_, hc := sh[compactKey]
		_, hw := sh[windowKey]
		if !routed() && !desktopOn() {
			return
		}
		reclaimBudgets()
		if (cv == "" || hc) && (wv == "" || hw) {
			return
		}
		// the stash read again, for sure: one that can't be read is no
		// proof a record is gone
		m, err := stashLoadChecked()
		if err != nil {
			return
		}
		if v := cv; v != "" {
			if _, has := m[compactKey]; !has {
				long := claudeCompactCap(settings.Load().ForAgent("claude").Compact())
				switch {
				case long > 0 && v == strconv.Itoa(long):
					stash(map[string]string{compactKey: v, compactLongKey: "1"})
				case v == strconv.Itoa(settings.WorkingWindow):
					stash(map[string]string{compactKey: v})
				}
			}
		}
		if v := wv; v != "" {
			if _, has := m[windowKey]; !has {
				if n, err := strconv.Atoi(v); err == nil && n > 0 && n < claudeCompactMin && n == claudeDesktopLeast() {
					stash(map[string]string{windowKey: v})
				}
			}
		}
	}
	// The review is off while a model Claude Code can reach through magpie
	// doesn't answer it. Desktop's Explore compatibility is owned apart.
	writeRouteFlags := func(models ...string) error {
		desktop := desktopOn()
		catalogs := []string{"claude"}
		if desktop {
			catalogs = append(catalogs, "claude-desktop")
		}
		return applyClaudeRouteFlags(path, at, builtinclaude.RouteFlagsOptions{
			Routed: true, Desktop: desktop, SuppressReview: !claudeReviewed(catalogs, models...),
		})
	}
	// desktopPlan supplies the budgets while Claude Desktop is on
	// magpie (claudePlan, #2025): the models its Code tab runs Claude Code
	// on, and while Claude Code itself is on magpie (main set) its main
	// model's, tiers' and those /model offers (pickerRefs), each with its
	// own window under the largest. A model Claude Code knows as Claude's has its own window.
	desktopPlan := func(main string, tiers map[string]string, desktop, beside bool, current builtinclaude.WindowState) (top, def int, entries map[string]int) {
		s := settings.Load().ForAgent("claude")
		// the window each model of magpie's compacts at (claudeBudget's
		// compact), as for the main model: the user's
		// threshold for it first (#876); a Claude model, or a group of them,
		// runs to its own (#1741), as does one whose window the user typed
		// (#1809); the user's autoCompactWindow, unless they gave magpie a
		// threshold for every model; then that one, the working window
		// unless Full window. It is the model's own entry, so Desktop's
		// models have it with Claude Code itself off magpie too, where
		// Claude's own models compact as they did
		// typed: the window it is told is one the user set, on the model,
		// its provider or group, or in this agent's own Context window
		// (Entry.WindowSet; Claude Desktop's set to 1M still compacted at
		// 272K, Discord 12-03)
		work := func(ref string, listed1M, typed bool) int {
			if n := provider.CompactSet(ref); n > 0 {
				return n
			}
			if claudeModel(ref) || provider.ClaudeGroup(ref) {
				return -1
			}
			if s.CompactAt == 0 && current.UserDefault {
				return 0
			}
			if s.CompactAt == 0 && typed {
				return -1
			}
			// a model Desktop lists by its 1M id alone, which the user asked
			// for with Only each model's largest window, runs to that 1M:
			// held to the working window, Desktop's 1M entry compacted at
			// 272K (henglu486729 on X). A threshold they typed still wins
			if s.CompactAt == 0 && listed1M {
				return -1
			}
			return cmp.Or(s.Compact(), -1)
		}
		var models []claudeBudget
		var named []claudeBudget
		if desktop && !beside {
			shown, _ := provider.CatalogFor("claude-desktop")
			behaves, _ := gateway.DesktopBehavesAs()
			again := gateway.DesktopTierAliases()
			for _, e := range shown {
				for _, id := range append([]string{gateway.DesktopID(e)}, again[e.ID]...) {
					long := gateway.DesktopListed1M(e)
					b := claudeBudget{id: id, window: e.Context, long: long, compact: work(e.ID, long && e.Context >= claudeLong, e.WindowSet || provider.WindowTyped(e.ID)), behaves: behaves[id] != ""}
					switch {
					case claudeName(id) == "":
						models = append(models, b)
					case claudeModel(e.ID) || provider.ClaudeGroup(e.ID):
						// a window the user typed for it is the one it runs
						// to, which Claude Code would not take told (#7970)
						b.named, b.behaves = true, (e.WindowSet || provider.WindowTyped(e.ID)) && e.Context > 0
						named = append(named, b)
					}
				}
			}
		}
		if main != "" {
			window := map[string]int{}
			for _, m := range sharedModels("claude") {
				window[m.ID] = m.Context
			}
			// a tier fixed at an effort is handed Claude Code with it, and
			// matched by it
			refs := []string{main}
			for _, t := range claudeTiers {
				refs = append(refs, tiers[t])
			}
			// and the models /model offers, each of which it may run on
			refs = append(refs, pickerRefs()...)
			for _, v := range refs {
				m, _ := tierAt(v)
				bare := strings.TrimSuffix(m, "[1m]")
				if v == "" {
					continue
				}
				b := claudeBudget{id: spell(v), window: window[bare], long: strings.HasSuffix(v, "[1m]"), compact: work(bare, false, provider.WindowTypedFor("claude", bare))}
				if claudeModel(bare) || provider.ClaudeGroup(bare) {
					// Claude Code runs a Claude name at the window it knows
					// it by, not at the one magpie has: one the user typed
					// gets its own entry whatever that is (#7970)
					b.named, b.behaves = true, claudeTypedWindow(v) > 0
					named = append(named, b)
					continue
				}
				if !beside {
					models = append(models, b)
				}
			}
			// the one for every model else, as the variable gave it: none
			// on a Claude main model, which Anthropic runs to its own
			if m, _ := tierAt(main); !claudeModel(strings.TrimSuffix(m, "[1m]")) && !provider.ClaudeGroup(strings.TrimSuffix(m, "[1m]")) {
				def = claudeCompactCap(s.Compact())
			}
		}
		// the user's own top-level window is the one a model without an
		// entry runs at ("auto": the one Claude Code is told), in place of
		// magpie's
		base := def
		if current.UserDefault {
			def = 0
			base, _ = strconv.Atoi(current.Default)
		}
		// only under magpie's own window: the user's top-level one is
		// theirs, a Claude model's included. With none of magpie's (a
		// Claude main, Full window) a Claude model still runs to a window
		// typed for it or a threshold set for it, which writeCompact's
		// variable gave a Claude main before the plan dropped it (#7970)
		switch {
		case def > 0:
			models = append(models, named...)
		case !current.UserDefault:
			for _, b := range named {
				if b.behaves || b.compact > 0 {
					models = append(models, b)
				}
			}
		}
		top, entries = claudePlan(models, base, current.UserBudgets)
		return top, def, entries
	}
	// pickerApart says the main is one of Claude's own models (or a group
	// of them), which Anthropic runs to its own window, magpie tells
	// Claude Code no window for the rest (claudeWindow 0), and /model
	// offers a model of magpie's whose window is known: picked there, it
	// would run at Claude Code's own 200K, so each gets its own through
	// desktopPlan. A model Claude Code takes for 1M by its "[1m]", or
	// knows as Claude's, has its own already. Any other main is as
	// before: one whose window is told serves a /model pick too, and one
	// of no known window keeps the last.
	pickerApart := func(main string, tiers map[string]string) bool {
		m, _ := tierAt(main)
		bare := strings.TrimSuffix(m, "[1m]")
		if main == "" || !claudeModel(bare) && !provider.ClaudeGroup(bare) || claudeWindow(main, tiers) > 0 {
			return false
		}
		window := map[string]int{}
		for _, m := range sharedModels("claude") {
			window[m.ID] = m.Context
		}
		for _, v := range pickerRefs() {
			m, _ := tierAt(v)
			if strings.HasSuffix(m, "[1m]") || claudeModel(m) || provider.ClaudeGroup(m) {
				continue
			}
			if window[m] > 0 {
				return true
			}
		}
		return false
	}
	// pickerBelow says a model Claude Code may run on through magpie, on a
	// tier or offered in /model (pickerRefs), has a known window below the
	// one Claude Code is told for the main: the main's, or 1M for a main
	// marked [1m] beside no tier that isn't. One value serves every model
	// Claude Code doesn't know, so a 200K model picked in /model beside a
	// [1m] GLM, or a 256K one beside a 1M main, ran to the main's window
	// and compacted past its own (#4509, xiaodankasi's codefuse aliases).
	// Each then gets its own window through desktopPlan, the largest told
	// (claudePlan). A model marked [1m], or known to Claude Code as
	// Claude's, runs to its own already.
	pickerBelow := func(main string, tiers map[string]string) bool {
		if main == "" {
			return false
		}
		told := claudeWindow(main, tiers)
		if told == 0 && claudeLongMain(main) {
			told = claudeLong
		}
		if told <= 0 {
			return false
		}
		window := map[string]int{}
		for _, m := range sharedModels("claude") {
			window[m.ID] = m.Context
		}
		refs := pickerRefs()
		for _, t := range claudeTiers {
			refs = append(refs, tiers[t])
		}
		for _, v := range refs {
			m, _ := tierAt(v)
			if m == "" || strings.HasSuffix(m, "[1m]") || claudeModel(m) || provider.ClaudeGroup(m) {
				continue
			}
			// one too small for any Claude Code turn (claudeDesktopWindow)
			// is no reason to
			if w := window[m]; w >= claudeCompactMin && w < told {
				return true
			}
		}
		return false
	}
	// claudeBeside says the main model isn't one of Claude's own, magpie
	// holds it to Long conversations' window (writeCompact's variable,
	// which Claude Code takes for every model it runs on), and a Claude
	// model is on a tier or in /model: that one would be held to it too, a
	// 1M Claude Opus run at 272K (Grandly4604 on X: Kiro's Opus 5.5). The
	// window then goes top-level and each Claude model gets its own
	// (desktopPlan's beside), as a Claude main runs to its own. A
	// threshold typed for the main model or its provider, a compaction
	// window of the user's own in Claude Code, or a window typed for the
	// main model is theirs, and so is what it holds; magpie's own entries
	// are not the user's
	claudeBeside := func(main string, tiers map[string]string, current builtinclaude.WindowState) bool {
		m, _ := tierAt(main)
		bare := strings.TrimSuffix(m, "[1m]")
		if main == "" || claudeModel(bare) || provider.ClaudeGroup(bare) {
			return false
		}
		// a threshold typed for the main model or its provider is the
		// user's, held as before (#876)
		if provider.CompactSet(bare) > 0 {
			return false
		}
		s := settings.Load().ForAgent("claude")
		if s.Compact() == 0 {
			return false
		}
		if s.CompactAt == 0 && provider.WindowTypedFor("claude", bare) {
			return false
		}
		if s.CompactAt == 0 && current.UserCompactSetting {
			return false
		}
		refs := slices.Clip(pickerRefs())
		for _, t := range claudeTiers {
			refs = append(refs, tiers[t])
		}
		for _, v := range refs {
			r, _ := tierAt(v)
			r = strings.TrimSuffix(r, "[1m]")
			if r != "" && (claudeModel(r) || provider.ClaudeGroup(r)) {
				return true
			}
		}
		return false
	}
	// windowOptions tells Claude Code the window of the models it runs on
	// (claudeWindow). While Claude Desktop runs on magpie too, it is the
	// largest of theirs and each model below it gets its own
	// (desktopPlan), and so while the main model is a [1m] one beside a
	// tier that isn't: the main's own window, with each tier below it held
	// to the tier's (多喝热水 on Discord: the least tier's 246K beside a
	// [1m] DeepSeek read as the main's window under Full window, and was
	// the one it fell back to whenever Claude Code stopped taking it for
	// 1M). With a
	// CLAUDE_CODE_AUTO_COMPACT_WINDOW of the user's, which takes
	// precedence over those, the least of them, as one value serves them
	// all. One the user set is theirs.
	windowOptions := func(main string, tiers map[string]string, desktop bool, mode claudeWindowMode) builtinclaude.WindowOptions {
		reclaim()
		options := claudeWindowOptions(at, main, mode != claudeDesktopWindows || desktop)
		options.Choose = func(current builtinclaude.WindowState) builtinclaude.WindowChoice {
			var choice builtinclaude.WindowChoice
			if !current.UserContext && (desktop || mode == claudeRouteWindows) {
				if !current.UserCompact && (desktop || claudeLongMain(main) && claudeWindow(main, tiers) > 0 || pickerApart(main, tiers) || pickerBelow(main, tiers)) {
					top, def, entries := desktopPlan(main, tiers, desktop, false, current)
					if top > 0 {
						return builtinclaude.WindowChoice{Context: top, Default: def, Budgets: entries}
					}
				} else {
					choice.Context = claudeWindow(main, tiers)
					if desktop {
						if window := claudeDesktopWindow(); window > 0 && (choice.Context == 0 || window < choice.Context) {
							choice.Context = window
						}
					}
				}
			}
			if mode == claudeRouteWindows && !current.UserContext && !current.UserCompact && claudeBeside(main, tiers, current) {
				_, choice.Default, choice.Budgets = desktopPlan(main, tiers, false, true, current)
			}
			if mode == claudeRouteWindows && !current.UserCompact && choice.Default == 0 {
				choice.Compact = provider.CompactSet(main)
				if choice.Compact == 0 && !current.UserCompactSetting {
					choice.Compact = claudeTypedWindow(main)
				}
				if s := settings.Load().ForAgent("claude"); choice.Compact == 0 && !claudeModel(main) && !provider.ClaudeGroup(main) {
					choice.Compact, choice.Long = s.Compact(), true
					if s.CompactAt == 0 && (current.UserCompactSetting || provider.WindowTypedFor("claude", main)) {
						choice.Compact = 0
					}
				}
				choice.Compact = claudeCompactCap(choice.Compact)
			}
			return choice
		}
		return options
	}
	modelSettings := func(main string, tiers map[string]string, desktop bool, mode claudeWindowMode, models ...string) builtinclaude.ModelSettingsOptions {
		window := windowOptions(main, tiers, desktop, mode)
		catalog := claudeCatalogOptions(at, mode != claudeDesktopWindows)
		routed := mode == claudeRouteWindows
		if routed {
			catalog.Picker = func(customOption bool) builtinclaude.ModelPicker { return modelPicker(tiers, customOption) }
		}
		if routed || desktop {
			catalog.Capabilities = func() string { return claudeCapabilities(models, routed, desktop) }
		}
		return builtinclaude.ModelSettingsOptions{Window: &window, Catalog: &catalog}
	}
	// desktopOnly is what is written while Claude Code itself isn't on
	// magpie: Claude Desktop's Code tab still runs Claude Code on this
	// settings.json while Desktop is, so the window and capabilities of
	// Desktop's models alone; none at all when Desktop isn't either. Only
	// Claude Code's being wired in wrote them before, so a user who wired
	// in Desktop alone had 200K for every Desktop model (#1458).
	desktopOnly := func(desktop bool) error {
		if err := applyClaudeRouteFlags(path, at, builtinclaude.RouteFlagsOptions{Desktop: desktop}); err != nil {
			return err
		}
		return applyClaudeModelSettings(at, path, modelSettings("", nil, desktop, claudeDesktopWindows))
	}
	// what was last written that an open Claude Code session doesn't see:
	// it reads settings.json at start-up, only its env as it goes
	stale := ""
	// the model a subagent runs on when neither its definition nor the
	// call names one, if the user gave it one of its own: Claude Code
	// takes the Agent call's model, then the agent's frontmatter, then
	// CLAUDE_CODE_SUBAGENT_MODEL, then the session's (2.1.287). Empty
	// while it follows the main model, as magpie writes it by itself.
	// An effort with no model of their own is never written: the main
	// model at that effort in CLAUDE_CODE_SUBAGENT_MODEL pins every
	// subagent to the main model (KorenKrita on Discord).
	subagentOwn := func() string {
		w := env("CLAUDE_CODE_SUBAGENT_MODEL")
		if m, _ := tierAt(w); routed() && isMagpie(m) && (own("subagent") || m != wroteMain()) {
			return w
		}
		return ""
	}
	// the effort an older magpie wrote for subagents that follow the main
	// model, as the main model at that effort: "" for none
	subagentFollowing := func() string {
		m, e := tierAt(env("CLAUDE_CODE_SUBAGENT_MODEL"))
		if routed() && e != "" && m == wroteMain() && !own("subagent") {
			return e
		}
		return ""
	}
	// the subagents' effort the user gave with no model of their own: kept
	// in the stash, not written, and applied once they have a model
	subEffortKey := at.key("claude.subagent_effort")
	subagentSaved := func() string { return cmp.Or(stashShared()[subEffortKey], subagentFollowing()) }
	// the subagents' model as written, its effort apart: "" for each while
	// it follows the main model, which takes no effort of theirs
	subagentAt := func() (string, string) {
		m, e := tierAt(subagentOwn())
		if m == wroteMain() && !own("subagent") {
			m = ""
		}
		if m == "" {
			e = ""
		}
		return m, e
	}
	// the main model and each tier's, one that has none or follows it on
	// the main one, at its effort
	curTiers := func() (string, map[string]string) {
		main := mainModel()
		tiers := map[string]string{}
		for _, t := range claudeTiers {
			tiers[t] = env(tierEnv(t))
			if m, e := tierAt(tiers[t]); follows(t, m) {
				tiers[t] = followAt(t, main, e)
			}
		}
		return main, tiers
	}
	unroute := func(nextModel *string, effort string) error {
		unonboard()
		desktop := desktopOn()
		// the window and capabilities stay as Claude Desktop's Code tab
		// needs them while Desktop is on magpie (#1458)
		if err := applyClaudeRouteFlags(path, at, builtinclaude.RouteFlagsOptions{Desktop: desktop}); err != nil {
			return err
		}
		word := peek(mainWordKey)
		if err := restoreClaudeRoute(at, path, nextModel, effort, modelSettings("", nil, desktop, claudeRestoreWindows)); err != nil {
			return err
		}
		forgetValues(word)
		return nil
	}
	var writeTiers func(main string, tiers map[string]string) error
	set := func(v string) error {
		if v == "" {
			// Claude Code's own model, on the endpoint the user had before
			// magpie: magpie steps out, putting back their endpoint and
			// token, which stay theirs (__jingling on X: magpie claude
			// model default took their ANTHROPIC_BASE_URL and token away
			// for good)
			return unroute(&v, "")
		}
		if isMagpie(v) {
			if !routed() {
				// the user's own model, endpoint, token, tiers and
				// subagent model: back with it when magpie steps out
				// (#1050). At an older gateway address they're all
				// magpie's, and what was kept when magpie was wired in
				// stays kept.
				if !keyOurs() {
					kept := map[string]string{
						at.key("claude.model"):      model(),
						at.key("claude.base_url"):   env("ANTHROPIC_BASE_URL"),
						at.key("claude.auth_token"): env("ANTHROPIC_AUTH_TOKEN"),
					}
					for _, k := range claudeModelEnv {
						if k == claudeAutoModeEnv {
							continue
						}
						// as the user wrote it, never respelled; one of
						// magpie's own left there is not theirs to get back
						// (roswellcsy on X: it came back as their
						// ANTHROPIC_MODEL with every Disconnect)
						v := rawEnv(k)
						if claudeMagpieModel(v) {
							v = ""
						}
						kept[at.key("claude.env."+k)] = v
					}
					stash(kept)
				}
			}
			// tiers that followed the old model follow the new one; the
			// ones given a model of their own keep it, the one the new
			// main model is too, so it stays when the main model moves
			// on again (#1050: a sonnet tier on Sonnet went to Opus with
			// the main model's next move). The new main model itself is
			// one too where the tier would follow another or none: a fable
			// tier given GPT-6.1 Sol, the main model moved onto it, read as
			// following and was lost on the next move (#2257), as was a
			// haiku tier given Opus (it follows Opus on its Haiku).
			same := func(t, m string) bool {
				m = strings.TrimSuffix(m, "[1m]")
				return m == strings.TrimSuffix(v, "[1m]") || m == strings.TrimSuffix(follow(t, v), "[1m]")
			}
			if !routed() {
				forget(ownKey("subagent"))
			} else if m, _ := subagentAt(); m != "" && same("subagent", m) {
				stash(map[string]string{ownKey("subagent"): "1"})
			}
			tiers := map[string]string{}
			for _, t := range claudeTiers {
				tiers[t] = follow(t, v)
				if !routed() {
					forget(ownKey(t))
				}
				if w := env(tierEnv(t)); routed() && w != "" {
					// at an effort of its own, it keeps that on the new model
					// one not magpie's on a tier that follows none (fable on a
					// Claude model) is the user's own, left as written
					if m, e := tierAt(w); !follows(t, m) && (isMagpie(m) || follow(t, v) == "") {
						tiers[t] = w
						if same(t, m) {
							stash(map[string]string{ownKey(t): "1"})
						}
					} else if e != "" {
						tiers[t] = followAt(t, v, e)
					}
				}
			}
			return writeTiers(v, tiers)
		}
		// a word that is no model: an effort level the model doesn't take,
		// ultracode (magpie claude ultra), a typo. Another endpoint's
		// names are its own.
		if u := env("ANTHROPIC_BASE_URL"); u == "" || routed() {
			if err := claudeModelWord(v, get()); err != nil {
				return err
			}
		}
		return unroute(&v, "")
	}

	routeModels := func(main string, tiers map[string]string) builtinclaude.RouteModels {
		id := spell(main)
		return builtinclaude.RouteModels{
			Main:         id,
			Opus:         spell(tiers["opus"]),
			Sonnet:       spell(tiers["sonnet"]),
			Haiku:        spell(tiers["haiku"]),
			Fable:        spell(tiers["fable"]),
			LocalAliases: at.id == "" && !anthropicID(id) && desktopCodeOwn(at.home),
		}
	}
	// wroteWord says "model" is the word magpie wrote for its main model:
	// the one it stashed, or, written before the stash had one, the alias
	// of the main model it last wrote (wroteAlias)
	wroteWord := func() bool {
		cur := jsonGet(path, "model")()
		if w := stashShared()[mainWordKey]; w != "" {
			return cur == w
		}
		return wroteAlias()
	}

	// writeRoute routes Claude Code through the gateway with main as its
	// model and each tier on the model given.
	writeRoute := func(main string, tiers map[string]string, pickedSubagent *string) error {
		// a 1M model goes in marked [1m] however it was named, or Claude
		// Code takes it for 200K
		mark1M := claude1M()
		mark := func(v string) string { m, e := tierAt(v); return tierWith(mark1M(m), e) }
		main = mark1M(main)
		for t, v := range tiers {
			tiers[t] = mark(v)
		}
		// subagents given a model of their own keep it; the others run on
		// the session's, whatever /model picked, or on the tier they ask for.
		// An older magpie's effort on the main model goes out, kept unwritten.
		var sub string
		if pickedSubagent != nil {
			sub = *pickedSubagent
		} else {
			if e := subagentFollowing(); e != "" && stashShared()[subEffortKey] == "" {
				stash(map[string]string{subEffortKey: e})
			}
			sub = subagentOwn()
		}
		gw := gwAt(keepSignIn())
		tok := wiredKey()
		models := []string{main}
		for _, t := range claudeTiers {
			m, _ := tierAt(tiers[t])
			models = append(models, m)
		}
		outModels := models
		subagentModel := ""
		if sub != "" {
			m, _ := tierAt(sub)
			outModels = append(slices.Clip(models), m)
			subagentModel = spell(mark(sub))
		}
		saved := stashShared()
		routeEnv := claudeRouteEnvOptions(at, saved, tiers)
		routeEnv.ReplaceOriginalLabels = !routed() && !keyOurs()
		if routeEnv.ReplaceOriginalLabels {
			routeEnv.AdoptClassifier = func(current string) (string, bool) {
				if current == "" || current == saved[at.key(claudeAutoModeKey)] || isMagpie(claudeReadOwn(current)) {
					return "", false
				}
				return current, true
			}
		}
		claims, err := claudeRouteClaims(saved[routeClaimsKey])
		if err != nil {
			return err
		}
		routedModels := routeModels(main, tiers)
		result, err := applyClaudeRouteSettings(path, builtinclaude.RouteSettingsOptions{
			GatewayURL: gw, GatewayToken: tok,
			Models:         routedModels,
			Subagent:       subagentModel,
			OutputTokens:   claudeOutput(outModels...),
			PreviousOutput: saved[outputKey],
			Previous:       claims,
			Env:            routeEnv,
			ModelSettings:  modelSettings(main, tiers, desktopOn(), claudeRouteWindows, models...),
		})
		if err != nil {
			return err
		}
		owned, _ := json.Marshal(result.Claims)
		updates := claudeRouteEnvUpdates(at, saved, result.Env)
		updates[mainKey], updates[wroteAt], updates[outputKey], updates[routeClaimsKey] = main, gw, result.Output, string(owned)
		updates[mainWordKey] = routedModels.MainWord()
		maps.Copy(updates, claudeModelSettingsUpdates(at, result.ModelSettings))
		stash(updates)
		onboard()
		return writeRouteFlags(models...)
	}
	writeTiers = func(main string, tiers map[string]string) error {
		return writeRoute(main, tiers, nil)
	}

	fields := []Field{{
		Key: "model", Label: "model",
		Get: get,
		Set: set,
		Options: func(cur map[string]string) []Option {
			name, direct := "Claude Code", "Anthropic"
			if u := env("ANTHROPIC_BASE_URL"); u != "" && !routed() {
				name += " · " + hostOf(u)
				direct = hostOf(u)
			}
			// an alias names the model the user's own env gives its tier,
			// as Claude Code reads it; magpie's, while routed, isn't theirs
			tier := func(t string) string {
				if routed() {
					return ""
				}
				return env(tierEnv(t))
			}
			own := claudeOwn(cur["model"], tier, provider.ClaudeCodeModels())
			for i := range own {
				own[i].Direct = direct
			}
			// magpie's Claude Code account is the one Claude Code asks on
			// its own while that is Anthropic: the same models a second
			// time, folded in the picker (#496). Only this machine's: a
			// distro's Claude Code has a sign-in of its own, which magpie
			// doesn't read
			fold, key := name == "Claude Code" && at.id == "", "\x00claude-via"
			if fold {
				key += "-folded"
			}
			return joinedVia(group(name, own), claudeViaShared(fold), [2]string{key, at.id})
		},
	}, {
		// the effort Claude Code starts with, as its /effort saves it: under
		// modelSettings for the model (Opus 5.5 and later read only that),
		// and at the top for the models before them and other vendors'. max
		// lasts a session there, so it is CLAUDE_CODE_EFFORT_LEVEL in its
		// env, which every session starts with and asks for. Shown as the
		// level the model runs at: Opus 4.5 set to max runs at high.
		Key: "effort", Label: "effort",
		Get: func() string {
			m := get()
			levels := claudeEffortsFor(m)
			if e := env(claudeEffortEnv); e != "" {
				return claudeClamp(e, levels)
			}
			if n := claudeName(m); n != "" {
				if e, _ := edit.GetJSON(path, "modelSettings."+n+".effortLevel"); e != "" {
					return claudeClamp(e, levels)
				}
			}
			if claudeReadsTop(m) {
				return claudeClamp(jsonGet(path, "effortLevel")(), levels)
			}
			return ""
		},
		Set: func(v string) error {
			m := get()
			if v != "" && !contains(claudeEfforts, v) {
				if v == "ultra" || v == "ultracode" {
					return fmt.Errorf("ultracode is a switch of Claude Code's beside its effort: magpie claude ultracode on")
				}
				return fmt.Errorf("Claude Code keeps an effort of %s, not %q", strings.Join(claudeEfforts, ", "), v)
			}
			if err := claudeTakes(m, v); err != nil {
				return err
			}
			if err := setClaudeEffort(path, m, v); err != nil {
				return err
			}
			stale = "effort"
			if v == "max" {
				stale = ""
			}
			return nil
		},
		Options: func(cur map[string]string) []Option {
			return static(claudeEffortsFor(cur["model"])...)
		},
	}, {
		// ultracode (2.1.284 on): Claude plans a workflow for each
		// substantive task, at whatever effort. Only a model that takes
		// xhigh has it.
		Key: "ultracode", Label: "ultracode", Quiet: true, Switch: true,
		// shown off for a model without it, which Claude Code runs so
		Get: func() string {
			if v, _ := edit.GetJSON(path, "ultracode"); v == "true" && contains(claudeEffortsFor(get()), "xhigh") {
				return "on"
			}
			return ""
		},
		Set: func(v string) error {
			switch v {
			case "", "off":
				stale = "ultracode"
				return edit.DelJSON(path, "ultracode")
			case "on":
				if m := get(); !contains(claudeEffortsFor(m), "xhigh") {
					return fmt.Errorf("Claude Code has ultracode only on a model that takes xhigh effort, and %s doesn't", orDefault(m))
				}
				stale = "ultracode"
				return edit.SetJSON(path, edit.KV{Path: "ultracode", Value: true})
			}
			return fmt.Errorf("ultracode is on or off, not %q", v)
		},
		Options: func(cur map[string]string) []Option {
			if !contains(claudeEffortsFor(cur["model"]), "xhigh") {
				return nil
			}
			return []Option{{Value: "on", Note: "Claude plans a workflow for each substantive task"}}
		},
	}}
	for _, tier := range claudeTiers {
		fields = append(fields, Field{
			Key: tier, Label: tier, Quiet: true, Follows: "model",
			// empty while the tier follows the main model
			Get: func() string {
				if w, _ := tierAt(env(tierEnv(tier))); routed() && w != "" && (w != wroteMain() || own(tier)) {
					return w
				}
				return ""
			},
			Set: func(v string) error {
				if !routed() {
					if v == "" {
						return nil
					}
					return fmt.Errorf("pick a model through magpie for Claude Code first; %s can then have its own", tier)
				}
				if v != "" && !isMagpie(v) {
					return fmt.Errorf("%s: %q is not a model magpie serves", tier, v)
				}
				main, tiers := curTiers()
				// its effort, if it has one, goes with it to the new model
				_, e := tierAt(tiers[tier])
				// a model picked is the user's own, the main model or the
				// one the tier would follow too, so it stays when the main
				// model moves (#2654: a sonnet tier given the main model
				// read as "Same as main model" and went with its next
				// move); only "Same as main model" follows
				if v != "" {
					stash(map[string]string{ownKey(tier): "1"})
					tiers[tier] = tierWith(v, e)
				} else {
					forget(ownKey(tier))
					tiers[tier] = followAt(tier, main, e)
				}
				return writeTiers(main, tiers)
			},
			Options: func(map[string]string) []Option {
				if !routed() {
					return nil
				}
				return claudeViaMagpie(false)
			},
		})
	}
	// subagents: the model one runs on when it names none (general-purpose,
	// an agent of the user's without a model:). Unset, the session's, as
	// before. Explore and Plan say inherit, so Claude Code never reads the
	// variable for them; the gateway moves their turns onto it
	// (gateway.claudeSubagentPick, #7176).
	// setSubagent writes the subagents' model and effort. With no model,
	// the variable goes and the effort is kept unwritten (subagentSaved):
	// the main model at an effort would pin every subagent to it.
	setSubagent := func(model, effort string) error {
		main, tiers := curTiers()
		subagent := tierWith(model, effort)
		if err := writeRoute(main, tiers, &subagent); err != nil {
			return err
		}
		if model != "" {
			effort = ""
		}
		stash(map[string]string{subEffortKey: effort})
		return nil
	}
	fields = append(fields, Field{
		Key: "subagent", Label: "subagents", Quiet: true, Follows: "model",
		Get: func() string { m, _ := subagentAt(); return m },
		Set: func(v string) error {
			if !routed() {
				if v == "" {
					return nil
				}
				return fmt.Errorf("pick a model through magpie for Claude Code first; its subagents can then have one of their own")
			}
			if v != "" && !isMagpie(v) {
				return fmt.Errorf("subagents: %q is not a model magpie serves", v)
			}
			m, e := subagentAt()
			if m == "" {
				e = subagentSaved()
			}
			// a model picked is the user's own, the main model too
			// (#2654: given the main model, the subagents' was left out
			// and they followed the main model's next move); only "Same
			// as main model" follows
			if v != "" {
				stash(map[string]string{ownKey("subagent"): "1"})
			} else {
				forget(ownKey("subagent"))
			}
			return setSubagent(v, e)
		},
		Options: func(map[string]string) []Option {
			if !routed() {
				return nil
			}
			return claudeViaMagpie(false)
		},
	})

	// each tier's effort, and the subagents', fixed by magpie's gateway on
	// the model it is on (#536); empty, the session's effort as before
	effortField := func(key, label, who string, at func() (string, string), put func(model, effort string) error) Field {
		return Field{
			Key: key, Label: label, Quiet: true,
			Get: func() string {
				if !routed() {
					return ""
				}
				_, e := at()
				return e
			},
			Set: func(v string) error {
				v = strings.ToLower(strings.TrimSpace(v))
				if !routed() {
					if v == "" {
						return nil
					}
					return fmt.Errorf("pick a model through magpie for Claude Code first; %s can then have an effort of its own", who)
				}
				if v != "" && !contains(provider.MemberEfforts, v) {
					return fmt.Errorf("%s: an effort is one of %s, not %q", label, strings.Join(provider.MemberEfforts, ", "), v)
				}
				m, _ := at()
				return put(m, v)
			},
			Options: func(map[string]string) []Option {
				if !routed() {
					return nil
				}
				m, _ := at()
				return static(tierEfforts(cmp.Or(m, mainModel()))...)
			},
		}
	}
	for _, tier := range claudeTiers {
		at := func() (string, string) {
			m, e := tierAt(env(tierEnv(tier)))
			if m == wroteMain() {
				m = ""
			}
			return m, e
		}
		put := func(model, effort string) error {
			main, tiers := curTiers()
			if model != "" {
				tiers[tier] = tierWith(model, effort)
			} else {
				tiers[tier] = followAt(tier, main, effort)
			}
			return writeTiers(main, tiers)
		}
		fields = append(fields, effortField(tier+"_effort", tier+" effort", tier, at, put))
	}
	fields = append(fields, effortField("subagent_effort", "subagent effort", "its subagents", subagentAt, setSubagent))
	// auto mode: the model Claude Code's client-side auto mode classifier
	// runs on (claudeAutoModeEnv). Unset, Claude Code's own pick; it
	// follows no field, so it isn't Follows "model". The env is read as a
	// session goes, so a pick needs no restart.
	fields = append(fields, Field{
		Key: "auto_mode", Label: "auto mode", Quiet: true,
		Get: func() string {
			if !routed() {
				return ""
			}
			return env(claudeAutoModeEnv)
		},
		Set: func(v string) error {
			v = strings.TrimSpace(v)
			if !routed() {
				if v == "" {
					return nil
				}
				return fmt.Errorf("pick a model through magpie for Claude Code first; its auto mode can then have a model of its own")
			}
			if v != "" && !isMagpie(v) {
				return fmt.Errorf("auto mode: %q is not a model magpie serves", v)
			}
			if contains(claudeNoClassifier, claudeName(v)) {
				return fmt.Errorf("auto mode: Claude Code doesn't run its classifier on %s, and would take its own pick instead", v)
			}
			return applyClaudeAuxiliaryModel(at, path, builtinclaude.AutoModeClassifier, spell(v))
		},
		Options: func(map[string]string) []Option {
			if !routed() {
				return nil
			}
			return slices.DeleteFunc(claudeViaMagpie(false), func(o Option) bool {
				return contains(claudeNoClassifier, claudeName(o.Value))
			})
		},
	})
	// advisor: the model Claude Code's advisor runs on (settings.json's
	// advisorModel, as /advisor writes it), turned on for magpie's models
	// (claudeAdvisorEnv). Unset, no advisor. The gateway runs it for a
	// model whose upstream can't. Claude Code reads both as it starts.
	fields = append(fields, Field{
		Key: "advisor", Label: "advisor model", Quiet: true,
		Get: func() string {
			if !routed() {
				return ""
			}
			return claudeReadOwn(jsonGet(path, "advisorModel")())
		},
		Set: func(v string) error {
			v = strings.TrimSpace(v)
			if !routed() {
				if v == "" {
					return nil
				}
				return fmt.Errorf("pick a model through magpie for Claude Code first; its advisor can then have a model")
			}
			if v != "" && !isMagpie(strings.TrimSuffix(v, "[1m]")) {
				return fmt.Errorf("advisor: %q is not a model magpie serves", v)
			}
			return applyClaudeAuxiliaryModel(at, path, builtinclaude.Advisor, spell(v))
		},
		Options: func(map[string]string) []Option {
			if !routed() {
				return nil
			}
			return claudeViaMagpie(false)
		},
	})
	// permission mode: the mode a new session starts in, Claude Code's own
	// permissions.defaultMode (EricChenChannel on X). The user's setting,
	// not magpie's wiring (Own): written only when picked here, and
	// nothing magpie does takes it out or puts it back.
	fields = append(fields, claudePermissionField(path))
	// its sign-in while it runs through magpie: magpie's key, or its own
	// claude.ai sign-in kept (loginKey), where the gateway takes any key
	fields = append(fields, Field{
		Key: "login", Label: "sign-in", Quiet: true,
		Get: func() string {
			if routed() && keepSignIn() {
				return "claudeai"
			}
			return ""
		},
		Set: func(v string) error {
			if v != "" && v != "claudeai" {
				return fmt.Errorf("sign-in is claudeai or empty (magpie's key), not %q", v)
			}
			if !routed() {
				if v == "" {
					stash(map[string]string{loginKey: ""})
					return nil
				}
				return fmt.Errorf("pick a model through magpie for Claude Code first; it can then keep its claude.ai sign-in")
			}
			// one kept before stays so, taking effect where it can again
			if v != "" && !signInHere() && stashShared()[loginKey] != v {
				if keyPathAt(at.gw()) != "" {
					return fmt.Errorf("Claude Code reaches magpie through a proxy (%s), and a key is asked on this computer, so it sends magpie's key there in place of its claude.ai sign-in", gateway.HideLocalKey(env("ANTHROPIC_BASE_URL")))
				}
				return fmt.Errorf("Claude Code reaches magpie from another machine (%s), where magpie, shared, takes only its sharing key, so it can't keep its claude.ai sign-in there", at.gw())
			}
			claims, err := claudeRouteClaims(stashShared()[routeClaimsKey])
			if err != nil {
				return err
			}
			token := at.claudeKey()
			if v == "claudeai" && signInHere() {
				token = ""
			}
			gw := gwAt(token == "")
			claim, urlClaim, err := applyClaudeRouteLogin(path, token, gw)
			if err != nil {
				return err
			}
			kept := map[string]string{loginKey: v, wroteAt: gw}
			if claims != nil {
				claims["env.ANTHROPIC_AUTH_TOKEN"] = claim
				claims["env.ANTHROPIC_BASE_URL"] = urlClaim
				owned, _ := json.Marshal(claims)
				kept[routeClaimsKey] = string(owned)
			}
			stash(kept)
			return nil
		},
		Options: func(map[string]string) []Option {
			if !routed() || !signInHere() {
				return nil
			}
			return claudeSignIns()
		},
	})
	// magpie's status line, offered where the user has none (claude_statusline.go)
	statusField := claudeStatusField(at, path, func() { stale = "" })
	fields = append(fields, statusField)
	// a write asks a proxy in front of magpie first (claudeAsk): each
	// field's Set, Sync and Unwire. Follow writes only once routed, so a
	// first look there leaves it for the next one, as reads do.
	ask := func() { claudeAsk(at, path, env("ANTHROPIC_BASE_URL")) }
	for i := range fields {
		s := fields[i].Set
		fields[i].Set = func(v string) error { ask(); return s(v) }
	}

	var self *Agent
	self = &Agent{
		ID: "claude", Name: "Claude Code", Icon: "claudecode-color", Aliases: []string{"cc", "claude-code"},
		UA:  []string{"claude-cli", "claude-code"},
		Bin: "claude", Dir: filepath.Dir(path), Path: path, signIn: ".credentials.json",
		synced: claudeSynced, syncedKeys: claudeSyncedKeys,
		claudeSettings: &ClaudeSettings{path: path, distro: at.wsl, id: at.id},
		Fields:         fields,
		ModelAliases:   claudeAliases,
		Telemetry:      claudeTelemetry(at, path),
		// Claude Code as it was before magpie: its default puts it back as
		// installed, on Anthropic's endpoint, where this brings back the
		// endpoint, token and model the user had
		Unwire: func() error {
			ask()
			// magpie's status line goes with it; one of the user's own stays
			if err := statusField.Set(""); err != nil {
				return err
			}
			return unroute(nil, appliedOf(self.ID).Fields["effort"])
		},
		// the catalog's models, with their levels, as Claude Code is told
		// them, while magpie's are the ones it has
		Sync: func() error {
			ask()
			if !routed() {
				if rawEnv("ANTHROPIC_BASE_URL") == "" {
					if err := dropClaudeStrayModels(path); err != nil {
						return err
					}
				}
				return desktopOnly(desktopOn())
			}
			// connected before magpie marked the first run done
			onboard()
			// Migrate only a folder still using the plain gateway key.
			// A caller key or a sign-in chosen since wiring takes precedence.
			if k := wiredKey(); k != "" && k != at.gwKey() && rawEnv("ANTHROPIC_AUTH_TOKEN") == at.gwKey() {
				claims, err := claudeRouteClaims(stashShared()[routeClaimsKey])
				if err != nil {
					return err
				}
				var claim string
				err = extension.ApplyLinkedAgentPlan(k, func(token string, snapshot sdk.ActionSettings) (sdk.AgentPlan, error) {
					body := jsonc.ToJSON(edit.TrimBOM(snapshot.Files[0].Body))
					if gjson.GetBytes(body, "env.ANTHROPIC_AUTH_TOKEN").String() != at.gwKey() {
						return sdk.AgentPlan{}, nil
					}
					plan, fingerprint, err := builtinclaude.PlanRouteLogin(token, snapshot)
					claim = fingerprint
					return plan, err
				}, extension.LinkedActionFile{Name: "settings.json", Path: path})
				if err != nil {
					return err
				}
				if claims != nil && claim != "" {
					claims["env.ANTHROPIC_AUTH_TOKEN"] = claim
					owned, _ := json.Marshal(claims)
					stash(map[string]string{routeClaimsKey: string(owned)})
				}
			}
			// subagents an older magpie pinned to the main model at an
			// effort of theirs follow it again, the effort kept unwritten
			if subagentFollowing() != "" {
				return writeTiers(curTiers())
			}
			// a model of magpie's an older magpie wrote with a dotted Claude
			// version goes in as Claude Code is given it now (spell)
			raw := []string{jsonGet(path, "model")()}
			for _, k := range claudeModelEnv {
				raw = append(raw, rawEnv(k))
			}
			if slices.ContainsFunc(raw, func(v string) bool {
				m, _ := tierAt(claudeReadOwn(v))
				return v != "" && isMagpie(m) && spell(claudeReadOwn(v)) != v
			}) {
				return writeTiers(curTiers())
			}
			// the model as RouteModels.MainWord says it now, should Desktop's Code tab
			// have come or gone: an id of magpie's goes in as the alias of
			// its tier while Desktop asks for one, and the alias magpie
			// wrote goes back to the id when it doesn't, as every older
			// magpie's alias does (#8378). A model the user set is theirs.
			if m, ts := curTiers(); m != "" {
				word, cur := routeModels(m, ts).MainWord(), jsonGet(path, "model")()
				if cur != word && word != spell(m) {
					if r, _ := tierAt(claudeReadOwn(cur)); isMagpie(strings.TrimSuffix(r, "[1m]")) {
						return writeTiers(m, ts)
					}
				}
				if cur != word && word == spell(m) && wroteWord() {
					return writeTiers(m, ts)
				}
			}
			if err := repairClaudeRouteEnv(at, path); err != nil {
				return err
			}
			main := mainModel()
			models := []string{main}
			tiers := map[string]string{}
			for _, t := range claudeTiers {
				tiers[t] = env(tierEnv(t))
				models = append(models, tiers[t])
			}
			// the windows of the models as they are now, Claude Desktop's
			// among them (#1458)
			if err := applyClaudeModelSettings(at, path, modelSettings(main, tiers, desktopOn(), claudeRouteWindows, models...)); err != nil {
				return err
			}
			return writeRouteFlags(models...)
		},
		// a model picked in Claude Code's /model is its main model: the tiers
		// and subagents that followed the one before go with it, and an
		// older magpie's ANTHROPIC_MODEL, which held every session to that
		// one, comes out
		Follow: func() error {
			main := mainModel()
			bare := strings.TrimSuffix(main, "[1m]")
			if !routed() || !isMagpie(bare) {
				return nil
			}
			// a haiku tier an older magpie left on the main model, where it
			// now follows on that model's Haiku, moves too
			m, _ := tierAt(env(tierEnv("haiku")))
			light := follow("haiku", bare)
			stays := light == bare || strings.TrimSuffix(m, "[1m]") == light || !follows("haiku", m)
			// so does a fable tier it left on a Claude model, where it now
			// follows on none (follow), unless at an effort of its own
			fm, fe := tierAt(env(tierEnv("fable")))
			stays = stays && (follow("fable", bare) != "" || fm == "" || fe != "" || !follows("fable", fm))
			if !edit.HasJSON(path, "env.ANTHROPIC_MODEL") && main == stashShared()[mainKey] && stays {
				return nil
			}
			return set(bare)
		},
		Check: func() string {
			if !isMagpie(get()) {
				return ""
			}
			getEnv := func(k string) (string, bool) { return edit.GetJSON(path, "env."+k) }
			// an address that isn't the gateway's is asked whether it is
			// magpie behind a proxy (#1985) only while what Claude Code
			// sends is for magpie (claudeKeyed): with a key of the user's
			// own it is their endpoint, told as it is, never asked (#3480)
			keyed := claudeKeyed(at, path)
			if keyed {
				if off := wiringOff("Claude Code", path, getEnv, "ANTHROPIC_BASE_URL", claudeGW()); off != "" {
					return off
				}
			} else if u, _ := getEnv("ANTHROPIC_BASE_URL"); u != claudeGW() {
				return whatsOff("Claude Code", path, "ANTHROPIC_BASE_URL", u, claudeGW())
			}
			// a switch in settings.json, which connecting takes out
			if f, why := claudeCloudAt(at, path); why != "" && f == path {
				return why
			}
			// the key it sends: none where it keeps its claude.ai sign-in,
			// which a key there would take the place of; magpie's otherwise,
			// one gone sending that sign-in instead, if it has one
			tok, has := getEnv("ANTHROPIC_AUTH_TOKEN")
			where := "Claude Code's ANTHROPIC_AUTH_TOKEN (" + filepath.Base(path) + ")"
			switch {
			case keepSignIn() && tok != "":
				return where + " is set, so Claude Code sends magpie that key, not its claude.ai sign-in as magpie set it"
			case keepSignIn():
				return ""
			case tok == "" && signInHere():
				how := "is gone"
				if has {
					how = "is empty"
				}
				return where + " " + how + ", so Claude Code sends magpie its claude.ai sign-in, if it has one, not magpie's key — to keep it so, set its sign-in to claude.ai"
			}
			// the plain key an older magpie wrote a config folder's Claude
			// Code still reaches it; the next sync writes the folder's own
			want := at.claudeKey()
			if tok == at.gwKey() {
				want = tok
			}
			return wiringOff("Claude Code", path, getEnv, "ANTHROPIC_AUTH_TOKEN", want)
		},
		// an administrator's base URL, which wins over the one magpie
		// writes, or a provider switch in managed settings, .claude.json or
		// the shell: setting Claude Code again can't change either
		Outside: func() string {
			if !isMagpie(get()) {
				return ""
			}
			managed := claudeManagedAt(at)
			if u, _ := edit.GetJSON(managed, "env.ANTHROPIC_BASE_URL"); u != "" && !sameAddress(u, at.gw()) && !(claudeKeyed(at, path) && reachesMagpie(u, at.gw())) {
				return noticeClaudeManagedBase.say("file", at.native(managed), "url", u)
			}
			if f, why := claudeCloudAt(at, path); f != path {
				return why
			}
			return ""
		},
		// every prompt typed into Claude Code goes into history.jsonl, and
		// so does every one magpie's bridge gives it in magpie's own work
		// folder, which went through magpie (ifccod7391564 on X)
		LastUsed: func() time.Time {
			return lastJSONLTime(filepath.Join(filepath.Dir(path), "history.jsonl"), "timestamp", "display", inMagpieWork)
		},
		// a session takes a new CLAUDE_CODE_EFFORT_LEVEL on its next
		// request, but settings.json's effort and ultracode, and the env's
		// level taken away, only when started again. Windows can't be asked
		// what runs.
		Notice: func() string {
			if stale == "" || !claudeRunning() {
				return ""
			}
			if stale == "ultracode" {
				return noticeClaudeUltracode.String()
			}
			return noticeClaudeEffort.String()
		},
	}
	if at.spell == nil && (at.id == "" || strings.HasPrefix(at.id, "claude#")) {
		library := builtinclaude.Library(at.home, self.Dir, at.id == "" && at.getenv("CLAUDE_CONFIG_DIR") != "", at.id != "")
		self.coreLibrary = &library
	}
	return self
}

// claudeSignIns are the ways Claude Code signs in to magpie, its sign-in
// field's options: what its claude.ai sign-in gives it is off under a key
// (ANTHROPIC_AUTH_TOKEN), and Remote Control and ultrareview are off on any
// address but Anthropic's own (2.1.290).
func claudeSignIns() []Option {
	return []Option{
		{Value: "", Label: "magpie's key", Note: "Claude Code sends magpie its key and is signed out of claude.ai while it runs through magpie: claude.ai's plan limits in /usage, its connectors, voice and /teleport are off"},
		{Value: "claudeai", Label: "claude.ai", Note: "Claude Code keeps its claude.ai sign-in (/login), so those work; it sends that sign-in to magpie, which never passes it on. Remote Control and ultrareview stay off: Claude Code has them only on Anthropic's own address"},
	}
}

// claudeRunning says whether a Claude Code may be open; a var so tests can
// fake it.
var claudeRunning = func() bool { return runtime.GOOS == "windows" || Running(`(^|/)claude( |$)`) }

// claudeTakes says why Claude Code can't run model at effort v.
func claudeTakes(model, v string) error {
	levels := claudeEffortsFor(model)
	if v == "" || contains(levels, v) {
		return nil
	}
	if len(levels) == 0 {
		return fmt.Errorf("Claude Code sends %s no effort", model)
	}
	return fmt.Errorf("Claude Code runs %s at %s, not %s (it would send %s)", model, strings.Join(levels, ", "), v, claudeClamp(v, levels))
}

// claudeModelWord refuses a value given for Claude Code's model that is a
// bare word and not one of its aliases: `magpie claude ultra` wrote
// "model": "ultra" over the model.
func claudeModelWord(v, model string) error {
	w := strings.TrimSuffix(v, "[1m]")
	if contains(claudeAliases, w) || strings.ContainsAny(w, "-./:_0123456789") {
		return nil
	}
	switch {
	case w == "ultra" || w == "ultracode":
		return fmt.Errorf("ultracode is a switch of Claude Code's, not a model: magpie claude ultracode on")
	case contains(claudeEfforts, w):
		if err := claudeTakes(model, w); err != nil {
			return err
		}
	}
	return fmt.Errorf("%q is no model of Claude Code's: give a model id (claude-…), one of its aliases (%s) or a model magpie serves", v, strings.Join(claudeAliases, ", "))
}

// claudeOwn is Anthropic's models as Claude Code takes them, ms: the
// catalog's, and on this computer the ones Anthropic told Claude Code
// its account has beyond them (provider.ClaudeCodeModels: Claude Mythos
// 5.1); Claude Code's own short aliases are not something any API lists,
// and a compiled-in copy would just go stale. One the user's
// settings.json names (cur: "model": "sonnet") comes first, said as the
// model it stands for, so the row doesn't show a bare word; tier is the
// model the user's env gives a tier, "" for none.
func claudeOwn(cur string, tier func(string) string, ms []catalog.Model) []Option {
	var own []Option
	if o, ok := claudeAliasOption(cur, ms, tier); ok {
		own = append(own, o)
	}
	for _, m := range ms {
		if strings.HasPrefix(m.ID, "claude") {
			own = append(own, Option{Value: m.ID, Note: m.Name, Icon: "claude-color"})
		}
	}
	return claudeDated(own)
}

// claudeDated marks each dated Claude id that another option of its group
// names undated (models.dev lists claude-opus-4-5 and
// claude-opus-4-5-20251101, the one model) as that one's Alias. Two dated
// ids of one name are two models, and left as they are.
func claudeDated(opts []Option) []Option {
	const mark = "[1m]"
	bare := func(v string) string { return strings.TrimSuffix(v, mark) }
	type key struct{ group, value string }
	alias := map[key]int{}
	for i, o := range opts {
		if !dated.MatchString(bare(o.Value)) {
			alias[key{o.Group, bare(o.Value)}] = i
		}
	}
	twins := map[key][]int{}
	for i, o := range opts {
		v := bare(o.Value)
		if base := dated.ReplaceAllString(v, ""); base != v && claudeName(base) != "" {
			if _, ok := alias[key{o.Group, base}]; ok {
				twins[key{o.Group, base}] = append(twins[key{o.Group, base}], i)
			}
		}
	}
	for k, is := range twins {
		if len(is) == 1 {
			opts[is[0]].Alias = opts[alias[k]].Value
		}
	}
	return opts
}

// claudeAliasOption is the option for one of Claude Code's aliases, named
// as it resolves it: sonnet is the newest Sonnet (the catalog's newest
// claude-sonnet-…, or the model ANTHROPIC_DEFAULT_SONNET_MODEL gives), best
// the newest Opus, [1m] the same at 1M, opusplan Opus in plan mode and
// Sonnet otherwise. default is the one Claude Code picks by the account's
// plan, which magpie doesn't say. ok is false for a value that is no alias.
func claudeAliasOption(v string, ms []catalog.Model, tier func(string) string) (Option, bool) {
	const mark = "[1m]"
	w := strings.TrimSuffix(v, mark)
	if w == "" || !contains(claudeAliases, w) {
		return Option{}, false
	}
	// latest is the model a tier's alias stands for, and its name
	latest := func(family string) (string, string) {
		if tier != nil {
			if m := tier(family); m != "" {
				return m, m
			}
		}
		for _, m := range ms {
			if claudeName(m.ID) == m.ID && strings.HasPrefix(m.ID, "claude-"+family+"-") {
				return m.ID, m.Name
			}
		}
		return "", ""
	}
	o := Option{Value: v, Icon: "claude-color"}
	family := w
	switch w {
	case "default":
		return o, true
	case "best":
		family = "opus"
	case "opusplan":
		plan, planName := latest("opus")
		work, workName := latest("sonnet")
		if plan == "" || work == "" {
			return o, true
		}
		o.Label = v + " · " + plan + " / " + work
		o.Note = planName + " / " + workName
		return o, true
	}
	id, name := latest(family)
	if id == "" {
		return o, true
	}
	if !strings.HasPrefix(id, "claude") {
		o.Icon = modelIcon("", id)
	}
	if strings.HasSuffix(v, mark) && !strings.HasSuffix(id, mark) {
		id += mark
	}
	o.Label, o.Note = v+" · "+id, name
	return o, true
}

// claudeViaMagpie is what magpie serves Claude Code, a model with a window
// of 1M or more marked [1m]: Claude Code takes any other for 200K, and
// compacts long before a 1M model needs it. It drops the mark before asking.
// fold marks Same those on the account Claude Code is signed in to, for a
// picker that lists Claude Code's own models above them. Each caller has
// a copy of its own of the list built last (builtOptions): its model and
// tier fields asked it each poll, for the picker and again for Drift, a
// list built anew each time, 30 MB of forty polls with real accounts.
func claudeViaMagpie(fold bool) []Option {
	return slices.Clone(claudeViaShared(fold))
}

// claudeViaShared is claudeViaMagpie without the caller's own copy, the
// list kept, read only: for a caller appending it to a list of its own,
// which copies it anyway (Claude Code's model field, 5 MB of forty polls
// copied twice).
func claudeViaShared(fold bool) []Option {
	key := "\x00claude-via"
	if fold {
		key += "-folded"
	}
	return builtOptions.shared(key, func() []Option { return buildClaudeVia(fold) })
}

// buildClaudeVia is claudeViaMagpie built afresh.
func buildClaudeVia(fold bool) []Option {
	opts := viaMagpie("claude", "")
	big := make(map[string]bool, len(opts))
	for _, o := range opts {
		big[o.Ref] = o.Context >= 1_000_000
	}
	for i, o := range opts {
		if big[o.Ref] {
			opts[i].Value += "[1m]"
		}
		opts[i].Same = fold && o.own
	}
	return claudeDated(opts)
}

// claude1M marks [1m] a magpie model whose window is 1M or more, as
// magpie's list or models.dev gives it. Claude Code (2.1.284 and before)
// takes any Claude model not so marked for 200K, CLAUDE_CODE_MAX_CONTEXT_TOKENS
// or not, and compacts it, over and over, long before it runs out; a ref
// written in bare (typed, or picked while the window wasn't known) was left
// that way.
func claude1M() func(ref string) string { return claude1MFor("claude") }

// claude1MFor is claude1M for a Claude Code run by another agent, by the
// models magpie shows that one (T3 Code's, t3code.go).
func claude1MFor(agent string) func(ref string) string {
	const mark = "[1m]"
	window := map[string]int{}
	for _, m := range sharedModels(agent) {
		window[m.ID] = m.Context
	}
	return func(ref string) string {
		if ref == "" || strings.HasSuffix(ref, mark) {
			return ref
		}
		if cmp.Or(window[ref], catalog.ContextOf(ref)) >= 1_000_000 {
			return ref + mark
		}
		return ref
	}
}

// claudeModel says a model ref (magpie/v/claude-opus-5-5[1m], or Claude
// Code's own claude-opus-5-5) is one of Anthropic's Claude models, by
// whichever provider it comes and by whatever name it gives it: Amazon
// Bedrock's us.anthropic.claude-opus-… too, which Claude Code knows by the
// same "opus-…" it looks for, and which a group of was already taken for
// Claude's (provider.ClaudeGroup) while the model alone was held to the
// working window (划船不靠桨 on Discord).
func claudeModel(ref string) bool {
	return provider.ClaudeModel(strings.TrimSuffix(ref, "[1m]"))
}

// claudeTypedWindow is the window the user typed for ref, a Claude model
// or a group of them (provider.WindowTypedFor, this agent's Context window
// included), 0 when they typed none or ref is marked "[1m]", which Claude
// Code runs at 1M by the mark. Claude Code takes no window told for a
// Claude name (claudeContextEnv), so the typed one reaches it only as an
// auto-compact window (#7970).
func claudeTypedWindow(ref string) int {
	m, _ := tierAt(ref)
	if m == "" || strings.HasSuffix(m, "[1m]") || !claudeModel(m) && !provider.ClaudeGroup(m) || !provider.WindowTypedFor("claude", m) {
		return 0
	}
	for _, e := range sharedModels("claude") {
		if e.ID == m {
			return e.Context
		}
	}
	return 0
}

// claudeLongMain says main is a model of magpie's Claude Code takes for 1M
// by its "[1m]", not one of Claude's own, which Anthropic runs to its own.
func claudeLongMain(main string) bool {
	m, _ := tierAt(main)
	bare := strings.TrimSuffix(m, "[1m]")
	return bare != m && !claudeModel(bare) && !provider.ClaudeGroup(bare)
}

// claudeWindow is the context window to tell Claude Code for the models it
// runs on, 0 when magpie doesn't know it. One value serves every model not
// marked [1m]: the main model's, or when that one is marked, the smallest of
// the tiers' that aren't, so none of them outgrows its own.
func claudeWindow(main string, tiers map[string]string) int {
	const mark = "[1m]"
	window := map[string]int{}
	for _, m := range sharedModels("claude") {
		window[m.ID] = m.Context
	}
	if !strings.HasSuffix(main, mark) {
		return window[main]
	}
	w := 0
	for _, t := range claudeTiers {
		if v, _ := tierAt(tiers[t]); !strings.HasSuffix(v, mark) {
			if c := window[v]; c > 0 && (w == 0 || c < w) {
				w = c
			}
		}
	}
	return w
}

// claudeDesktopWindow is the least window of the models Claude Desktop's
// Code tab runs Claude Code on that it takes claudeContextEnv for, 0 when
// it knows none. Desktop hands Claude Code the id it lists a model by
// (gateway.DesktopID) and nothing of its window: it reads the gateway's
// max_input_tokens only to offer a 1M entry (2.31226.1), and Claude Code
// takes no window from a gateway's /v1/models (its model catalog is
// Anthropic's alone, and even there one past 200K counts as 200K for a
// model it doesn't know). So a mythos-magpie id of a 272K model ran as
// 200K, and with the auto-compact window shown in its place, a 1M one as
// that (#1458). Left out are a model listed by its "[1m]" id, which is 1M
// whatever this says, and one named as a Claude model Claude Code knows,
// which has its own; Claude Code takes one value for all the rest, so it
// is the least, which none of them outgrows. A model whose window is under
// claudeCompactMin, the least Claude Code takes for one, is left out too:
// no Claude Code turn fits in it, and a 4K OCR or translation model a
// relay lists held Claude Code to 4000 on every model it doesn't know by
// name (Discord, 12-03).
func claudeDesktopWindow() int { return claudeDesktopLeastFrom(claudeCompactMin) }

// claudeDesktopLeast is the least window claudeDesktopWindow took before
// it left out the ones too small for Claude Code: what an older magpie
// wrote, which reclaim knows it by.
func claudeDesktopLeast() int { return claudeDesktopLeastFrom(1) }

func claudeDesktopLeastFrom(floor int) int {
	shown, _ := provider.CatalogFor("claude-desktop")
	w := 0
	for _, e := range shown {
		if e.Context < floor || gateway.DesktopListed1M(e) || claudeName(gateway.DesktopID(e)) != "" {
			continue
		}
		if w == 0 || e.Context < w {
			w = e.Context
		}
	}
	return w
}

// claudeOutput is the reply length to tell Claude Code for the models it
// runs on (main first), 0 to leave it to Claude Code: when the main model is
// a Claude one, which Claude Code knows; when a model it runs on that isn't
// has no known limit, as one value serves them all; and when the least of
// theirs is no more than what Claude Code asks for anyway.
func claudeOutput(models ...string) int {
	if len(models) == 0 || claudeModel(models[0]) {
		return 0
	}
	output := map[string]int{}
	for _, m := range sharedModels("claude") {
		output[m.ID] = m.Output
	}
	n := 0
	for _, ref := range models {
		if ref == "" || claudeModel(ref) {
			continue
		}
		ref = strings.TrimSuffix(ref, "[1m]")
		o := cmp.Or(output[ref], catalog.OutputOf(ref))
		if o <= 0 {
			return 0
		}
		if n == 0 || o < n {
			n = o
		}
	}
	if n <= claudeUnknownOutput {
		return 0
	}
	return n
}

// anthropicID says Anthropic's API knows the model by the id as it is: a
// bare claude-… (provider.ClaudeBare), not a provider's "a/claude-…".
func anthropicID(id string) bool {
	id = strings.TrimSuffix(id, "[1m]")
	return strings.HasPrefix(id, "claude-") && !strings.Contains(id, "/")
}

// claudeManaged is where an administrator's Claude Code settings live; a var
// so tests can point it elsewhere.
var claudeManaged = func() string {
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/ClaudeCode/managed-settings.json"
	case "windows":
		return `C:\ProgramData\ClaudeCode\managed-settings.json`
	}
	return "/etc/claude-code/managed-settings.json"
}

// StandIn is the model Claude Code is set to use in place of one it named
// that magpie doesn't serve: claude-haiku-4-5-… for a title or a small
// task goes to its haiku tier's model, and a name of no tier to its main
// model. For Codex, the model it is set to (codexStandIn), in a WSL
// distro the distro's config names (wslCodexStandIn). "" when the
// agent isn't routed through magpie or is neither. For gateway.StandIn.
func StandIn(agent, model string) string {
	if agent != "claude" && agent != "codex" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if agent == "codex" {
		if m := codexStandIn(filepath.Join(here(home).codexHome(), "config.toml")); m != "" || runtime.GOOS != "windows" {
			return m
		}
		// a Codex in a WSL distro is known by the same client
		return wslCodexStandIn()
	}
	if m := claudeStandIn(filepath.Join(here(home).claudeDir(), "settings.json"), model); m != "" {
		return m
	}
	// a claude-magpie session, its settings.json not on magpie, is on
	// the launch file's models (claude_launch.go)
	if m := claudeLaunchStandIn(model); m != "" || runtime.GOOS != "windows" {
		return m
	}
	// a Claude Code in WSL is known by the same User-Agent
	return wslClaudeStandIn(model)
}

// ClassifierStandIn is the model Claude Code's auto mode classifier goes
// to in place of the one it named, while the sonnet tier it named follows
// a main model that /model has moved since magpie last wrote the tiers.
// Claude Code 2.1.310 runs the classifier, with CLAUDE_CODE_AUTO_MODE_MODEL
// unset, on ANTHROPIC_DEFAULT_SONNET_MODEL ($Xe, BB in its bundle), not on
// the session's model. A pick in /model saves the main model alone, and
// the tiers following it move only when magpie next looks (Follow), so
// the first classifier request after a switch named the model before it
// (CyberCaius on Discord). "" leaves the model as asked. For
// gateway.ClassifierStandIn.
func ClassifierStandIn(agent, model string) string {
	if agent != "claude" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if m := claudeClassifierIn(here(home), model); m != "" || runtime.GOOS != "windows" {
		return m
	}
	return wslClaudeClassifier(model)
}

// claudeClassifierIn is ClassifierStandIn for the Claude Code at a place:
// the main model the sonnet tier follows, at the tier's effort, when the
// classifier named that tier as magpie last wrote it and the main model
// has moved on. A tier the user put on a model of its own, or an auto
// mode model set for the classifier, is left as it is.
func claudeClassifierIn(at place, model string) string {
	path := filepath.Join(at.claudeDir(), "settings.json")
	env := func(k string) string { v, _ := edit.GetJSON(path, "env."+k); return claudeReadOwn(v) }
	if u := env("ANTHROPIC_BASE_URL"); !sameAddress(u, at.gw()) && !claudeProxied(at, path, u) {
		return ""
	}
	if env(claudeAutoModeEnv) != "" {
		return ""
	}
	st := stashLoad()
	if st[at.key("claude.tier_own.sonnet")] != "" {
		return ""
	}
	bare := func(v string) string { m, _ := tierAt(v); return strings.TrimSuffix(m, "[1m]") }
	tier, effort := tierAt(env(tierEnv("sonnet")))
	if tier == "" || bare(claudeReadOwn(model)) != bare(tier) {
		return ""
	}
	was := bare(cmp.Or(st[at.key("claude.main")], env("ANTHROPIC_MODEL")))
	if was == "" || bare(tier) != bare(follow("sonnet", was)) {
		return "" // the tier is on a model of its own
	}
	main := claudeMain(path)
	if main == "" || bare(main) == was || !isMagpie(bare(main)) {
		return ""
	}
	return followAt("sonnet", bare(main), effort)
}

func claudeStandIn(path, model string) string { return claudeStandInAt(here(""), path, model) }

// claudeStandInAt is claudeStandIn for the Claude Code at a place, which
// reaches the gateway at its own address.
func claudeStandInAt(at place, path, model string) string {
	env := func(k string) string { v, _ := edit.GetJSON(path, "env."+k); return claudeReadOwn(v) }
	if u := env("ANTHROPIC_BASE_URL"); !sameAddress(u, at.gw()) && !claudeProxied(at, path, u) {
		return ""
	}
	// the model Claude Code is set to itself, by that id, is its own pick
	// rather than a tier's
	bare := func(v string) string { m, _ := tierAt(v); return strings.TrimSuffix(m, "[1m]") }
	main := claudeMain(path)
	if main != "" && bare(main) == bare(model) {
		return main
	}
	// so is a model of /model's own list, by the id the list gives it,
	// that magpie still serves: settings.json's "model" says only the
	// last pick, and every Claude Code running beside it keeps the one
	// it picked (clt00_1 on X: with several terminals open, a pick in
	// one moved every other's turns onto it, their Claude ids sent to a
	// tier that had followed that pick)
	if claudePickerLists(path, model) && claudeServedAsAsked(model) {
		return model
	}
	// a tier set to the very model asked for, which magpie no longer
	// serves (its provider deleted), has nothing to stand in with: the
	// main model does, rather than the same id going on to a 404
	m := strings.ToLower(model)
	tier := func(k string) string {
		if v := env(k); v != "" && bare(v) != bare(model) {
			// nor does one on a provider deleted or turned off: the
			// tier is left as set, for when the provider is back (#9089)
			if ref := bare(v); strings.Contains(ref, "/") && !isMagpie(ref) {
				return ""
			}
			return v
		}
		return ""
	}
	for _, t := range claudeTiers {
		if strings.Contains(m, t) {
			if v := tier(tierEnv(t)); v != "" {
				return v
			}
			if t == "haiku" {
				if v := tier("ANTHROPIC_SMALL_FAST_MODEL"); v != "" {
					return v
				}
			}
			break
		}
	}
	return main
}

// claudeKey is the key magpie gives the Claude Code at a place: for a
// config folder's row (claude#<name>, claude_dirs.go) the one naming the
// row (agentKeyAt), so the gateway tells the folder apart and holds it to
// the account the row is set to in a provider's Accounts by agent
// (FremontDango on Discord: a Claude Code per folder, each on a Claude
// subscription account of its own, was set so in vain: every folder sent
// the plain key and was held as the claude row). The claude row, and
// claude-magpie's launch folder, keep the plain key (gwKey).
func (p place) claudeKey() string {
	if !strings.HasPrefix(p.id, "claude#") || p.id == ClaudeLaunchID {
		return p.gwKey()
	}
	return agentKeyAt(p.id, p.gw())
}

// claudeKeyed says what the Claude Code at a place (its settings at path)
// sends is for magpie: a key the gateway takes (keyHolds, as Check asks of
// it), or none where it keeps its claude.ai sign-in through magpie, which
// magpie set (claude.login) on a Claude Code it wired (wired_at, which
// Disconnect forgets) where the gateway takes any key, or with the local
// key in its address while one is asked here (signInHere, keyPathAt).
func claudeKeyed(at place, path string) bool {
	tok, _ := edit.GetJSON(path, "env.ANTHROPIC_AUTH_TOKEN")
	u, _ := edit.GetJSON(path, "env.ANTHROPIC_BASE_URL")
	return claudeKeyedToken(at, tok, u)
}

func claudeKeyedToken(at place, tok, u string) bool {
	if tok != "" {
		return keyHolds(tok, at.gwKey()) || keyHolds(tok, at.claudeKey())
	}
	st := stashLoad()
	if st[at.key("claude.login")] != "claudeai" || st[at.key("claude"+wiredAt)] == "" {
		return false
	}
	if at.gwKey() == gateway.Token {
		return true
	}
	kp := keyPathAt(at.gw())
	return kp != "" && strings.Contains(strings.TrimRight(u, "/")+"/", kp+"/")
}

// claudeProxied says u, the base URL the Claude Code at a place (its
// settings at path) has in place of the gateway's, is a proxy to it where
// magpie has answered (#1985, surelyMagpie). It is asked only where it can
// be another way to magpie (proxyBase), and only while Claude Code sends
// it what is for magpie (claudeKeyed): with a key of the user's own, u is
// their endpoint. zhangt2333 (#3480) never connected Claude Code, and the
// Agents page's reads of it sent GET / about every 30s to the endpoint in
// its settings.
func claudeProxied(at place, path, u string) bool {
	_, ok := claudeProxyBase(at, path, u)
	return ok && surelyMagpie(u, at.gw())
}

// claudeProxyBase is where claudeProxied asks whether magpie answers: u's
// proxyBase, while Claude Code sends it what is for magpie (claudeKeyed).
func claudeProxyBase(at place, path, u string) (string, bool) {
	base, ok := proxyBase(u, at.gw())
	if !ok || sameAddress(u, at.gw()) {
		return "", false
	}
	return base, claudeKeyed(at, path)
}

// claudeAsk is what each write to the Claude Code at a place does first:
// the proxy claudeProxied would ask about is asked now where magpie hasn't
// answered there yet (magpieAsked). Every write reads routed, and the first
// one in a magpie just started, the CLI's, read a proxy not asked yet as
// no: a pick wrote 127.0.0.1 over it, the sync a provider added runs
// turned the auto mode review back on, Disconnect left magpie in and
// forgot the endpoint the user had (#1985).
func claudeAsk(at place, path, u string) {
	if base, ok := claudeProxyBase(at, path, u); ok {
		magpieAsked(base)
	}
}

// claudeMain is the model a Claude Code routed through magpie runs on, as
// settings.json names it: its model, which /model saves, an alias there
// resolved through its tier. With none, the ANTHROPIC_MODEL an older
// magpie wrote, else the sonnet tier's, as Claude Code on an API key
// starts with.
func claudeMain(path string) string {
	env := func(k string) string { v, _ := edit.GetJSON(path, "env."+k); return v }
	m, _ := edit.GetJSON(path, "model")
	m, _ = builtinclaude.MainModelSetting(m, env)
	m, _ = tierAt(claudeReadOwn(m))
	return m
}

// claudeReadOwn is a model as settings.json says it, read as magpie serves
// it: a dashed spelling taken back (ClaudeRead), a Claude model by its bare
// id taken to Claude Code's own subscription (ClaudeBare). Only where
// Claude Code goes through magpie: on Anthropic's own endpoint a bare id is
// Anthropic's, not magpie's (claudeMagpieModel).
func claudeReadOwn(v string) string { return provider.ClaudeRead(provider.ClaudeUnbare(v)) }

// what an open Claude Code session keeps (notice.go)
var (
	noticeClaudeEffort    = newNotice("an open Claude Code session keeps the effort it started with — restart it to use this.")
	noticeClaudeUltracode = newNotice("an open Claude Code session keeps the ultracode it started with — restart it to use this.")
)

// why a Claude Code wired to magpie goes elsewhere: a cloud (claudeCloud) or an administrator's base URL (Outside)
var (
	noticeClaudeCloudFile   = newNotice("{file} sets {var}, so Claude Code sends its requests to {cloud}, not to magpie: take it out there to go through magpie.")
	noticeClaudeManagedBase = newNotice("Claude Code's managed settings ({file}) set ANTHROPIC_BASE_URL to {url}, which wins over magpie's: take it out there to go through magpie.")
	noticeClaudeCloudShell  = newNotice("{var} is set in your shell's environment, so Claude Code started there sends its requests to {cloud}, not to magpie: take it out of your shell's profile to go through magpie.")
)

// claudePickerLists says whether model, as Claude Code asks for it, is a
// row of its /model list that names a model by id: one of modelPicker's
// options, magpie's or the user's, or the user's own custom row. A tier's
// word (a row of "sonnet") names no model of its own.
func claudePickerLists(path, model string) bool {
	id := strings.TrimSuffix(model, "[1m]")
	if id == "" || contains(claudeTiers, id) {
		return false
	}
	same := func(v string) bool { return strings.TrimSuffix(v, "[1m]") == id }
	if v, _ := edit.GetJSON(path, "env."+claudeCustomOptionEnv); v != "" && same(v) {
		return true
	}
	raw, has := edit.GetJSON(path, "modelPicker")
	if !has {
		return false
	}
	var p struct {
		Options []struct {
			Model string `json:"model"`
		} `json:"options"`
	}
	if json.Unmarshal([]byte(raw), &p) != nil {
		return false
	}
	for _, o := range p.Options {
		if same(o.Model) {
			return true
		}
	}
	return false
}

// claudeServedAsAsked says whether magpie serves model as Claude Code
// names it: a provider's model or a routing group, by its ref, its bare
// id (the Claude subscription's, a group's) or the dashed spelling
// Claude Code is given (provider.ClaudeSpelled).
func claudeServedAsAsked(model string) bool {
	m, _ := tierAt(claudeReadOwn(model))
	ref := strings.TrimSuffix(m, "[1m]")
	if ref == "" {
		return false
	}
	if isMagpie(ref) || provider.IsGroupRef(ref) {
		return true
	}
	if _, ok := provider.GroupFor(ref); ok {
		return true
	}
	return slices.ContainsFunc(provider.Served(), func(e provider.Entry) bool { return e.ID == ref || e.Model == ref })
}

// claudeCustomOptionEnv is the one row a user adds to Claude Code's /model
// themselves, beside its built-in lineup; replaceBuiltInOptions hides it
// with the lineup.
const claudeCustomOptionEnv = builtinclaude.CustomOptionEnv

// claudeNarrowed says whether Claude Code's list leaves out some of
// magpie's catalog: only the models picked for it, some taken out one by
// one, or a visibility of families (provider.CatalogFor's kept list).
func claudeNarrowed() bool {
	_, hidden := provider.CatalogFor("claude")
	return len(hidden) > 0
}

// inMagpieWork: a line of Claude Code's history.jsonl is a prompt magpie's
// bridge gave it, in magpie's own work folder (os.TempDir()'s claude-work
// or legacy magpie-claude-work, with -<uid> off Windows), whatever the path
// to it (/private/var/… on a Mac, C:/… or a WSL mount on Windows).
func inMagpieWork(m map[string]json.RawMessage) bool {
	var project string
	if json.Unmarshal(m["project"], &project) != nil {
		return false
	}
	base := strings.TrimRight(project, `/\`)
	base = base[strings.LastIndexAny(base, `/\`)+1:]
	return base == "claude-work" || strings.HasPrefix(base, "claude-work-") ||
		base == "magpie-claude-work" || strings.HasPrefix(base, "magpie-claude-work-")
}

// claudePermissionModes are the modes Claude Code's permissions.defaultMode
// takes (2.1.316), each with the name its own /permissions gives it.
var claudePermissionModes = []Option{
	{Value: "default", Label: "Default", Note: "asks before each edit and command"},
	{Value: "acceptEdits", Label: "Accept edits", Note: "edits files without asking"},
	{Value: "plan", Label: "Plan mode", Note: "reads and plans, changes nothing"},
	{Value: "auto", Label: "Auto", Note: "a classifier lets safe actions through"},
	{Value: "dontAsk", Label: "Don't ask", Note: "refuses what isn't allowed, never asks"},
	{Value: "bypassPermissions", Label: "Bypass permissions", Note: "runs everything without asking"},
}

// claudePermissionField is the permission mode Claude Code at path starts
// a new session in. Bypass permissions also records the consent Claude
// Code otherwise asks for (skipDangerousModePermissionPrompt), without
// which it ignores the mode at launch; empty takes the mode out, back to
// Claude Code's own default, and leaves a consent given before.
func claudePermissionField(path string) Field {
	return Field{
		Key: "permission_mode", Label: "permission mode", Quiet: true, Own: true,
		Get: jsonGet(path, "permissions.defaultMode"),
		Set: func(v string) error {
			v = strings.TrimSpace(v)
			if v == "" {
				return edit.DelJSON(path, "permissions.defaultMode")
			}
			if !slices.ContainsFunc(claudePermissionModes, func(o Option) bool { return o.Value == v }) {
				return fmt.Errorf("permission mode: Claude Code has no mode %q", v)
			}
			kv := []edit.KV{{Path: "permissions.defaultMode", Value: v}}
			if v == "bypassPermissions" {
				kv = append(kv, edit.KV{Path: "skipDangerousModePermissionPrompt", Value: true})
			}
			return edit.SetJSON(path, kv...)
		},
		Options: func(map[string]string) []Option { return slices.Clone(claudePermissionModes) },
	}
}
