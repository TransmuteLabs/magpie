package agent

// Qwen Code (`qwen`, QwenLM/qwen-code, a Gemini CLI fork) keeps its
// settings in ~/.qwen/settings.json ($QWEN_HOME when set). 0.x reads the
// models of the user's own from the modelProviders.<protocol> arrays,
// each {baseUrl, envKey, id, name}: id is the model asked for, name what
// its /model picker shows, and envKey names a variable in the same
// file's env object (or ~/.qwen/.env) with the key. The model sessions
// start on is settings.model {name, baseUrl}, baseUrl telling two entries
// of one id apart, and security.auth.selectedType "openai" skips the
// /auth prompt on start.
//
// 1.x (v1.0.0-preview.1 on) reads them from a top-level providers object
// instead, each member {baseUrl, apiKey, model, models}: apiKey is the
// key itself (packages/core/src/provider/custom/parser.ts takes a
// ${VAR} left in it for an unresolved reference and refuses the whole
// provider), models[] is the catalog, each {model, displayName,
// contextWindow}, and model is the provider's default, a bare id of the
// catalog's (one keyed magpie/<wire id> there is a model it doesn't have,
// which preview.2 lists as magpie/magpie/<wire id>). A model name is
// keyed <provider-id>/<model-id>, split at the first "/": model.name is
// magpie/<wire id> (0.x matched a bare entry id, so 1.x read magpie's
// bare wire id as provider <its first part>, which has no member, and
// /model showed none of magpie's: #6867). Its requests carry Bun's
// User-Agent and nothing of Qwen Code's, so the member's key is the one
// naming qwen (agentKeyAt), by which the gateway tells whose they are.
// security.auth.selectedType "openai" is still its provider-backed auth
// type. 1.x has no compact share setting (0.x's
// context.autoCompactThreshold), so magpie writes none there.
//
// Which form to write is the CLI's version: the qwen on PATH, else 1.x's
// native install (qwenCLIVersion), or a distro's own (wslKinds asks it).
// A 1.x one (qwenOneX) gets providers.magpie, a 0.x one
// modelProviders.openai as before. A version magpie cannot learn is taken
// for 1.x when the file has a providers object (0.x's schema has none,
// and providers.magpie is magpie's own wiring, which keeps a wired 1.x on
// 1.x when its CLI has left the PATH), else for 0.x, as fx takes an
// unknown version for an older fx. Sync rewires magpie's 0.x wiring in
// 1.x's shape once the CLI is 1.x.
//
// magpie appends one entry per catalog model — modelProviders.openai in
// 0.x, providers.magpie's models in 1.x — the wire id the gateway takes
// ("<provider>/<model>") and the name "magpie/<provider>/<model>", every
// one on the same env key of its own, which is how an entry of magpie's
// is told from the user's, and points settings.model and
// security.auth.selectedType at a pick. The key itself lives in the
// settings' env object (0.x); 1.x's member carries it straight, and is
// magpie's by its name and its key or the gateway's address. A
// shell-exported or ~/.qwen/.env variable of the same name would win
// over the env object's, which the qwen-specific name makes unlikely.
// The user's entries stay as they were and in front, so their own ids
// don't move, and the default, auth type and any key of theirs they had
// are stashed and put back when magpie steps out. A wiring of magpie's
// older self — 0.x's entries, key and model.baseUrl in a file a 1.x qwen
// now reads — goes whenever magpie next wires the file, either way.
//
// Each model also says what it takes (#8363), or Qwen Code takes one of
// magpie's for a model that sees no image and doesn't think. 1.x reads
// models[].capabilities (parseCapabilities in parser.ts; its built-in
// answers are for Alibaba's models alone): vision, and thinking {modes,
// supportsEffort, supportedEffortLevels}, written as Qwen Code's own
// preset installer writes them (qwen1xCapsOf). 0.x reads
// generationConfig.modalities {image, pdf, audio, video} and with none
// guesses from the model's name, text alone for a name it doesn't know
// (defaultModalities; qwenModalities). 0.x's generationConfig.reasoning is
// the effort the user chose (false, or {effort, budget_tokens}), not what
// the model can do, so magpie writes none. A value the user wrote by hand
// in one of these on a model of magpie's stays (qwenKept).

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/jsonc"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/extension"
	builtinqwen "github.com/yetone/magpie/internal/extension/builtin/qwen"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	qwenModels  = "modelProviders.openai"
	qwenModel   = builtinqwen.Model
	qwenModelAt = builtinqwen.ModelBase
	qwenAuth    = builtinqwen.Auth
	qwenEnv     = builtinqwen.Env
	// qwenCompactPct is the share of a model's window Qwen Code compacts
	// at, a fraction over 0 and at most 1 (0.21.9's computeThresholds:
	// the smaller of it times contextWindowSize and the window less what
	// a summary needs; 0.85 when unset). One setting for every model.
	qwenCompactPct = builtinqwen.CompactPct
	// qwenProviders is the top-level object Qwen Code 1.x reads its
	// custom providers from, where 0.x read modelProviders; magpie's own
	// is the member named magpieID.
	qwenProviders = "providers"
	// qwenEnvKey names the variable magpie's provider entries take their
	// key from: qwen-specific so a shell or ~/.qwen/.env value of the
	// name is unlikely to shadow the settings' (their priority over it is
	// why "MAGPIE_API_KEY" is not used), and set in the settings' env
	// object while magpie is wired in, which names one of magpie's
	// entries wherever it appears.
	qwenEnvKey = builtinqwen.EnvKey
)

