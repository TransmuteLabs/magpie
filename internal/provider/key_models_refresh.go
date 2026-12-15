package provider

// Each key's own models, again on every fetch (young02036 on Discord): a
// provider of several keys, each at a group of a relay's that serves some
// of its models, had each key's list read only when it was added
// (PrefillNewKeys). Fetch models merged every key's list into the
// provider's, marking each model with the keys that list it, but a key's
// own models stayed what its list had when it was added: a model its
// group took on later was never sent to it, one its group gave up still
// was.
//
// A fetch now carries what each key's list gained and lost since the
// fetch before into that key's models: a model its list has now and
// didn't before is ticked for it, one it had and has no more is taken
// out. An explicitly un-ticked model stays out when its list brings it
// back. A previously selected model can return when listed again.
//
// A key with no models of its own yet (All models: one added before its
// own list was asked for, the provider's first key, one whose list wasn't
// read in time when it was added) is given its own list, as a key added
// now is (PrefillNewKeys), when that list leaves out a model the
// provider's other keys list (young02036 on Discord: Fetch models ticks
// the models each key can serve). A key the user set back to every model
// (AccountModelsAll) stays so, and one whose list has every model the
// others list serves every model still, so the vendor's later additions
// reach it. A key with no marks now (one key on, one switched off, a
// list that failed with nothing kept) is unknown, and its models stay as
// they are.

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/yetone/magpie/internal/catalog"
)

// keyModelExclusions keeps explicit omissions, by vendor ID. An ID
// offered only by another key may still be new to this key's list.
func (p Provider) keyModelExclusions(listed map[string]bool, selected, offered, previous []string) []string {
	chosen := make(map[string]bool, len(selected))
	for _, id := range selected {
		chosen[p.OwnModelID(id)] = true
	}
	out := slices.DeleteFunc(slices.Clone(previous), func(id string) bool { return chosen[id] })
	for _, id := range offered {
		id = p.OwnModelID(id)
		if listed[id] && !chosen[id] && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// keyMarks are, by key fingerprint, the provider's own ids of the models
// its fetched list marks each key as seeing (catalog.Model.Keys).
func keyMarks(id string) map[string]map[string]bool {
	ms, _, _ := catalog.Live(id)
	ms = append(ms, catalog.LiveDrawers(id)...)
	ms = append(ms, catalog.LiveVideomakers(id)...)
	out := map[string]map[string]bool{}
	for _, m := range ms {
		for _, k := range m.Keys {
			if out[k] == nil {
				out[k] = map[string]bool{}
			}
			out[k][m.ID] = true
		}
	}
	return out
}

// refreshKeyModels carries what each of the provider's keys' lists
// gained and lost between before and now into the models it serves
// (AccountModels), gives a key with none of its own its list now when
// that is short of the others'. A user edit made during the fetch wins.
func refreshKeyModels(from Provider, before, now map[string]map[string]bool) {
	if len(now) == 0 {
		return
	}
	for range 2 {
		err := mergeKeyModelRefresh(from, before, now)
		if !errors.Is(err, errProvidersChanged) || !maps.EqualFunc(now, keyMarks(from.ID), maps.Equal) {
			return
		}
	}
}

func mergeKeyModelRefresh(from Provider, before, now map[string]map[string]bool) error {
	f, err := read()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(f.Providers, func(p Provider) bool { return p.ID == from.ID })
	if i < 0 {
		return nil
	}
	q := &f.Providers[i]
	if !hasEndpoint(*q) {
		return nil
	}
	current := []Provider{normalize(*q)}
	wakeKeysDue(current, offClock())
	p := current[0]
	if p.Preset != from.Preset || p.ModelsURL != from.ModelsURL || p.Chat != from.Chat ||
		p.Responses != from.Responses || p.Anthropic != from.Anthropic || p.Gemini != from.Gemini ||
		p.ListsOff() || !maps.Equal(p.Headers, from.Headers) {
		return nil
	}
	fetched := map[string]KeyAccount{}
	for _, key := range from.KeysOn() {
		fetched[key.Key] = key
	}
	// every model the keys' lists have between them
	every := map[string]bool{}
	for _, set := range now {
		for m := range set {
			every[m] = true
		}
	}
	changed := false
	for _, k := range p.KeysOn() {
		ref := keyID(k.Key)
		source, ok := fetched[k.Key]
		if !ok || source.Plan != k.Plan || source.Protocol != k.Protocol {
			continue
		}
		was, seen := p.AccountModels[ref], p.AccountModelsSeen[ref]
		excluded := p.KeyModelsExcluded[ref]
		o, w := before[ref], now[ref]
		if len(w) == 0 {
			continue
		}
		var list []string
		if was == nil {
			// a key on every model, by magpie's default and not the
			// user's, whose list leaves some of the others' out
			if p.AccountModelsAll[ref] || len(w) >= len(every) {
				continue
			}
			for m := range w {
				list = append(list, p.ListedModelID(m))
			}
			slices.Sort(list)
		} else {
			if len(o) == 0 {
				continue
			}
			// Older picks have only the provider-wide offered list. The
			// key's previous marks tell which omissions were its own.
			held := p.keyModelExclusions(o, was, seen, excluded)
			if !slices.Equal(held, excluded) {
				if q.KeyModelsExcluded == nil {
					q.KeyModelsExcluded = map[string][]string{}
				}
				q.KeyModelsExcluded[ref] = held
				excluded = held
				changed = true
			}
			previous := from.AccountModels[ref]
			for _, m := range was {
				own := p.OwnModelID(m)
				if o[own] && !w[own] && slices.ContainsFunc(previous, func(id string) bool { return p.OwnModelID(id) == own }) {
					continue // its list had it and has no more
				}
				list = append(list, m)
			}
			var gained []string
			for m := range w {
				if !o[m] && !slices.Contains(excluded, m) {
					gained = append(gained, m)
				}
			}
			slices.Sort(gained)
			for _, m := range gained {
				if !slices.ContainsFunc(list, func(x string) bool { return x == m || p.OwnModelID(x) == m }) {
					list = append(list, p.ListedModelID(m))
				}
			}
		}
		if len(list) == 0 || slices.Equal(list, was) {
			continue // nothing left would read as every model: keep it
		}
		if q.AccountModels == nil {
			q.AccountModels = map[string][]string{}
		}
		q.AccountModels[ref] = list
		changed = true
	}
	if !changed {
		return nil
	}
	return storeKept(f)
}

// KeyListed is the models the provider id's last fetched list marks its
// key ref (KeyID) as seeing, by the ids the provider lists them by, for
// the editor's Select all available (young02036 on Discord); nil when no
// list marks that key (one key on, a fetch not asked per key), which is
// unknown, not none. A plugin's account is listed by the models its
// plugin says that account has (young02036: a ZCode account with only
// GLM-5.3-Flash got its other account's models ticked).
func KeyListed(id, ref string) []string {
	p, err := Find(id)
	if err != nil {
		return nil
	}
	if p.IsPlugin() {
		return pluginAccountListed(*p, ref)
	}
	seen := keyMarks(id)[strings.ToLower(strings.TrimSpace(ref))]
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, p.ListedModelID(m))
	}
	slices.Sort(out)
	return out
}

// pluginAccountListed is the models plugin provider p's account ref (its name)
// has by its plugin's own list, by the ids p lists them by; nil when the
// plugin keeps none for it (one account has them all) or has no such
// account.
func pluginAccountListed(p Provider, ref string) []string {
	pp, ok := PluginOf(p.ID)
	if !ok {
		return nil
	}
	for _, l := range pluginLogins(pp) {
		if accountKey(l.User) != accountKey(ref) || toldList(l.acct) == nil {
			continue
		}
		out := make([]string, 0, len(l.acct.Models))
		for _, m := range l.acct.Models {
			out = append(out, p.ListedModelID(m))
		}
		slices.Sort(out)
		return out
	}
	return nil
}