// qwenCLIVersion is what this machine's qwen CLI says its version is, ""
// unknown: the one on PATH (npm's, or the native installer's link), else
// where 1.x's native installer puts it (qwen install: ~/.local/bin/qwen,
// on Windows ~/.qwen/bin/qwen/qwen.exe), which a GUI started without the
// shell's PATH may not see. A var so tests can set it.
var qwenCLIVersion = qwenInstalled

// qwenInstalled is qwenCLIVersion's lookup for a home.
func qwenInstalled(home string) string {
	native := filepath.Join(home, ".local", "bin", "qwen")
	if runtime.GOOS == "windows" {
		native = filepath.Join(home, ".qwen", "bin", "qwen", "qwen.exe")
	}
	// a qwen first on PATH that has no version is not the CLI; the next
	// one may be
	bins := append(slices.Collect(binsFrom(binAt("qwen"), "qwen")), native)
	for _, bin := range bins {
		if bin == "" || !isFile(bin) {
			continue
		}
		if v := installedVersion(bin); v != "" {
			return v
		}
	}
	return ""
}

// qwenOneX says whether the qwen whose settings snapshot is clean reads 1.x's
// settings (top-level providers, a model keyed provider/model): the CLI's
// version says so. A version magpie cannot learn is taken for 1.x when
// the file has a providers object, else for an older one; a distro's
// version is what its probe found (wslKinds asks qwen's).
func qwenOneX(v string, clean []byte) bool {
	if v != "" {
		// its first number says the line: 1.x's schema is the
		// prerelease's too (v1.0.0-preview), which Newer would take for
		// older than the release
		maj, _, _ := strings.Cut(v, ".")
		return maj == "1" || Newer(v, "1.0.0")
	}
	return gjson.GetBytes(clean, qwenProviders).IsObject()
}

// qwenKinds are the input kinds 0.x's generationConfig.modalities names
// (InputModalities in core/contentGenerator.ts), in its order.
var qwenKinds = []string{"image", "pdf", "audio", "video"}

// qwenModalities is generationConfig.modalities for m, each kind it takes
// as true: image when it sees (Images, Vision's stand-in included), and
// the pdf, audio and video its source listed, as openCodeInputs decides
// them. None is {} when its input is known, which 0.x reads as text
// alone, and nil, left out, when it isn't, so 0.x keeps its guess from
// the model's name.
func qwenModalities(m catalog.Model) json.RawMessage {
	in := orderedJSON{}
	for _, k := range qwenKinds {
		if k == "image" && m.Images || k != "image" && slices.Contains(m.InputModalities, k) {
			in = append(in, jsonPair{k, true})
		}
	}
	if len(in) == 0 && m.InputModalities == nil && m.ImageInput == nil {
		return nil
	}
	b, _ := json.Marshal(in)
	return b
}

// qwenEntriesAt are magpie's entries for a qwen reaching the gateway at
// v1.
func qwenEntriesAt(v1 string) []builtinqwen.Entry {
	var out []builtinqwen.Entry
	for _, m := range sharedModels("qwen") {
		// name is what /model shows, the id beside it when they differ:
		// the model's name as every agent's list calls it, by the Provider
		// in model names setting (magpie/<id> before, which none of the
		// setting's ways changed)
		e := builtinqwen.Entry{ID: m.ID, Name: m.Name, BaseURL: v1, EnvKey: builtinqwen.EnvKey}
		if in := qwenModalities(m); m.Context > 0 || in != nil {
			e.Generation = &builtinqwen.Generation{ContextWindowSize: max(m.Context, 0), Modalities: in}
		}
		out = append(out, e)
	}
	return out
}

// qwen1xModel is one providers.magpie.models member magpie writes, fields
// as Qwen Code 1.x orders its own.
type qwen1xModel struct {
	Model         string      `json:"model"`
	DisplayName   string      `json:"displayName,omitempty"`
	ContextWindow int         `json:"contextWindow,omitempty"`
	Capabilities  *qwen1xCaps `json:"capabilities,omitempty"`
}

// qwen1xCaps is a model's capabilities as 1.x reads them
// (parseCapabilities in parser.ts): vision, false when left out, and
// thinking, off when left out. Each is magpie's (qwen1xCapsOf) or the
// user's own as they wrote it (qwen1xKept).
type qwen1xCaps struct {
	Vision   json.RawMessage `json:"vision,omitempty"`
	Thinking json.RawMessage `json:"thinking,omitempty"`
}

// qwen1xThinking is capabilities.thinking as magpie writes it, the
// members Qwen Code's own preset installer writes for a model
// (buildModelEntry in presets/install.ts). 1.x takes a model for one that
// thinks when modes has a member (enabled or adaptive; an object without
// modes is refused), and offers the levels of supportedEffortLevels,
// which it takes only beside supportsEffort true; supportsEffort true
// with no list is every level, so the two are written together or not at
// all.
type qwen1xThinking struct {
	Modes                 []string `json:"modes"`
	SupportsEffort        bool     `json:"supportsEffort,omitempty"`
	SupportedEffortLevels []string `json:"supportedEffortLevels,omitempty"`
}

// qwen1xEffortOrder is the reasoning levels 1.x takes in
// supportedEffortLevels, weakest first
// (CUSTOM_PROVIDER_REASONING_EFFORT_LEVELS). Any other word there is an
// issue, and one issue makes 1.x leave the whole provider out.
var qwen1xEffortOrder = []string{"low", "medium", "high", "xhigh", "max"}

// qwen1xEfforts are the levels of in that 1.x names, in its order, read
// lower case: a vendor's light is low and extra_high is xhigh
// (catalog.EffortLevel), which the gateway fits back; none, minimal,
// ultra and words it doesn't name are left out.
func qwen1xEfforts(in []string) []string {
	var out []string
	for _, l := range qwen1xEffortOrder {
		if slices.ContainsFunc(in, func(e string) bool { return catalog.EffortLevel(strings.ToLower(strings.TrimSpace(e))) == l }) {
			out = append(out, l)
		}
	}
	return out
}

// qwen1xCapsOf is the capabilities to write for m, nil for none: vision
// when it takes images (Images, Vision's stand-in included), and thinking
// when it thinks, with the levels 1.x names. A model that thinks with a
// switch alone, or at levels 1.x has no name for, is one that thinks with
// no levels to offer.
func qwen1xCapsOf(m catalog.Model) *qwen1xCaps {
	var c qwen1xCaps
	if m.Images {
		c.Vision = json.RawMessage("true")
	}
	if levels := qwen1xEfforts(m.Efforts); m.Reasoning || len(levels) > 0 {
		c.Thinking, _ = json.Marshal(qwen1xThinking{Modes: []string{"enabled"}, SupportsEffort: len(levels) > 0, SupportedEffortLevels: levels})
	}
	if c.Vision == nil && c.Thinking == nil {
		return nil
	}
	return &c
}

// qwen1xProvider is the providers.magpie member magpie writes: baseUrl
// the gateway, apiKey the key naming qwen (agentKeyAt) written straight —
// 1.x's parser takes a ${VAR} for an unresolved reference and refuses the
// whole provider over it, and its requests carry Bun's User-Agent and
// nothing of Qwen Code's, so the key is what tells the gateway whose they
// are — model the provider's default, the pick's bare wire id (1.x keys
// it under the provider itself; one of the catalog's, or it adds a model
// of its own beside them), and models the catalog.
type qwen1xProvider struct {
	BaseURL string        `json:"baseUrl"`
	APIKey  string        `json:"apiKey"`
	Model   string        `json:"model,omitempty"`
	Models  []qwen1xModel `json:"models"`
}

// qwen1xEntriesAt is magpie's providers.magpie for a qwen reaching the
// gateway at v1 with the key at key, 1.x's shape of qwenEntriesAt; pick
// is the wired model's wire id, "" for none: the catalog's first. Only
// model.name is keyed magpie/<wire id>; the member's model is the bare
// id, which 1.0.0-preview.2 looks up in models[] (a keyed one there is a
// model it doesn't have, listed as magpie/magpie/<wire id>). A model id
// twice makes 1.x refuse the whole provider, so each is written once.
func qwen1xEntriesAt(v1, key, pick string) qwen1xProvider {
	var ms []qwen1xModel
	seen := map[string]bool{}
	for _, m := range sharedModels("qwen") {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		// displayName is what /model shows, as 0.x's name was
		e := qwen1xModel{Model: m.ID, DisplayName: m.Name, Capabilities: qwen1xCapsOf(m)}
		if m.Context > 0 {
			e.ContextWindow = m.Context
		}
		ms = append(ms, e)
	}
	model := pick
	if model == "" && len(ms) > 0 {
		model = ms[0].Model
	}
	return qwen1xProvider{BaseURL: v1, APIKey: key, Model: model, Models: ms}
}

// qwenWantedKey is where the stash keeps what magpie has written into
// each model's capability fields in the settings.json at path, as JSON:
// {model: {field: [value, …]}}, each value as qwenSame spells it, newest
// last.
func qwenWantedKey(path string) string { return "qwen:" + path + ":wanted" }

// qwenKept tells the user's own capability values from magpie's in the
// settings.json at path (#8363), as openBotKept does for OpenBot's file.
// want is what magpie writes now and have what the file holds, each by
// model and by field of fields, as qwenSame spells a value ("" or no
// member: left out). A value in the file is the user's when it is none
// magpie has written there: magpie wrote none of these fields before, so
// with no record a value in the file is the user's too. Those are named
// in what it returns, for the caller to write in place of magpie's. The
// user's word in magpie on the same thing (the model's Images or
// reasoning levels in the editor) is written over theirs, as outputsKept
// does. It records what magpie wrote.
func qwenKept(previous string, record func(string), fields []string, want, have map[string]map[string]string) map[string]map[string]bool {
	rec := map[string]map[string][]string{}
	if previous != "" && json.Unmarshal([]byte(previous), &rec) != nil {
		rec = map[string]map[string][]string{}
	}
	next := map[string]map[string][]string{}
	own := map[string]map[string]bool{}
	var s *settings.Settings
	for id, w := range want {
		for _, f := range fields {
			was := rec[id][f]
			kept := false
			if file, has := have[id][f]; has && file != w[f] && !slices.Contains(was, file) {
				if s == nil {
					l := settings.Load()
					s = &l
				}
				if kept = !qwenSetIn(*s, f, id); kept {
					if own[id] == nil {
						own[id] = map[string]bool{}
					}
					own[id][f] = true
				}
			}
			if !kept && w[f] != "" && !slices.Contains(was, w[f]) {
				was = append(slices.Clone(was), w[f])
				if len(was) > outputsRemembered {
					was = was[len(was)-outputsRemembered:]
				}
			}
			if len(was) > 0 {
				if next[id] == nil {
					next[id] = map[string][]string{}
				}
				next[id][f] = was
			}
		}
	}
	if !maps.EqualFunc(rec, next, func(a, b map[string][]string) bool { return maps.EqualFunc(a, b, slices.Equal) }) {
		b, _ := json.Marshal(next)
		if len(next) == 0 {
			b = nil
		}
		record(string(b))
	}
	return own
}

// qwenSame is raw, a JSON value, spelled one way: no spaces, and every
// object's members in key order, so a value Qwen Code or an editor wrote
// back with its members in another order is still the value magpie
// wrote. "" for none, and raw itself when it isn't JSON.
func qwenSame(raw string) string {
	var v any
	if raw == "" || json.Unmarshal([]byte(raw), &v) != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return string(b)
}

// qwenSetIn says the user set, in magpie, what field f of the model Qwen
// Code lists as id says: whether it takes images, or its reasoning
// levels.
func qwenSetIn(s settings.Settings, f, id string) bool {
	if f == "thinking" {
		_, ok := s.ModelEfforts[id]
		return ok || s.ModelReasonless[id]
	}
	_, ok := s.ModelImages[id]
	return ok
}

// qwen1xKept keeps, in ms (the models magpie writes into providers.magpie
// of the file at path), a capabilities.vision or capabilities.thinking
// the user wrote by hand on one of them, where have is magpie's models in
// the file now (qwenKept). thinking is kept whole: its members are valid
// together or not at all. A value of a type 1.x refuses (it takes a
// boolean and an object) is not kept.
func qwen1xKept(previous string, record func(string), ms []qwen1xModel, have gjson.Result) {
	want, file, raw := map[string]map[string]string{}, map[string]map[string]string{}, map[string]gjson.Result{}
	for _, m := range ms {
		w := map[string]string{}
		if c := m.Capabilities; c != nil {
			w["vision"], w["thinking"] = qwenSame(string(c.Vision)), qwenSame(string(c.Thinking))
		}
		want[m.Model] = w
	}
	for _, c := range have.Array() {
		id, f := c.Get("model").String(), map[string]string{}
		if v := c.Get("capabilities.vision"); v.IsBool() {
			f["vision"] = qwenSame(v.Raw)
		}
		if v := c.Get("capabilities.thinking"); v.IsObject() {
			f["thinking"] = qwenSame(v.Raw)
		}
		file[id], raw[id] = f, c.Get("capabilities")
	}
	own := qwenKept(previous, record, []string{"vision", "thinking"}, want, file)
	for i := range ms {
		o, was := own[ms[i].Model], raw[ms[i].Model]
		if len(o) == 0 {
			continue
		}
		if ms[i].Capabilities == nil {
			ms[i].Capabilities = &qwen1xCaps{}
		}
		if o["vision"] {
			ms[i].Capabilities.Vision = json.RawMessage(was.Get("vision").Raw)
		}
		if o["thinking"] {
			ms[i].Capabilities.Thinking = json.RawMessage(was.Get("thinking").Raw)
		}
	}
}

// qwenEntriesKept keeps, in es (the entries magpie writes into
// modelProviders.openai of the file at path), a generationConfig.modalities
// the user wrote by hand on one of them, where have is magpie's entries
// in the file now (qwenKept). One that is no object, which 0.x takes, is
// not kept.
func qwenEntriesKept(previous string, record func(string), es []builtinqwen.Entry, have []json.RawMessage) {
	want, file, raw := map[string]map[string]string{}, map[string]map[string]string{}, map[string]string{}
	for _, e := range es {
		w := map[string]string{}
		if e.Generation != nil {
			w["modalities"] = qwenSame(string(e.Generation.Modalities))
		}
		want[e.ID] = w
	}
	for _, h := range have {
		c := gjson.ParseBytes(h)
		id, f := c.Get("id").String(), map[string]string{}
		if v := c.Get("generationConfig.modalities"); v.IsObject() {
			f["modalities"], raw[id] = qwenSame(v.Raw), v.Raw
		}
		file[id] = f
	}
	own := qwenKept(previous, record, []string{"modalities"}, want, file)
	for i := range es {
		if !own[es[i].ID]["modalities"] {
			continue
		}
		if es[i].Generation == nil {
			es[i].Generation = &builtinqwen.Generation{}
		}
		es[i].Generation.Modalities = json.RawMessage(raw[es[i].ID])
	}
}

// qwenCustoms reads modelProviders.openai of a settings.json.
func qwenCustoms(path string) []builtinqwen.Custom {
	raw, err := edit.Read(path)
	if err != nil || len(raw) == 0 {
		return nil
	}
	return builtinqwen.Customs(jsonc.ToJSON(edit.TrimBOM(raw)))
}

// qwen1xCustom is one top-level providers member as it is in the file:
// its raw JSON, and what of it the picker needs.
type qwen1xCustom struct {
	raw      json.RawMessage
	id, base string
	apiKey   string
	ours     bool
}

// qwen1xCustoms reads providers of a settings.json; key is the key magpie
// writes into its own member, base the gateway's address there.
func qwen1xCustoms(path, key, base string) []qwen1xCustom {
	raw, err := edit.Read(path)
	if err != nil || len(raw) == 0 {
		return nil
	}
	return qwen1xCustomsBytes(jsonc.ToJSON(edit.TrimBOM(raw)), key, base)
}

func qwen1xCustomsBytes(clean []byte, key, base string) []qwen1xCustom {
	var out []qwen1xCustom
	all := gjson.GetBytes(clean, qwenProviders)
	if !all.IsObject() {
		// no providers (or an array): none of magpie's and none of the
		// user's
		return nil
	}
	all.ForEach(func(id, v gjson.Result) bool {
		c := qwen1xCustom{
			raw:    json.RawMessage(v.Raw),
			id:     id.String(),
			base:   v.Get("baseUrl").String(),
			apiKey: v.Get("apiKey").String(),
		}
		// ours: the member named magpie that carries a key of the
		// gateway's or names its address, so one whose key has since
		// changed is still magpie's to rewrite (and Check's to report)
		c.ours = c.id == magpieID && (key != "" && keyHolds(c.apiKey, key) || base != "" && c.base == base)
		out = append(out, c)
		return true
	})
	return out
}

// qwen1xOurs is magpie's providers.magpie when the file has it, nil when
// it hasn't or it isn't magpie's.
func qwen1xOurs(path, key, base string) *qwen1xCustom {
	return qwen1xOursFrom(qwen1xCustoms(path, key, base))
}

func qwen1xOursFrom(cs []qwen1xCustom) *qwen1xCustom {
	for i := range cs {
		if cs[i].ours {
			return &cs[i]
		}
	}
	return nil
}

type qwenPlanOptions struct {
	builtinqwen.Options
	Version   string
	Key1x     string
	Catalog1x func(pick string) qwen1xProvider
	Keep0x    func([]builtinqwen.Entry, []json.RawMessage)
	Keep1x    func([]qwen1xModel, gjson.Result)
	IsMagpie  func(ref string) bool
}

func planQwenSettings(options qwenPlanOptions, snapshot sdk.ActionSettings) (sdk.AgentPlan, builtinqwen.Recovery, error) {
	if len(snapshot.Files) != 1 || snapshot.Files[0].Path != builtinqwen.SettingsFile {
		return sdk.AgentPlan{}, builtinqwen.Recovery{}, errors.New("Qwen Code plan needs settings.json")
	}
	file := snapshot.Files[0]
	raw := edit.TrimBOM(file.Body)
	clean := jsonc.ToJSON(raw)
	if len(bytes.TrimSpace(clean)) != 0 && (!json.Valid(clean) || !gjson.ParseBytes(clean).IsObject()) {
		return sdk.AgentPlan{}, builtinqwen.Recovery{}, edit.AtFile(file.Path, errors.New("invalid JSON/JSONC settings object"))
	}
	customs1x := qwen1xCustomsBytes(clean, options.Key1x, options.Gateway)
	ours1x := qwen1xOursFrom(customs1x)
	if qwenOneX(options.Version, clean) || (options.Sync && ours1x != nil) {
		return planQwen1x(options, file, raw, clean, customs1x, ours1x)
	}
	if options.Keep0x != nil {
		catalog := options.Catalog
		options.Catalog = func() []builtinqwen.Entry {
			var previous []json.RawMessage
			for _, entry := range builtinqwen.Customs(clean) {
				if entry.Owned {
					previous = append(previous, entry.Raw)
				}
			}
			entries := catalog()
			options.Keep0x(entries, previous)
			return entries
		}
	}
	return builtinqwen.Plan(options.Options, snapshot)
}

func planQwen1x(options qwenPlanOptions, file sdk.ActionSettingFile, raw, clean []byte, customs1x []qwen1xCustom, ours1x *qwen1xCustom) (sdk.AgentPlan, builtinqwen.Recovery, error) {
	customs0x := builtinqwen.Customs(clean)
	var kept0x []any
	var had0x bool
	for _, entry := range customs0x {
		if entry.Owned {
			had0x = true
			continue
		}
		kept0x = append(kept0x, entry.Raw)
	}
	if options.Sync && ours1x == nil && !had0x {
		return sdk.AgentPlan{}, builtinqwen.Recovery{}, nil
	}
	kept1x := map[string]json.RawMessage{}
	var had1x bool
	for _, entry := range customs1x {
		if entry.ours {
			had1x = true
			continue
		}
		if options.Sync && entry.id == magpieID {
			// A legacy entry can be ours while the 1.x migration target is the user's.
			return sdk.AgentPlan{}, builtinqwen.Recovery{}, nil
		}
		kept1x[entry.id] = entry.raw
	}
	recovery := builtinqwen.Recovery{Save: map[string]string{}}
	var set []edit.KV
	var remove []string
	var prune []string
	setValue := func(path string, value any) {
		set = append(set, edit.KV{Path: path, Value: value})
	}
	curName := gjson.GetBytes(clean, builtinqwen.Model).String()
	curBase := gjson.GetBytes(clean, builtinqwen.ModelBase).String()
	active0x := builtinqwen.Find(customs0x, curName, curBase)
	on0x := active0x != nil && active0x.Owned
	onMagpie := strings.HasPrefix(curName, magpieID+"/") || on0x

	if options.Through || options.Sync {
		pick := options.Choice
		if options.Sync {
			pick = ""
			if ours1x == nil {
				if on0x {
					pick = active0x.ID
				}
			} else if ref, ok := strings.CutPrefix(curName, magpieID+"/"); ok && options.IsMagpie(ref) {
				pick = ref
			}
		}
		if options.Previous[builtinqwen.AuthSeen] == "" {
			recovery.Save[builtinqwen.AuthSeen] = "1"
			if value := gjson.GetBytes(clean, builtinqwen.Auth); value.Exists() {
				recovery.Save[builtinqwen.Auth] = value.String()
			}
		}
		catalog := options.Catalog1x(pick)
		if options.Keep1x != nil {
			var previous gjson.Result
			if ours1x != nil {
				previous = gjson.GetBytes(ours1x.raw, "models")
			}
			options.Keep1x(catalog.Models, previous)
		}
		encoded, err := json.Marshal(catalog)
		if err != nil {
			return sdk.AgentPlan{}, builtinqwen.Recovery{}, err
		}
		kept1x[magpieID] = encoded
		setValue(qwenProviders, kept1x)
		setValue(builtinqwen.Auth, "openai")
		if options.Sync {
			if ours1x == nil && pick != "" {
				recovery.Forget = append(recovery.Forget, builtinqwen.ModelBase)
				setValue(builtinqwen.Model, magpieID+"/"+pick)
			}
		} else {
			if !onMagpie {
				if curName != "" {
					recovery.Save[builtinqwen.Model] = curName
				} else {
					recovery.Forget = append(recovery.Forget, builtinqwen.Model)
				}
				recovery.Forget = append(recovery.Forget, builtinqwen.ModelBase)
			}
			setValue(builtinqwen.Model, magpieID+"/"+options.Choice)
		}
	} else {
		target := options.Choice
		if onMagpie {
			if target == "" {
				target = options.Previous[builtinqwen.Model]
			}
			recovery.Forget = append(recovery.Forget, builtinqwen.Model, builtinqwen.ModelBase)
		}
		if target != "" {
			setValue(builtinqwen.Model, target)
		} else {
			remove = append(remove, builtinqwen.Model)
			prune = append(prune, "model")
		}
		if had1x {
			if len(kept1x) > 0 {
				setValue(qwenProviders, kept1x)
			} else {
				remove = append(remove, qwenProviders)
			}
		}
		if had1x || had0x || options.Previous[builtinqwen.AuthSeen] != "" {
			if gjson.GetBytes(clean, builtinqwen.Auth).String() == "openai" {
				if restored := options.Previous[builtinqwen.Auth]; restored != "" {
					setValue(builtinqwen.Auth, restored)
				} else {
					remove = append(remove, builtinqwen.Auth)
					prune = append(prune, "security.auth", "security")
				}
			}
			recovery.Forget = append(recovery.Forget, builtinqwen.Auth, builtinqwen.AuthSeen)
		}
	}

	if had0x {
		if len(kept0x) > 0 {
			setValue(qwenModels, kept0x)
		} else {
			remove = append(remove, qwenModels)
			prune = append(prune, "modelProviders")
		}
	}
	if envVal := gjson.GetBytes(clean, builtinqwen.Env); envVal.Exists() && envVal.String() == options.Key {
		if restored := options.Previous[builtinqwen.Env]; restored != "" {
			setValue(builtinqwen.Env, restored)
		} else {
			remove = append(remove, builtinqwen.Env)
			prune = append(prune, "env")
		}
		recovery.Forget = append(recovery.Forget, builtinqwen.Env)
	} else if options.Previous[builtinqwen.Env] != "" {
		recovery.Forget = append(recovery.Forget, builtinqwen.Env)
	}
	if gjson.GetBytes(clean, builtinqwen.ModelBase).Exists() {
		remove = append(remove, builtinqwen.ModelBase)
		prune = append(prune, "model")
	}
	compact := gjson.GetBytes(clean, builtinqwen.CompactPct)
	hasCompact := compact.Exists()
	curCompact := compact.String()
	prevCompact := options.Previous[builtinqwen.CompactPct]
	if prevCompact != "" {
		recovery.Forget = append(recovery.Forget, builtinqwen.CompactPct)
	}
	if hasCompact && curCompact != "" && curCompact == prevCompact {
		remove = append(remove, builtinqwen.CompactPct)
		prune = append(prune, "context")
	}

	if len(bytes.TrimSpace(raw)) == 0 && len(set) == 0 {
		return sdk.AgentPlan{}, recovery, nil
	}
	body, err := edit.PatchJSON(file.Body, set, remove)
	if err != nil {
		return sdk.AgentPlan{}, builtinqwen.Recovery{}, edit.AtFile(file.Path, err)
	}
	for _, parent := range prune {
		if value := gjson.GetBytes(jsonc.ToJSON(edit.TrimBOM(body)), parent); strings.TrimSpace(value.Raw) == "{}" {
			body, err = edit.PatchJSON(body, nil, []string{parent})
			if err != nil {
				return sdk.AgentPlan{}, builtinqwen.Recovery{}, edit.AtFile(file.Path, err)
			}
		}
	}
	plan := sdk.AgentPlan{}
	if !bytes.Equal(file.Body, body) {
		plan.Files = []sdk.FileChange{{Path: file.Path, BeforeHash: file.BeforeHash, Body: body}}
	}
	return plan, recovery, nil
}

// qwenModelOf reads settings.model: the model's id, and the baseUrl
// telling one of its two entries apart ("" when unset).
func qwenModelOf(path string) (name, base string) {
	name, _ = edit.GetJSON(path, builtinqwen.Model)
	base, _ = edit.GetJSON(path, builtinqwen.ModelBase)
	return name, base
}

func qwen(home string) *Agent { return qwenIn(here(home)) }

// qwenIn is Qwen Code at a place: this machine's home, or a WSL distro's
// (see wsl.go), whose entries name the gateway as the distro reaches it,
// with the key it takes from there.
func qwenIn(at place) *Agent {
	dir := at.join(".qwen")
	if d := at.getenv("QWEN_HOME"); d != "" {
		dir = d
	}
	path := filepath.Join(dir, "settings.json")
	key1x := func() string { return agentKeyAt("qwen", at.gw()) }
	ours1x := func() *qwen1xCustom { return qwen1xOurs(path, key1x(), at.v1()) }
	qwenVersion := func() string {
		if at.spell != nil {
			return at.version
		}
		return qwenCLIVersion(at.home)
	}
	stashPrefix := "qwen:" + path + ":"
	apply := func(options builtinqwen.Options) error {
		planOptions := qwenPlanOptions{
			Options:  options,
			Version:  qwenVersion(),
			Key1x:    key1x(),
			IsMagpie: isMagpie,
		}
		planOptions.Key, planOptions.Gateway = at.gwKey(), at.v1()
		planOptions.CompactPercent = settings.Load().CompactPercent("qwen")
		planOptions.Catalog = func() []builtinqwen.Entry { return qwenEntriesAt(planOptions.Gateway) }
		planOptions.Catalog1x = func(pick string) qwen1xProvider { return qwen1xEntriesAt(planOptions.Gateway, planOptions.Key1x, pick) }
		planOptions.Previous = map[string]string{}
		saved := stashShared()
		wanted := qwenWantedKey(path)
		var wrote *string
		record := func(next string) { wrote = &next }
		planOptions.Keep0x = func(entries []builtinqwen.Entry, previous []json.RawMessage) {
			qwenEntriesKept(saved[wanted], record, entries, previous)
		}
		planOptions.Keep1x = func(models []qwen1xModel, previous gjson.Result) {
			qwen1xKept(saved[wanted], record, models, previous)
		}
		for _, key := range []string{builtinqwen.Model, builtinqwen.ModelBase, builtinqwen.Env, builtinqwen.Auth, builtinqwen.AuthSeen, builtinqwen.CompactPct} {
			planOptions.Previous[key] = saved[stashPrefix+key]
		}
		var recovery builtinqwen.Recovery
		err := extension.ApplyLinkedAgentPlan(planOptions, func(options qwenPlanOptions, snapshot sdk.ActionSettings) (sdk.AgentPlan, error) {
			plan, changes, err := planQwenSettings(options, snapshot)
			recovery = changes
			return plan, err
		}, extension.LinkedActionFile{Name: builtinqwen.SettingsFile, Path: path})
		if err != nil {
			return err
		}
		if wrote != nil {
			stash(map[string]string{wanted: *wrote})
		}
		if len(recovery.Save) > 0 {
			values := make(map[string]string, len(recovery.Save))
			for key, value := range recovery.Save {
				values[stashPrefix+key] = value
			}
			stash(values)
		}
		if len(recovery.Forget) > 0 {
			values := make(map[string]string, len(recovery.Forget))
			for _, key := range recovery.Forget {
				if value := planOptions.Previous[key]; value != "" {
					values[stashPrefix+key] = value
				}
			}
			forgetValues(values)
		}
		return nil
	}

	// get spells an entry of magpie's as the catalog does
	get := func() string {
		name, base := qwenModelOf(path)
		if name == "" {
			return ""
		}
		if entry := builtinqwen.Find(qwenCustoms(path), name, base); entry != nil && entry.Owned {
			return magpieID + "/" + entry.ID
		}
		return name
	}

	agent := &Agent{
		ID: "qwen", Name: "Qwen Code", Icon: "qwen-color", Aliases: []string{"qwen-code", "qwen-cli"}, Spelled: prefixed,
		// qwen's requests carry QwenCode/<version> (packages/core/src/core/
		// openaiContentGenerator/provider/default.ts buildHeaders)
		UA:  []string{"qwencode"},
		Bin: "qwen", Dir: dir, Path: path,
		ListOnly:  true,
		Telemetry: usageStatsTelemetry(at, path, "qwen"),
		Sync: func() error {
			return apply(builtinqwen.Options{Sync: true})
		},
		Notice: func() string {
			if Running(`(^|/)qwen( |$)`) {
				return noticeQwen.String()
			}
			return ""
		},
		Check: func() string {
			// settings.model is magpie's by the entry it names, wherever
			// that entry points: another address is drift to report, not
			// a model of the user's
			name, _ := qwenModelOf(path)
			if name == "" {
				return ""
			}
			// a 1.x wiring: model.name keyed provider/model, magpie's
			// member among providers, carrying the key naming qwen
			if _, onMagpie := strings.CutPrefix(name, magpieID+"/"); onMagpie {
				if mp := ours1x(); mp != nil {
					if d := wiringOff("Qwen Code", path, func(k string) (string, bool) {
						if k == "apiKey" {
							return mp.apiKey, true
						}
						return mp.base, true
					}, "baseUrl", at.v1(), "apiKey", key1x()); d != "" {
						return d
					}
					if v, ok := edit.GetJSON(path, qwenAuth); !ok || v != "openai" {
						return "Qwen Code's security.auth.selectedType (settings.json) no longer is openai, so it asks /auth instead of using magpie"
					}
					return ""
				}
			}
			var c *builtinqwen.Custom
			cs := qwenCustoms(path)
			for i := range cs {
				if cs[i].Owned && cs[i].ID == name {
					c = &cs[i]
					break
				}
			}
			if c == nil {
				return ""
			}
			if v, _ := edit.GetJSON(path, builtinqwen.Env); !keyHolds(v, at.gwKey()) {
				return "Qwen Code's " + builtinqwen.Env + " (settings.json) no longer is magpie's key, so magpie's models have none"
			}
			if v, ok := edit.GetJSON(path, builtinqwen.Auth); !ok || v != "openai" {
				return "Qwen Code's security.auth.selectedType (settings.json) no longer is openai, so it asks /auth instead of using magpie"
			}
			return wiringOff("Qwen Code", path, func(k string) (string, bool) {
				g := gjson.GetBytes(c.Raw, k)
				return g.String(), g.Exists()
			}, "baseUrl", at.v1())
		},
		Fields: []Field{{
			Key: "model", Label: "model",
			Get: get,
			Set: func(v string) error {
				if ref, ok := strings.CutPrefix(v, magpieID+"/"); ok && isMagpie(ref) {
					return apply(builtinqwen.Options{Choice: ref, Through: true})
				}
				return apply(builtinqwen.Options{Choice: v})
			},
			Options: func(cur map[string]string) []Option {
				return withVia(qwenOwnOptions(path, key1x(), at.v1(), cur["model"]), "qwen", magpieID+"/")
			},
		}},
	}
	extensionFenceLocalAtomic(agent, []string{path})
	return agent
}

// qwenOwnOptions are the models of the user's own the settings file has:
// 1.x's providers (each member's models[].model, keyed provider/model as
// 1.x keys a model of its own) and 0.x's modelProviders.openai entries
// that aren't magpie's, and the current pick; key and base are what
// magpie writes into its own member, by which it is told from theirs.
func qwenOwnOptions(path, key, base, cur string) []Option {
	seen := map[string]bool{}
	var out []Option
	for _, c := range qwen1xCustoms(path, key, base) {
		if c.ours {
			continue
		}
		ms := gjson.GetBytes(c.raw, "models")
		if !ms.IsArray() {
			continue
		}
		ms.ForEach(func(_, m gjson.Result) bool {
			id := m.Get("model").String()
			if id == "" || seen[c.id+"/"+id] {
				return true
			}
			seen[c.id+"/"+id] = true
			label := m.Get("displayName").String()
			if label == "" || label == id {
				label = ""
			}
			out = append(out, Option{Value: c.id + "/" + id, Label: label, Icon: modelIcon("", id)})
			return true
		})
	}
	for _, c := range qwenCustoms(path) {
		if c.Owned || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		label := c.Name
		if label == "" || label == c.ID {
			label = ""
		}
		out = append(out, Option{Value: c.ID, Label: label, Icon: modelIcon("", c.ID)})
	}
	if cur != "" && !seen[cur] && !strings.HasPrefix(cur, magpieID+"/") {
		out = append([]Option{{Value: cur, Icon: modelIcon("", cur)}}, out...)
	}
	return group("Qwen Code", out)
}

// what qwen says after a change (notice.go)
var (
	noticeQwen = newNotice("Qwen Code reads a session's model at start-up — start a new session, or /model anew, to use this.")
)
